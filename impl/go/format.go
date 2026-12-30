package jed

// On-disk single-file format: serialize / load (spec/fileformat/format.md).
//
// Whole-image model (step-5b): a commit serializes the entire database to one byte
// image; loading reconstructs it. The byte layout is the canonical contract
// (spec/fileformat/format.md) and is verified byte-for-byte against shared goldens
// so a file written by this core is byte-identical to one written by the Rust core
// (CLAUDE.md §8). All multi-byte integers are big-endian.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"
	"math/bits"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
	"unsafe"
)

// magic — ASCII "JEDB" (the engine is named `jed`).
var magic = [4]byte{'J', 'E', 'D', 'B'}

const (
	formatVersion    uint16 = 95    // 95 = a GiST node holds as many entries as fit its page, not four. 94 = a text / bytea / json / jsonpath body in the single-value codec is prefixed by a varint length, not a u16. 93 = GIN posting gaps and short leaf separators (gin.md §4.5). 92 = an array or range column entry may carry an expression default (flags bit3 without bit7), its text after the element reference. 91 = stored function and operator bindings. 90 = resolved result types for GiST expression keys. 89 = a fixed-width slot for a decimal-class host column: a type directory entry's flags bit 7 marks a decimal-class host type naming decimal_io, whose typmod is numeric(p,s)'s packing, and a table column declared with one stores in numeric(p,s)'s 2/4/8/16-byte slot (spec/fileformat/format.md; builtin-registration.md §7 step 7f); 88 = host GIN opclasses: a GIN index may key a column of a host type that is not an array through the type's own GIN opclass, recorded as a v86 opclass dependency (index_flags bit6, now legal on GIN); its posting prefix is [column tag] ‖ the terminated escape of each term's first 128 bytes (spec/fileformat/format.md; builtin-registration.md §7 step 7e); 87 = EXCLUDE with a host operator: an exclusion element's excl_op takes 2, an operator of the column's host GiST opclass, followed by u16 symbol ‖ the right operand's type reference; the backing index records the operator's function in its v31 host-function list (spec/fileformat/format.md; builtin-registration.md §7 step 7d); 86 = host GiST opclass dependencies: index_flags bit6 has_opclass_deps (GiST only) — after the key options, u16 count ‖ per host-opclass key column a type reference ‖ u16 opclass name ‖ u16 component ‖ u32 version; a type directory entry of the bool or an integer class may carry flags bit6 own_gist (spec/fileformat/format.md; builtin-registration.md §7 step 7c); 85 = generic host functions in persisted expressions: an argument or result of the v31 host-function dependency list may be code 27 ‖ u16 len ‖ spelling, a generic signature's family, polymorphic or container slot or result rule (family:integer, anyelement, i64[], same_as_input), sorted with the type names by spelling (spec/fileformat/format.md; builtin-registration.md §7 step 7b); 84 = host functions in stored generated columns and domain checks: a generated column (flags bit7), in every column layout, gains a u8 generated_flags after its expression text — bit0 has_host_deps, then the v31 dependency list (invalid on a virtual column); a domain check's check_flags gains bit1 has_host_deps, the v31 list after its expression text (spec/fileformat/format.md; builtin-registration.md §7 step 7a); 83 = host types of every layout class: a type directory entry (group 10) of a host type (a non-empty component id) may name class float32 (5), float64 (6), interval (8), decimal (9) or jsonb (10), whose values take every byte rule of the built-in type of that class (f32, f64, interval, decimal — the variable-width codec, never a fixed slot — jsonb); flags bit 6 (own GiST opclass) is invalid on any class but varbytes and bytes(n) (v86: and bool and the integers); no other byte changes (spec/fileformat/format.md *Type directory entry*; builtin-registration.md §7 step 6c item 6d); 82 = kernel aggregate definitions: an aggregate entry's (group 13) flags byte gains bit7 kernel (CREATE AGGREGATE … (KERNEL = 'k')): sfunc, stype and finalfunc empty, no other bit, and a u16 kernel name after the flags; no other byte changes (spec/fileformat/format.md *Aggregate entry*; builtin-registration.md §8 item 12 (a)); 81 = ordered-set aggregate definitions: an aggregate entry's (group 13) flags byte gains bit4 ordered_set (a u16 direct_count follows, after every other part), bit5 hypothetical (needs bit4) and bit6 finalfunc_extra; no other byte changes (spec/fileformat/format.md *Aggregate entry*; builtin-registration.md §3.4 item 4); 80 = window function definitions: a function entry's returns byte takes 3, RETURNS type WINDOW (CREATE FUNCTION … WINDOW, bound to a window kernel; the result field names the type); no other byte changes (spec/fileformat/format.md *Function entry*; builtin-registration.md §3.4 item 5); 79 = set-returning function definitions: a function entry (group 11) gains a u8 returns byte after its result field — 0 RETURNS type, 1 RETURNS SETOF type (the result field may be record), 2 RETURNS TABLE (the result field empty, then u16 column_count ‖ per column u16 name ‖ u16 type) — before its kernel; no other byte changes (spec/fileformat/format.md *Function entry*; builtin-registration.md §3.4 item 1); 78 = an aggregate entry may have no arguments (name(*)) and its flags byte gains bit1 has_moving (msfunc, minvfunc, mstype, mfinalfunc strings after the initial condition), bit2 has_minitcond (u32 text, needs bit1) and bit3 has_combinefunc (a string, last); 77 = operator, aggregate and cast definitions: catalog group 12 holds one entry per CREATE OPERATOR, keyed symbol(left,right) (left empty for a prefix operator), its body u16 symbol ‖ u16 left ‖ u16 right ‖ u16 function ‖ u16 commutator ‖ u16 negator ‖ u8 restrict (0 opaque, 1 match, 2 matching); group 13 one per CREATE AGGREGATE, keyed name(identity), its body u16 name ‖ u16 arg_count ‖ per argument u16 type ‖ u16 sfunc ‖ u16 stype ‖ u16 finalfunc (empty: none) ‖ u8 flags (bit0 has_initcond) ‖ [u32 initcond]; group 14 one per CREATE CAST, keyed source,target, its body u16 source ‖ u16 target ‖ u16 function ‖ u8 context (0 explicit, 1 assignment, 2 implicit); no other byte changes (spec/fileformat/format.md *Operator entry*, *Aggregate entry*, *Cast entry*; builtin-registration.md D12 item 7); 76 = function definitions: catalog group 11 holds one entry per CREATE FUNCTION … LANGUAGE internal definition, keyed by name(identity), its body u16 name ‖ u16 param_count ‖ per parameter u8 flags (bit0 variadic, bit1 named, bit2 has_default) ‖ [u16 name] ‖ u16 type ‖ [u16 default text] ‖ u16 result ‖ u16 kernel ‖ u32 kernel_version; no other byte changes (spec/fileformat/format.md *Function entry*; builtin-registration.md D12); 75 = storable jsonpath: a jsonpath column, a jsonpath[] column, a composite field and a domain base hold values, each the path's canonical text stored by class varbytes exactly as a json value (0x00 ‖ u16 len ‖ UTF-8, leaf tag 0x05 inline, overflow + LZ4); a non-UTF-8 text is XX001; no other byte changes (spec/fileformat/format.md v75; jsonpath.md §1); 74 = a per-file type directory: catalog group 10 holds one entry per scalar type the catalog names (preloaded or host), keyed by type name, its body u16 component_len ‖ component_id ‖ u32 version ‖ u8 class ‖ [u8 n] ‖ u8 flags ‖ [the class-by-typmod pairs]; every scalar type reference — a column, composite field, array element, range element, domain base and host-dependency argument or result — is code 26 ‖ u16 directory index ‖ i32 typmod (−1 = none); the scalar codes 1–13, 16, 18–20, 23 and the host descriptor code 25 are retired; values, leaves, keys and pages are unchanged (spec/fileformat/format.md *Type directory entry*, *Type reference*; layout-classes.md §13.8); 73 = a host type's class follows its typmod: a host type descriptor at a use with a typmod (flags bit 5) records the class its type's class rule names for that typmod — an integer class for an integer type, varbytes or bytes(n) for a bytes type — which may differ from the class of a use without one, and every byte rule of that use follows the recorded class; no byte layout change (spec/design/host-types.md §2.5, §8; layout-classes.md §13.7 7i); 72 = one bit per bool value: a stored column of class bool (boolean, a bool-class host type) of two or more records is region kind 7 — the null bitmap, then a value bitmap of ceil(N/8) bytes, MSB-first, set = true, a NULL's bit and the padding bits zero — saving N − ceil(N/8) bytes (spec/fileformat/format.md "Leaf node"; layout-classes.md §13.7 7e); 71 = the bool class for host types: a host type descriptor may name class 1 (bool), whose values take every byte rule of boolean — the one-byte body, the fixed leaf slot, the body as an unframed key (a primary-key member elided), the scalar = GiST opclass; descriptor flags bit 6 on it is invalid (spec/design/host-types.md §2.1, §8; layout-classes.md §13.7 7d); 70 = host type modifiers: a host type descriptor's flags take bit 5 when that use of the type (a column, composite field, array element or domain base) carries a typmod, and the typmod follows the flags byte as a big-endian i32, never negative (spec/design/host-types.md §2.5, §8); 69 = custom keys and non-comparable host types: a host type descriptor's flags take bits 0–4, 0x07 (custom equality, order and key) or 0x18 (not equatable, not orderable), on class varbytes only; a custom-key column's key image is the host's key bytes under bytea-terminated-escape (spec/design/host-types.md §2.3, §8); 68 = host layout classes: a host type descriptor gains u8 class (layout_classes.toml code) ‖ u8 n (bytes only) ‖ u8 flags (0), and every other byte rule of a host value is the built-in type of its class (spec/design/host-types.md §8); 67 = host types: type code 25 + the type's descriptor (u16 name_len ‖ name ‖ u16 component_len ‖ component_id ‖ u32 version) wherever a type is persisted — a column (an enum column's layout), a composite field, an array element, a domain's base, and a host-function dependency's argument or result type; a host value is a bytea for every byte rule, and a host GiST bound is u16 len ‖ bytes (spec/design/host-types.md §8); 66 = time: type code 24 with a timestamp's body, typmod slot, leaf slot and key; a decoded time outside 0..=24:00:00 is corrupt (spec/design/time.md §5); 65 = GiST follow-ons: the v27 has_predicate bit is legal on any GiST index, not only one that backs a partial exclusion (a partial GiST index serves reads, spec/design/gist.md §5.1); 64 = GIN follow-ons: an array_ops GIN posting prefix leads with a category byte — 0x00 ‖ the element key, or 0x02 alone, the empty item an element-less array carries (spec/design/gin.md §4); 63 = materialized views: view_flags bit2 materialized and bit3 populated, a materialized view entry paired with a same-named table half (spec/design/materialized-views.md §5); 62 = virtual generated columns: column flags bit0 generated_virtual, only with bit7, on a scalar, array or range column entry (spec/design/generated-columns.md §9); 61 = wide and signed-scale numeric(p,s): a decimal typmod scale is an i16 (-1000..1000, independent of the precision) wherever one is persisted, a numeric(p,s) column with 19 <= p <= 38 is a 16-byte fixed-width slot (always a plain kind 0 region), and a slot reads at display scale max(s, 0) (spec/design/decimal.md §2, §6a); 60 = bpchar: type code 23 wherever a type is persisted, with text's u32 typmod slot and every text byte rule (spec/design/bpchar.md §8); 59 = array element typmods: an array's element descriptor (an array column, an array-typed composite field, a domain's array base) appends, after a scalar element code, that scalar's typmod slot — decimal u16 precision ‖ u16 scale, text u32 varchar_max_len, timestamp/timestamptz u8 precision, interval u8 fields ‖ u8 precision (spec/design/array.md §3/§13); 58 = domains: catalog group 9 (the domain entry) and type code 22 + the domain's name wherever a type is persisted (a column, a composite field, an array element, a domain's base); a domain adds no value bytes (spec/design/domain.md §7); 57 = enum types: catalog group 8 (the enum-type entry), type code 21 wherever a type is persisted, and the enum value body sort_key_len u8 ‖ sort key (spec/design/enum.md §4); 56 = the catalog is a B+tree (spec/fileformat/format.md *Catalog*, spec/design/catalog-tree.md): one more table-shaped tree rooted at the meta's root_page, its records the catalog's entries keyed group ‖ name_key ‖ suffix, each body the v55 entry without the fields its key carries; a table's roots and row count live in a table state entry; one database entry is always present; page_type 1 and the continued flag are retired and a set page_flags bit is corrupt on every page; 55 = stored generated columns 55 = stored generated columns — column flags bit7 is_generated, always with bit3, and the expression-text slot holds the generation expression (spec/design/generated-columns.md §6); 54 = a base-plus-offsets column region may store one value whole as an exception (region kind 6: null bitmap, base, offset width, exception row u16, exception body, N offsets with the exception's zero), taken when it saves more than kind 1 (spec/fileformat/format.md "Leaf node"; spec/design/leaf-write-cost.md §4); 53 = deferred interior pages, narrow commit-manifest entries and the page stamp (spec/fileformat/format.md "Version scope", *Remap list*, *Deferral*, *Commit manifest*, *Page header*; spec/design/deferred-interior.md §9, manifest-crc32.md): a commit writes only the nodes whose own content changed, a retained interior keeping its page with a (parent, slot) → page remap list in the meta's last third (remap_entries at offset 60), folded when it would overflow; a manifest entry is a page id and its own header CRC-32 (an encrypted page's CRC-32 of its ciphertext), the overflow chain's digest a CRC-32; page header bytes 2-3 carry the low 16 bits of the writing commit's txid, checked against the commit window in manifest validation; 52 = the compact leaf (spec/fileformat/format.md "Leaf node", spec/design/leaf-structural.md): a leaf payload leads with a flags byte and every directory entry is a u16; a table column that is a leading primary-key member with a key-recoverable value has no region; a table whose keys all have one length stores that length once and no key directory; an inline text / bytea / json value in a leaf is tag 0x05 + its bytes, without a length; a leaf may store its keys' shared prefix once; and a region may be base-plus-offsets (integer-like fixed-width columns), a dictionary (string columns) or bit-packed (integer arrays), so a leaf's size is Σ record_size + leafOverhead − the savings its keys and rows give; interior, catalog, overflow and GiST pages are unchanged; 51 = a numeric(p,s) table column with p <= 18 is a fixed-width leaf column — a null bitmap and 2/4/8-byte slots holding the value's unscaled integer — instead of the variable-width decimal codec (colType.DecSlot; spec/design/decimal.md §6a); the catalog is unchanged; 50 = the per-index index_flags byte gains bit5 is_constraint: set on the unique index that backs a UNIQUE constraint, clear on a bare CREATE UNIQUE INDEX (legal only with bit0 unique; spec/design/constraints.md §5.5); 49 = batched durability (spec/design/validated-cow.md §4): a commit writes the meta slot that does not hold the newest durable meta (txid & 1 under synchronous = on, one slot for a whole relaxed batch), and a pending commit's manifest also lists every body page written since that floor; no byte layout change; 48 = view column defaults (a per-column flags byte + u32 default text), view dep kinds 2 (sequence) / 3 (type) sorted by (name, kind), a trailing view flags byte (bit0 security_barrier, bit1 security_invoker), and catalog entries longer than a page spanning consecutive catalog pages (header byte 1 bit0 continued; spec/design/views.md §3/§6/§16); 47 = multi-column GIN indexes: a GIN index may list several key columns, and every entry of a multi-column GIN index is column_tag (u8, the 0-based key position) ‖ term ‖ storage key (spec/design/gin.md §4.4); a single-column GIN's entries are unchanged and the catalog bytes do not change; 46 = ordered index keys (spec/design/indexes.md §11, encoding.md §2.16): the per-index index_flags byte gains bit4 has_key_options, and (only when set) one option byte per key element (bit0 desc, bit1 nulls_first) after the optional timezone dependencies; a DESC / NULLS FIRST key's entry slots use the §2.16 ordered slot; an index with only default (ASC NULLS LAST) keys is byte-identical to v45; 45 = exclusion-constraint follow-ons (spec/design/gist.md §7.1/§7.2) — no byte layout change; the v27 has_predicate bit is now legal on a GiST index that backs an exclusion constraint (the partial EXCLUDE … WHERE (predicate)), and an exclusion constraint may name an ordered (btree, index_kind 0, non-unique) backing index whose every element operator is = (EXCLUDE USING btree); a v44 reader rejected both shapes as corrupt, hence the version break; 44 = a composite column may carry an expression DEFAULT — column flags bit3 (default_is_expr), with the expr-text (u16 length + UTF-8) after the type name (spec/design/composite.md §12); any other composite column flag but not_null is corrupt; no other byte layout change; 43 = timestamp(p) / interval qualifier typmods (spec/design/timestamp.md §8, interval.md §6.1): a timestamp / timestamptz column or composite field appends u8 precision (0xFF = none, else 0..6), an interval one u8 interval_fields ‖ u8 precision (fields 0 = no qualifier, else the datetime_units.toml qualifier code) in the typmod slot; no other byte layout change; 42 = GIN term statistics (spec/design/statistics.md §4.5/§7): a statistics summary's flags byte gains bit2 term_eligible, and (only when set) term_occurrences i64 ‖ untracked_term_rows i64 ‖ term_count u16 follow histogram_count; stats_kind 3 term items (ordinal u16, rows i64, term_len u16 + term bytes) follow the histogram items; no other byte layout change; 41 = a composite-type entry admits a range-typed field — field_type_code 17 + the one-byte range element descriptor, before the field flags byte (spec/design/composite.md §3); no other byte layout change; 40 = a foreign key's actions byte gains bit 6 match_full (MATCH FULL; 0 = MATCH SIMPLE — spec/design/constraints.md §6.3/§6.9); bit 7 stays reserved 0; no other byte layout change; 39 = every view entry gains a trailing u8 check_option (0 none, 1 LOCAL, 2 CASCADED; spec/design/views.md §15.6); no other byte layout change; 38 = views: entry_kind 5 view catalog entries emitted last in view-name byte order (spec/design/views.md §3); no other byte layout change; 37 = exact (folded) identifier names: no byte layout change; catalog names are byte-exact and name-ordered groups sort by exact-name bytes; persisted expression text renders bare words folded and quoted identifiers as "…" (spec/design/grammar.md §3); 36 = an array column entry's flags byte gains bit6 has_collation (legal only for a text element), the collation name (u16 len + UTF-8) following the element descriptor; a collated text[] key encodes each present element as its UCA sort key (spec/design/collation.md §1, encoding.md §2.14); 35 = every CHECK catalog entry gains a trailing check_flags byte (bit0 has_host_deps; bits 1-7 reserved 0) followed, when bit0 is set, by the v31 host-function dependency list (spec/design/extensibility.md §7.1.3); 34 = meta offset 56 carries the exact live page count (spec/design/memory.md §8.7); 33 = validated COW commit manifests; 32 = timezone index dependencies (index-dependencies.md); 31 = host-function index dependencies (spec/design/extensibility.md §8.1): the per-index index_flags byte gains bit2 has_host_deps, and (only when set) after the v27 predicate a u16 dep_count + per dependency name (u16 len + UTF-8) ‖ arg_count u16 ‖ arg type codes (u8 each) ‖ result type code (u8) ‖ component_id (u16 len + UTF-8) ‖ semantic_version u32, in ascending (name, arg-type codes) order; an index with no host-function key is byte-identical to v30, so a file with no such index moves to v31 only by its version byte + meta CRC. 30 = three-bit FOREIGN KEY action codes for CASCADE / SET NULL / SET DEFAULT; 29 = deterministic per-column statistics (kind 4; spec/design/statistics.md); 28 = exact table row count: each table catalog entry appends a nonnegative i64 row_count after root_data_page, with (root_data_page == 0) == (row_count == 0);  on-disk format version (27 = partial-index predicates (spec/design/indexes.md §9): the per-index index_flags byte gains bit1 has_predicate, and (only when set) a u16 length + the canonical predicate text (the Check-expression text form) follows index_root_page; on load a partial predicate re-parses that text (XX001 on failure, like a stored CHECK) and a non-btree index with bit1 set is data_corrupted. B-tree only. A non-partial index is byte-identical to v26, so a file with no partial index moves to v27 only by its version byte + meta CRC. 26 = expression index keys (spec/design/indexes.md §1/§6): a per-index key element is a u16 column ordinal OR the 0xFFFF sentinel + a u16 length + the canonical expression text (the Check-expression text form); on load an expression element re-parses that text (XX001 on failure, like a stored CHECK), and a GIN/GiST index with a non-column key is data_corrupted. Only the index-list changes — a plain column index is byte-identical to v6. 25 = on-disk free-list persistence (spec/fileformat/format.md; storage.md §6): meta offset 28 becomes free_list_head (0 = empty), and a page_type 7 free-list page persists the unconsumed free-list so open reads it directly instead of reconstructing it by walking every leaf; paired with continuous within-session reclamation. A from-scratch image (create/goldens) has an EMPTY free-list, so free_list_head = 0 and no page_type 7 page: every golden's only v25 change is its version byte + meta CRC. 24 = the B+tree reshape (spec/design/bplus-reshape.md, slice B1; spec/fileformat/format.md "The per-table data B+tree"): records live ONLY in leaves — an INTERIOR page (page_type 3) is a record-free routing skeleton, N+1 child pointers ‖ an N-entry end-offset separator directory ‖ the separator key blob (a separator is a COPY of a boundary key; leaf splits copy up, interior splits push up, leaf merges remove the parent separator, interior merges pull it down). A LEAF page's column regions each lead with a reserved flags byte (0 — the string-dictionary door) and take a class-determined shape: a FIXED-WIDTH column is a null bitmap (ceil(N/8), MSB-first, set = NULL) + N×width dense UNTAGGED slots (a NULL slot zero-filled); a VARIABLE-WIDTH column is an N-entry end-offset value directory + the tagged v23 codec bytes with NULL a ZERO-LENGTH SPAN (no 0x01 tag inside a leaf; the single-value codec elsewhere is unchanged). All directories become N-entry END offsets (the redundant leading 0 of the v23 N+1 prefix sums is dropped). record_size is restated as key_len + Σ value_size (fixed → its width always, variable → 0 when NULL else the tagged encoded size; the v23 phantom 2+ is dropped); RECORD_MAX keeps its v23 value (C − max(12, 12+16K))/2, re-derived leaf-only. Catalog/overflow/GiST pages are byte-identical to v23. 23 = PAX leaf layout (spec/fileformat/format.md "Leaf node"): a B-tree LEAF page (page_type 2) stores its records COLUMN-MAJOR — key directory (N+1 u32 prefix-sum) ‖ key blob ‖ column directory (K+1 u32 region offsets, colStart[K] = payload end) ‖ per column a value directory (N+1 u32 prefix-sum) then that column's N value bodies. The value codec is byte-unchanged (same 1-byte tag + body); interior pages (page_type 3) stay row-major (child pointers ‖ records). 22 = varchar(n) length limits (spec/design/types.md §15): a text column entry appends a u32 varchar_max_len in the typmod slot (type_code 4) — 0 = unbounded, 1…10485760 = the varchar(n)/string(n) limit; a composite text field carries the same u32. The value codec is unchanged (a value is checked/truncated before encoding). A file whose every text column is unbounded still moves to v22 by its version byte + a 0 on each text column/field. 21 = EXCLUDE constraints (spec/design/gist.md §7/§8, GX3): a per-table exclusion list after the foreign-key list — each entry the constraint name, its backing GiST index name, and a (column ordinal u16, operator strategy u8) element vector (&& = 0, = 1). The backing GiST index is stored like any GiST index — the index list now admits MULTI-COLUMN GiST indexes whose leaf/interior bound is the per-column component bounds concatenated (single-column GX1/GX2 bytes unchanged). A table with no exclusion still moves to v21 by its version byte + the zero count. 20 = GiST indexes (spec/design/gist.md, GX1): a per-index index_kind = 2 selects the GiST access method, and the index's on-disk form is a persisted R-tree of bounding-predicate nodes — two new page types 5 (GiST leaf) / 6 (GiST interior). A leaf entry is bound_len(u16) ‖ encode_range_body(bound) ‖ skey_len(u16) ‖ skey; an interior entry is bound_len(u16) ‖ encode_range_body(union) ‖ child_page(u32). The catalog index entry is unchanged (index_root_page points at the R-tree root, 0 for empty); a file with no GiST index still moves to v20 only by its version byte. 19 = storable json/jsonb columns (spec/design/json.md, J1/J1b): a column type can be json (type_code 18) or jsonb (type_code 19) — plain scalar catalog entries with no extra descriptor (the has_jsonb_dict door §3.2 stays clear, zero bytes). A json value's body is the verbatim text, length-prefixed like text (§4); a jsonb value's body is the self-delimiting tagged-node tree (§2 — node tags + LEB128 varint counts, numbers as the decimal body), riding the large-value overflow + LZ4 path. No catalog-shape change, so a file with no json/jsonb column still moves to v19 only by its version byte. 18 = reference-only collations: the catalog entry_kind 3 collation entry is metadata ONLY — a flags byte bit0 is_default, then name + unicode_version + cldr_version + description (each u16-len + UTF-8) — emitted after sequences and before tables; the compiled table is NOT in the file, it is vendored into the binary and resolved by name on open, spec/design/collation.md §2/§5/§9. This supersedes v17's baked snapshot (the LZ4-compressed .coll artifact is gone). The per-column collation is unchanged (column flags byte bit6 has_collation + a trailing name). 17 = baked collations (superseded). 16 = range columns: type_code 17 + an inline element-type descriptor in the catalog — one scalar code, spec/design/ranges.md §3 — and the compact range value body, a flags byte EMPTY/LB_INF/UB_INF/LB_INC/UB_INC + present bound bodies, §4). 15 = IDENTITY columns: the column-entry flags byte gains bit4 is_identity + bit5 identity_always; an identity column desugars like serial plus those two bits, spec/design/sequences.md §13. 14 = the serial owned-sequence link: the sequence-entry flags byte gains a has_owner bit + a trailing owner table-name/column-ordinal, spec/design/sequences.md §12. 13 = GIN inverted indexes: each catalog index entry gains a one-byte index_kind (0 = ordered B-tree, 1 = GIN) between index_flags and index_root_page, spec/design/gin.md. 12 = sequences: an entry_kind = 2 catalog entry — name + six i64 fields + a flags byte — emitted after composite-type entries and before table entries, spec/design/sequences.md §3, plus the date scalar. 11 = FOREIGN KEY constraints: a per-table catalog foreign-key list after the index list, spec/design/constraints.md §6. 10 = array (T[]) columns: type_code 15 + an element-type descriptor in the catalog, spec/design/array.md §3, and the compact array value body, §4. 9 = composite (row) types; 8 = per-column expression-default flag; 7 = per-page crc32. Each bump is atomic across Rust/Go/TS + the Ruby golden reference (every .jed golden's version byte + CRC changed together).
	pageHeader              = 16    // bytes of the catalog/B-tree/overflow page header (v7: 12-byte v6 header + a 4-byte per-page crc32 at offset 12)
	recordMaxReserve        = 12    // bytes reserved inside RECORD_MAX beyond the per-column term — independent of pageHeader (format.md "Why the record cap"). Historically the two-key interior node's 3 child pointers (4·3); since v24 the value is kept as the K = 0 floor of the leaf-only re-derivation (a two-record index leaf is exactly 2·(C−12)/2 + 4·2 + 4 = C)
	pageCatalog      byte   = 1     // retired in v56 (through v55 a catalog chain page); no reader accepts it
	pageLeaf         byte   = 2     // page_type for a B-tree leaf node
	pageInterior     byte   = 3     // page_type for a B-tree interior node
	pageOverflow     byte   = 4     // page_type for an out-of-line value slab (large-values.md §12)
	pageFreelist     byte   = 7     // page_type for a persisted free-list page (v25 — item_count u32 free page indices, chained by next_page; spec/fileformat/format.md *Free-list page*)
	rootPage         uint32 = 2     // catalog root of a fresh empty db (relocatable thereafter)
	minPageSize             = 256   // smallest valid page size; chosen floor above the structural min pageHeader+36=52 (format.md *Page model*)
	maxPageSize             = 65536 // largest valid page size, 64 KiB (format.md *Page model*; CLAUDE.md §13)

	// Value-codec presence tags beyond 0x00 present-inline-plain / 0x01 NULL (large-values.md
	// §12/§13; format.md "Large values"): 0x02 external-plain (u32 first_page + u32 payload_len),
	// 0x03 inline-compressed (u32 raw_len + u16 comp_len + LZ4 block — lz4.md), 0x04
	// external-compressed (u32 first_page + u32 stored_len + u32 raw_len; the chain carries the
	// COMPRESSED block). The *Len constants are each form's full in-record size (tag included).
	tagExternal     byte = 0x02
	tagInlineComp   byte = 0x03
	tagExternalComp byte = 0x04
	externalPtrLen       = 1 + 4 + 4 // tag + first_page(u32) + payload_len(u32) in a record
	// inlineCompOverhead is the inline-compressed form's overhead: tag + raw_len(u32) + comp_len(u16).
	inlineCompOverhead = 1 + 4 + 2
	externalCompPtrLen = 1 + 4 + 4 + 4 // tag + first_page + stored_len + raw_len
	// sCompress: content payloads below this many bytes are never fed to the LZ4 encoder (header
	// overhead dominates; PostgreSQL pglz's default min_input_size — large-values.md §13).
	sCompress = 32
)

// pushArrayElementType appends an array's element type reference (spec/design/array.md §3,
// format.md *Type reference*): a composite's (14) or enum's (21) name, else the element's scalar
// reference (26) with its typmod — tm for a preloaded element (array.md §13), a host element's own
// (its reference's). A nested array element is rejected (multidimensionality is a value property, not
// array-of-array — §2).
func pushArrayElementType(out []byte, w *typeDirWriter, elem dataType, tm typmod) []byte {
	if elem.Array != nil {
		panic("nested array element (array-of-array) is not a jed type — array.md §2")
	}
	if elem.Range != nil {
		panic("array-of-range is not a storable type (ranges.md §2)")
	}
	if elem.Record != nil {
		panic("an anonymous record is never stored (composite.md §1)")
	}
	if elem.Comp != nil {
		return pushNamedType(out, 14, elem.Comp.Name)
	}
	if elem.Enum != nil {
		// An enum element (v57): type code 21 + the enum type's name (enum.md §4).
		return pushNamedType(out, 21, elem.Enum.Name)
	}
	return w.typeRef(out, elem, tm)
}

// pushNamedType appends code ‖ u16 name_len ‖ name — a by-name type reference (composite 14, enum
// 21, domain 22).
func pushNamedType(out []byte, code byte, name string) []byte {
	out = append(out, code)
	out = appendU16(out, uint16(len(name)))
	return append(out, name...)
}

// readArrayElementDecl decodes an array element reference that may name a DOMAIN (code 22, v58 —
// domain.md §7): the domain's name (and a placeholder type the loader fills in, with no typmod) for
// a domain element.
func readArrayElementDecl(buf []byte, pos *int, ld *typeDirLoad) (dataType, string, typmod, error) {
	if *pos < len(buf) && buf[*pos] == 22 {
		*pos++
		name, err := readString(buf, pos)
		return scalarT(scalarInt32), name, typmod{}, err
	}
	t, tm, err := readArrayElementType(buf, pos, ld)
	return t, "", tm, err
}

// readArrayElementType decodes an array's element type reference and its element typmod (inverse of
// pushArrayElementType).
func readArrayElementType(buf []byte, pos *int, ld *typeDirLoad) (dataType, typmod, error) {
	code, err := readU8(buf, pos)
	if err != nil {
		return dataType{}, typmod{}, err
	}
	switch code {
	case 14, 21:
		name, err := readString(buf, pos)
		if err != nil {
			return dataType{}, typmod{}, err
		}
		if code == 14 {
			return compositeT(name), typmod{}, nil
		}
		return enumT(name), typmod{}, nil
	case typeRefScalar:
		return ld.readType(buf, pos)
	}
	return dataType{}, typmod{}, newError(DataCorrupted, "invalid array element type reference")
}

// pushRangeElementType appends a range's element type reference (spec/design/ranges.md §3): the
// scalar reference of one of the six range subtypes (i32/i64/decimal/timestamp/timestamptz/date),
// with no typmod — numrange's element is the unconstrained decimal. The reference identifies which of
// the six ranges the column is.
func pushRangeElementType(out []byte, w *typeDirWriter, elem dataType) []byte {
	if elem.Comp != nil || elem.Array != nil || elem.Range != nil {
		panic("a range element is always a scalar subtype (ranges.md §2)")
	}
	return w.typeRef(out, elem, typmod{})
}

// readRangeElementType decodes a range's element type reference (inverse of pushRangeElementType):
// one of the six range subtypes with no typmod (else XX001).
func readRangeElementType(buf []byte, pos *int, ld *typeDirLoad) (dataType, error) {
	code, err := readU8(buf, pos)
	if err != nil {
		return dataType{}, err
	}
	if code != typeRefScalar {
		return dataType{}, newError(DataCorrupted, "invalid range element type reference")
	}
	return ld.readRangeElement(buf, pos)
}

// crc32IEEE is CRC-32/IEEE (reflected, poly 0xEDB88320, init/final 0xFFFFFFFF) — the
// standard zlib CRC32. The standard library runtime-dispatches to accelerated implementations where
// available and retains a portable fallback. Pinned by crc32("123456789") == 0xCBF43926.
func crc32IEEE(data []byte) uint32 {
	return crc32.ChecksumIEEE(data)
}

// pageCRC is the per-page checksum (v7, format.md *Page header*): CRC-32/IEEE over a body page's
// bytes EXCLUDING its own 4-byte crc32 field at [12,16) — i.e. [0,12) then [16,pageSize), covering
// the header, payload, and zero-fill tail. makePage writes it; parsePage re-verifies it (mismatch →
// XX001). page is one full page (pageSize bytes).
func pageCRC(page []byte) uint32 {
	checksum := crc32.Update(0, crc32.IEEETable, page[0:12])
	return crc32.Update(checksum, crc32.IEEETable, page[pageHeader:])
}

// encodeValue is the value codec (format.md): a 1-byte presence tag (0x01 = NULL), then the type's
// present-value body. A scalar dispatches to encodeScalar; a COMPOSITE (spec/design/composite.md §4)
// is the shared presence tag then a body of `null-bitmap ‖ each present field's value-codec body`
// (no per-field tag — the bitmap carries presence), recursing for nested composites.
func encodeValue(ty colType, v Value) []byte {
	if ty.Elem != nil {
		// An array column (spec/design/array.md §4): the shared presence tag then the array body.
		if v.kind == ValNull {
			return []byte{0x01}
		}
		if v.kind != ValArray {
			panic("BUG: a non-array value in an array column")
		}
		out := []byte{0x00} // present
		return append(out, encodeArrayBody(*ty.Elem, v.arrayVal())...)
	}
	if ty.RangeElem != nil {
		// A range column (spec/design/ranges.md §4): the shared presence tag then the range body.
		if v.kind == ValNull {
			return []byte{0x01}
		}
		if v.kind != ValRange {
			panic("BUG: a non-range value in a range column")
		}
		out := []byte{0x00} // present
		return append(out, encodeRangeBody(*ty.RangeElem, v.rangeVal())...)
	}
	if ty.Enum != nil {
		// An enum value (format.md v57): sort_key_len u8 ‖ sort key behind the presence tag.
		if v.kind == ValNull {
			return []byte{0x01}
		}
		if v.kind != ValEnum {
			panic("BUG: a non-enum value in an enum column")
		}
		e := v.enumLabel()
		out := make([]byte, 0, 2+len(e.SortKey))
		out = append(out, 0x00, byte(len(e.SortKey)))
		return append(out, e.SortKey...)
	}
	if !ty.Composite {
		if ty.DecSlot != 0 {
			return encodeFixedDecimal(ty.DecSlot, ty.DecScale, v)
		}
		return encodeScalar(ty.Scalar, v)
	}
	if v.kind == ValNull {
		return []byte{0x01}
	}
	if v.kind != ValComposite {
		panic("BUG: a non-composite value in a composite column")
	}
	out := []byte{0x00} // present
	return append(out, encodeCompositeBody(ty.Fields, *v.composite())...)
}

// fixedDecimalInt is the integer type whose body a width-byte fixed-width decimal slot shares
// (format.md v51).
func fixedDecimalInt(width uint8) scalarType {
	switch width {
	case 2:
		return scalarInt16
	case 4:
		return scalarInt32
	}
	return scalarInt64
}

// encodeFixedDecimal is a fixed-width numeric(p,s) column's value (spec/fileformat/format.md
// "Fixed-width column slot"): the presence tag, then the value's unscaled integer at the column's
// scale in the integer body of the slot's width. The leaf writes the body alone; the tag keeps the
// encodeValue shape. Store-coercion has already rounded the value to the scale and checked it
// against the precision, so it always fits — a value that does not reached the codec uncoerced, and
// writing it would truncate, so it panics instead.
//
// A decimal-class host column naming decimal_io (v89) holds host values carrying the decimal; the
// slot is the carried decimal's.
func encodeFixedDecimal(width uint8, scale int16, v Value) []byte {
	if v.kind == ValHost {
		v = carrierOf(v)
	}
	switch v.kind {
	case ValNull:
		return []byte{0x01}
	case ValDecimal:
		if width == 16 {
			body, ok := wideDecimalBody(*v.decimal(), int32(scale))
			if !ok {
				panic("BUG: a decimal outside its column's typmod reached the leaf codec")
			}
			return append([]byte{0x00}, body[:]...)
		}
		it := fixedDecimalInt(width)
		u, ok := v.decimal().unscaledInt64(int32(scale))
		if !ok || !it.InRange(u) {
			panic("BUG: a decimal outside its column's typmod reached the leaf codec")
		}
		return append([]byte{0x00}, encodeInt(it, u)...)
	}
	panic("BUG: a non-decimal value in a fixed-width decimal column")
}

// wideDecimalBody is a 16-byte slot's body (format.md v61): the unscaled integer at column scale
// `scale` as a 128-bit two's complement, big-endian with the sign bit flipped. ok is false for a
// value outside i128 or not at the scale's rounding (Decimal.unscaledWide).
func wideDecimalBody(d Decimal, scale int32) (body [16]byte, ok bool) {
	v, ok := d.signedCoefficient(scale)
	if !ok {
		return body, false
	}
	binary.BigEndian.PutUint64(body[:8], v.hi^(1<<63))
	binary.BigEndian.PutUint64(body[8:], v.lo)
	return body, true
}

// signedCoefficient checks the range before encoding a slot or replaying
// an already coerced column into an owned block.
func (d Decimal) signedCoefficient(scale int32) (u128, bool) {
	neg, m, ok := d.unscaledWide(scale)
	if !ok {
		return u128{}, false
	}
	return signedSlot(neg, m)
}

func signedSlot(neg bool, m u128) (u128, bool) {
	// |u| <= 2^127, and exactly 2^127 only when negative.
	if m.hi > 1<<63 || (m.hi == 1<<63 && (m.lo != 0 || !neg)) {
		return u128{}, false
	}
	if neg {
		m = m.twosComplement()
	}
	return m, true
}

// fixedDecimalValue is the value a fixed-width numeric(p,s) slot body holds (format.md "Fixed-width
// column slot"): its unscaled integer read at column scale `scale` — display scale max(scale, 0),
// a negative scale appending |scale| zeros. Every bit pattern is a value.
func fixedDecimalValue(body []byte, scale int16) Value {
	if len(body) != 16 {
		return decimalValueSlot(decodeFixedDecimalSlot(body), scale)
	}
	neg, mag := wideSlotWords(body).signedMagnitude()
	return DecimalValue(decimalFromWide(neg, mag, int32(scale)))
}

// Keep the two's complement words until a consumer needs the magnitude.
func wideSlotWords(body []byte) u128 {
	return u128{binary.BigEndian.Uint64(body[:8]) ^ (1 << 63), binary.BigEndian.Uint64(body[8:])}
}

func (v u128) twosComplement() u128 {
	lo, borrow := bits.Sub64(0, v.lo, 0)
	hi, _ := bits.Sub64(0, v.hi, borrow)
	return u128{hi, lo}
}

func (v u128) signedMagnitude() (bool, u128) {
	if int64(v.hi) < 0 {
		return true, v.twosComplement()
	}
	return false, v
}

// slotDecimal is a fixed-width decimal slot's decoded decimal as a value of the column: the decimal
// itself for numeric(p,s), a host value of the type carrying it for a decimal-class host column naming
// decimal_io (v89, builtin-registration.md §7 step 7f).
func slotDecimal(ty *colType, d Value) Value {
	if ty.Host != nil {
		return hostClassValueOf(ty.Host, d)
	}
	return d
}

// decimalValueSlot is decimalValueInt64 for a slot of 8 bytes or less at a column scale that may be
// negative.
func decimalValueSlot(u int64, scale int16) Value {
	if scale >= 0 {
		return decimalValueInt64(u, uint32(scale))
	}
	m := uint64(u)
	if u < 0 {
		m = -m
	}
	return DecimalValue(decimalFromWide(u < 0, u128{0, m}, int32(scale)))
}

// encodeArrayBody is an array value's body (after the 0x00 present tag, spec/design/array.md §4):
// ndim u8, flags u8, per-dim (len u32 BE, lb i32 BE), then the optional null bitmap (present iff
// HAS_NULLS) and the present element bodies (row-major). An empty array is ndim 0; otherwise ndim is
// the dimension count and each dimension records its length and lower bound (multidim + custom lower
// bounds — spec/design/array.md §12). The bitmap (MSB-first, like composite) is present iff any
// element is NULL; a NULL element contributes zero body bytes.
func encodeArrayBody(elem colType, a *ArrayVal) []byte {
	if len(a.Elements) == 0 {
		return []byte{0, 0} // ndim 0, flags 0 (empty array)
	}
	hasNulls := false
	for _, e := range a.Elements {
		if e.kind == ValNull {
			hasNulls = true
			break
		}
	}
	out := make([]byte, 0, 2+8*a.Ndim()+4*len(a.Elements))
	out = append(out, byte(a.Ndim()))
	if hasNulls {
		out = append(out, 0x01) // flags: bit 0 = HAS_NULLS
	} else {
		out = append(out, 0x00)
	}
	for d := 0; d < a.Ndim(); d++ {
		out = appendU32(out, uint32(a.Dims[d]))    // dim length
		out = appendU32(out, uint32(a.Lbounds[d])) // lower bound (i32 BE)
	}
	if hasNulls {
		nbytes := (len(a.Elements) + 7) / 8
		bitmap := make([]byte, nbytes)
		for i, e := range a.Elements {
			if e.kind == ValNull {
				bitmap[i/8] |= 0x80 >> uint(i%8)
			}
		}
		out = append(out, bitmap...)
	}
	for _, e := range a.Elements {
		if e.kind != ValNull {
			out = append(out, encodeValue(elem, e)[1:]...) // body only (no presence tag)
		}
	}
	return out
}

// encodeRangeBody is a range value's body (after the 0x00 present tag, spec/design/ranges.md §4): a
// single flags u8 then the present bound bodies. The flags bits are EMPTY (0), LB_INF (1), UB_INF (2),
// LB_INC (3), UB_INC (4); bits 5-7 are reserved 0. An empty range is the lone flags byte 0x01 (no
// bounds follow). Otherwise a finite lower bound (!LB_INF) then a finite upper bound (!UB_INF) each
// contribute the element's value-codec body MINUS the presence tag (the same tag-byte+body split
// array/composite use). The stored value is canonical (§4) — canonicalization happens at parse/cast,
// not here.
func encodeRangeBody(elem colType, rv *RangeVal) []byte {
	if rv.Empty {
		return []byte{0x01} // RANGE_EMPTY
	}
	var flags byte
	if rv.Lower == nil {
		flags |= 0x02 // LB_INF
	}
	if rv.Upper == nil {
		flags |= 0x04 // UB_INF
	}
	if rv.LowerInc {
		flags |= 0x08 // LB_INC
	}
	if rv.UpperInc {
		flags |= 0x10 // UB_INC
	}
	out := []byte{flags}
	if rv.Lower != nil {
		out = append(out, encodeValue(elem, *rv.Lower)[1:]...) // body only (no presence tag)
	}
	if rv.Upper != nil {
		out = append(out, encodeValue(elem, *rv.Upper)[1:]...)
	}
	return out
}

// encodeCompositeBody is a composite value's body (after the 0x00 present tag,
// spec/design/composite.md §4): a null bitmap of ceil(field_count/8) bytes (MSB-first — field i is
// bit 0x80 >> (i%8) of byte i/8; a set bit = NULL) followed by each PRESENT field's value-codec body
// in declaration order. A NULL field contributes zero body bytes; a present field's body is its
// encodeValue minus the leading presence tag (a nested composite recurses).
func encodeCompositeBody(fields []colField, vals []Value) []byte {
	nbytes := (len(fields) + 7) / 8
	bitmap := make([]byte, nbytes)
	var bodies []byte
	for i := range fields {
		if vals[i].kind == ValNull {
			bitmap[i/8] |= 0x80 >> uint(i%8)
		} else {
			bodies = append(bodies, encodeValue(fields[i].Type, vals[i])[1:]...)
		}
	}
	return append(bitmap, bodies...)
}

// encodeScalar is the scalar value codec (the body of encodeValue for a scalar ColType — format.md):
// a 1-byte presence tag (0x01 = NULL), then the type's present-value body. Integers reuse the
// order-preserving key encoding; text is where the seam diverges — a stored text value needs no
// ordering, so it is a varint byte-length + UTF-8 bytes (collation C, verbatim; appendVarbytes). boolean
// is a single bool-byte body — 0x00 false, 0x01 true (types.md §9).
// --- jsonb value codec (the tagged-node tree, spec/design/json.md §2) -------------------------
//
// A jsonb value's BODY (after the 0x00 present tag) is a self-delimiting depth-first serialization
// of the canonical node tree: every node leads with a one-byte tag (low nibble = kind, high nibble
// = flags, reserved 0). Like array/range, there is NO outer length prefix — the tree walks itself,
// so a large jsonb body rides the large-value overflow + LZ4 path opaquely (§2). Counts / string
// lengths are an unsigned LEB128 varint (§2.1). A json value's body is the text VERBATIM,
// length-prefixed exactly like text (§4).
const (
	ntagNull       byte = 0x0
	ntagFalse      byte = 0x1
	ntagTrue       byte = 0x2
	ntagNumber     byte = 0x3
	ntagString     byte = 0x4
	ntagStringDict byte = 0x5 // reserved — the dictionary door (§3); a reader rejects it XX001
	ntagArray      byte = 0x6
	ntagObject     byte = 0x7
)

// writeUvarint appends an unsigned LEB128 varint (7 bits/byte, high bit = continuation) — the
// count/length codec for the jsonb node bodies (spec/design/json.md §2.1).
func writeUvarint(out []byte, v uint64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v == 0 {
			return append(out, b)
		}
		out = append(out, b|0x80)
	}
}

// appendVarbytes appends a varbytes body — text, bpchar, bytea, json, jsonpath, or a varbytes host
// value: its byte length as a varint, then the bytes (format.md "Value codec", v94).
func appendVarbytes(out []byte, body string) []byte {
	out = slices.Grow(out, maxVarbytesLen+len(body))
	return append(writeUvarint(out, uint64(len(body))), body...)
}

// maxVarbytesLen is the longest length prefix of a varbytes body: a u32 in LEB128.
const maxVarbytesLen = 5

// varbytesSpan is the payload [start, end) of the varbytes body at buf[pos:]. ok is false for a
// truncated body, or a length that is over a u32 or not the shortest encoding: equal values have
// equal bodies, which the encoded-span filters rely on.
func varbytesSpan(buf []byte, pos int) (start, end int, ok bool) {
	var n uint64
	for i := 0; i < maxVarbytesLen && pos+i < len(buf); i++ {
		b := buf[pos+i]
		n |= uint64(b&0x7f) << (7 * i)
		if b&0x80 != 0 {
			continue
		}
		start = pos + i + 1
		if (b == 0 && i > 0) || n > uint64(len(buf)-start) || n > math.MaxUint32 {
			return 0, 0, false
		}
		return start, start + int(n), true
	}
	return 0, 0, false
}

// takeVarbytes reads the varbytes body at pos and returns its payload. XX001 when it is malformed.
func takeVarbytes(buf []byte, pos *int) ([]byte, error) {
	start, end, ok := varbytesSpan(buf, *pos)
	if !ok {
		return nil, newError(DataCorrupted, "malformed or truncated value length")
	}
	*pos = end
	return buf[start:end], nil
}

// readUvarint reads an unsigned LEB128 varint (inverse of writeUvarint). XX001 on a truncated or
// over-64-bit value.
func readUvarint(buf []byte, pos *int) (uint64, error) {
	var result uint64
	var shift uint32
	for {
		b, err := readU8(buf, pos)
		if err != nil {
			return 0, err
		}
		if shift >= 64 || (shift == 63 && b > 1) {
			return 0, newError(DataCorrupted, "jsonb varint overflows u64")
		}
		result |= uint64(b&0x7f) << shift
		if b&0x80 == 0 {
			return result, nil
		}
		shift += 7
	}
}

// encodeDecimalBody appends a decimal value's BODY (no presence tag): flags(sign) ‖ u16 scale ‖
// u16 ndigits ‖ groups (base-10^4, MS-first) — the ntagNumber payload and the inverse of
// decodeDecimalBody.
func encodeDecimalBody(d Decimal, out []byte) []byte {
	neg, scale, groups := d.toCodec()
	var flags byte
	if neg {
		flags = 1 // bit0 = sign
	}
	out = append(out, flags)
	out = appendU16(out, uint16(scale))
	out = appendU16(out, uint16(len(groups)))
	for _, g := range groups {
		out = appendU16(out, g)
	}
	return out
}

// encodeJsonbBody serializes a jsonb node tree into out (the body bytes — spec/design/json.md §2.1).
// Object members are already in canonical key order (the canonicalizer's invariant); each member's
// key is itself a string node (ntagString), so the dictionary door covers keys and values uniformly.
func encodeJsonbBody(node *JSONNode, out []byte) []byte {
	switch node.Kind {
	case JNull:
		return append(out, ntagNull)
	case JBool:
		if node.B {
			return append(out, ntagTrue)
		}
		return append(out, ntagFalse)
	case JNumber:
		out = append(out, ntagNumber)
		return encodeDecimalBody(node.Num, out)
	case JString:
		out = append(out, ntagString)
		out = writeUvarint(out, uint64(len(node.S)))
		return append(out, node.S...)
	case JArray:
		out = append(out, ntagArray)
		out = writeUvarint(out, uint64(len(node.Arr)))
		for i := range node.Arr {
			out = encodeJsonbBody(&node.Arr[i], out)
		}
		return out
	case JObject:
		out = append(out, ntagObject)
		out = writeUvarint(out, uint64(len(node.Obj)))
		for i := range node.Obj {
			out = append(out, ntagString)
			out = writeUvarint(out, uint64(len(node.Obj[i].Key)))
			out = append(out, node.Obj[i].Key...)
			out = encodeJsonbBody(&node.Obj[i].Val, out)
		}
		return out
	default:
		panic("BUG: unknown jsonb node kind in encodeJsonbBody")
	}
}

// decodeJsonbBody deserializes a jsonb node from buf at pos (inverse of encodeJsonbBody). A nonzero
// flag nibble, the reserved ntagStringDict (no dictionary slice yet), or an unknown kind is XX001
// data_corrupted (spec/design/json.md §3.1/§6.3).
func decodeJsonbBody(buf []byte, pos *int, mode decodeMode) (JSONNode, error) {
	return decodeJsonbNode(buf, pos, mode, 0)
}

// decodeJsonbNode is decodeJsonbBody at container nesting depth. A conformant engine never writes a
// body deeper than maxJSONDepth, so entering a deeper container is XX001 — checked BEFORE recursing,
// which bounds this decoder's own recursion (spec/design/json.md §6.4).
func decodeJsonbNode(buf []byte, pos *int, mode decodeMode, depth int) (JSONNode, error) {
	tag, err := readU8(buf, pos)
	if err != nil {
		return JSONNode{}, err
	}
	if tag&0xf0 != 0 {
		return JSONNode{}, newError(DataCorrupted, "jsonb node tag has a reserved flag bit set")
	}
	switch tag & 0x0f {
	case ntagNull:
		return JSONNode{Kind: JNull}, nil
	case ntagFalse:
		return JSONNode{Kind: JBool, B: false}, nil
	case ntagTrue:
		return JSONNode{Kind: JBool, B: true}, nil
	case ntagNumber:
		dv, err := decodeDecimalBody(buf, pos, mode)
		if err != nil {
			return JSONNode{}, err
		}
		if !mode.constructs() {
			return JSONNode{}, nil // skip-mode placeholder (decimal body advanced, not built)
		}
		return JSONNode{Kind: JNumber, Num: *dv.decimal()}, nil
	case ntagString:
		s, err := decodeJsonbString(buf, pos, mode)
		if err != nil {
			return JSONNode{}, err
		}
		if !mode.constructs() {
			return JSONNode{}, nil // skip-mode placeholder
		}
		return JSONNode{Kind: JString, S: s}, nil
	case ntagStringDict:
		return JSONNode{}, newError(DataCorrupted, "jsonb string-dictionary reference before the dictionary slice")
	case ntagArray:
		depth, err := jsonbDescend(depth)
		if err != nil {
			return JSONNode{}, err
		}
		count, err := readUvarint(buf, pos)
		if err != nil {
			return JSONNode{}, err
		}
		var elems []JSONNode
		if mode.constructs() {
			elems = make([]JSONNode, 0, minCap(count))
		}
		for i := uint64(0); i < count; i++ {
			child, err := decodeJsonbNode(buf, pos, mode, depth)
			if err != nil {
				return JSONNode{}, err
			}
			if mode.constructs() {
				elems = append(elems, child)
			}
		}
		return JSONNode{Kind: JArray, Arr: elems}, nil
	case ntagObject:
		depth, err := jsonbDescend(depth)
		if err != nil {
			return JSONNode{}, err
		}
		count, err := readUvarint(buf, pos)
		if err != nil {
			return JSONNode{}, err
		}
		var members []JSONMember
		if mode.constructs() {
			members = make([]JSONMember, 0, minCap(count))
		}
		for i := uint64(0); i < count; i++ {
			// Each member's key is a string node (ntagString / reserved ntagStringDict).
			ktag, err := readU8(buf, pos)
			if err != nil {
				return JSONNode{}, err
			}
			if ktag&0xf0 != 0 {
				return JSONNode{}, newError(DataCorrupted, "jsonb object key tag has a reserved flag bit set")
			}
			switch ktag & 0x0f {
			case ntagString:
				// fall through to read the key payload below
			case ntagStringDict:
				return JSONNode{}, newError(DataCorrupted, "jsonb string-dictionary reference before the dictionary slice")
			default:
				return JSONNode{}, newError(DataCorrupted, "jsonb object key is not a string node")
			}
			key, err := decodeJsonbString(buf, pos, mode)
			if err != nil {
				return JSONNode{}, err
			}
			val, err := decodeJsonbNode(buf, pos, mode, depth)
			if err != nil {
				return JSONNode{}, err
			}
			if mode.constructs() {
				members = append(members, JSONMember{Key: key, Val: val})
			}
		}
		return JSONNode{Kind: JObject, Obj: members}, nil
	default:
		return JSONNode{}, newError(DataCorrupted, "unknown jsonb node tag")
	}
}

// jsonbDescend enters one jsonb container level while decoding: the new depth, or XX001 past
// maxJSONDepth (spec/design/json.md §6.4 gate 3).
func jsonbDescend(depth int) (int, error) {
	if depth >= maxJSONDepth {
		return 0, newError(DataCorrupted,
			fmt.Sprintf("jsonb nesting depth exceeds the maximum of %d", maxJSONDepth))
	}
	return depth + 1, nil
}

// minCap bounds a decoded count's preallocation (the Rust .min(1024) guard) so a corrupt huge count
// cannot force a giant allocation before the bytes are read.
func minCap(count uint64) int {
	if count > 1024 {
		return 1024
	}
	return int(count)
}

// decodeJsonbString reads a ntagString payload (varint len ‖ UTF-8 bytes) after its tag has been
// consumed.
func decodeJsonbString(buf []byte, pos *int, mode decodeMode) (string, error) {
	n, err := readUvarint(buf, pos)
	if err != nil {
		return "", err
	}
	sb, err := take(buf, pos, int(n))
	if err != nil {
		return "", err
	}
	if !mode.constructs() {
		return "", nil // skip: advance past the bytes, no copy / no UTF-8 validation
	}
	if !utf8.Valid(sb) {
		return "", newError(DataCorrupted, "non-UTF-8 jsonb string")
	}
	return string(sb), nil
}

func encodeScalar(ty scalarType, v Value) []byte {
	if v.kind == ValHost {
		// A host value is encoded as the value of its class (host-types.md §8); ty is the column's
		// carrier scalar. bytes(n): a fixed n-byte body, NO length prefix (format.md; uuid's).
		if ty == carrierBytes {
			out := make([]byte, 0, 1+len(v.str()))
			out = append(out, 0x00) // present
			return append(out, v.str()...)
		}
		if body, ok := v.ref.(string); ok {
			// varbytes (bytea's, the preloaded type, among them): the compact length-prefixed body
			// text shares.
			return appendVarbytes([]byte{0x00}, body)
		}
		v = v.hostCarrier()
	}
	switch v.kind {
	case ValNull:
		return encodeNullable(ty, nil)
	case valUnfetched:
		// An unfetched reference is resolved before any encode/plan (the scan layer for reads,
		// the commit encoder writes a deferred value from its stored bytes — large-values.md §15).
		panic("BUG: encoding an unfetched large value")
	case ValComposite:
		// A composite value is encoded by encodeValue's composite arm, never here.
		panic("BUG: a composite value reached the scalar codec")
	case ValArray:
		// An array value is encoded by encodeValue's array arm, never here.
		panic("BUG: an array value reached the scalar codec")
	case ValRange:
		// A range value is encoded by encodeValue's range arm, never here.
		panic("BUG: a range value reached the scalar codec")
	case ValEnum:
		panic("BUG: an enum value reached the scalar codec")
	case ValJSON, ValJSONPath:
		// json: the verbatim text body, length-prefixed exactly like text (spec/design/json.md §4);
		// jsonpath: its canonical text, stored exactly as json's (jsonpath.md §1, format v75).
		return appendVarbytes([]byte{0x00}, v.str())
	case ValJSONB:
		// jsonb: present tag, then the self-delimiting tagged-node tree (spec/design/json.md §2).
		out := []byte{0x00} // present
		return encodeJsonbBody(v.jsonb(), out)
	case ValText, ValBpchar:
		// text / bpchar (UTF-8) and a varbytes host body (bytea's among them, above) share the
		// compact length-prefixed body; all hold their bytes in Str, so the on-disk form is
		// identical.
		return appendVarbytes([]byte{0x00}, v.str())
	case ValBool:
		b := byte(0x00)
		if v.boolVal() {
			b = 0x01
		}
		return []byte{0x00, b} // present tag + bool-byte (0x00 false, 0x01 true)
	case ValDecimal:
		// Decimal value codec (spec/fileformat/format.md): tag, flags (sign), u16 scale, u16
		// ndigits, then that many big-endian base-10^4 coefficient groups (MS-first).
		neg, scale, groups := v.decimal().toCodec()
		out := make([]byte, 0, 6+len(groups)*2)
		out = append(out, 0x00) // present
		var flags byte
		if neg {
			flags = 1 // bit0 = sign
		}
		out = append(out, flags)
		out = appendU16(out, uint16(scale))
		out = appendU16(out, uint16(len(groups)))
		for _, g := range groups {
			out = appendU16(out, g)
		}
		return out
	case ValInterval:
		// Fixed 16-byte body: i32 months, i32 days, i64 micros — big-endian two's-complement,
		// no sign-flip (a value codec, not an order-preserving key) — spec/fileformat/format.md.
		out := make([]byte, 0, 1+16)
		out = append(out, 0x00) // present
		out = appendU32(out, uint32(v.interval().Months))
		out = appendU32(out, uint32(v.interval().Days))
		m := uint64(v.interval().Micros)
		out = append(out, byte(m>>56), byte(m>>48), byte(m>>40), byte(m>>32),
			byte(m>>24), byte(m>>16), byte(m>>8), byte(m))
		return out
	case ValFloat64:
		// Fixed 8-byte body, NO length prefix: the IEEE bits big-endian (format.md code 12). VERBATIM
		// for every value EXCEPT NaN: a -0.0 keeps its sign bit and ±Inf/finite keep theirs, but a
		// NaN is canonicalized to the single quiet pattern 0x7FF8000000000000. A NaN's payload is
		// core-specific (math.NaN() is …001, hardware Inf-Inf is the negative 0xFFF8…), so the codec
		// re-canonicalizes it to keep a stored NaN cross-core byte-identical (spec/design/float.md §10,
		// determinism.md §4). The -0→+0 collapse is a comparison/key concern only, NOT applied here.
		bits := uint64(v.num)
		if math.IsNaN(math.Float64frombits(bits)) {
			bits = 0x7FF8000000000000
		}
		out := make([]byte, 0, 1+8)
		out = append(out, 0x00) // present
		return append(out, byte(bits>>56), byte(bits>>48), byte(bits>>40), byte(bits>>32),
			byte(bits>>24), byte(bits>>16), byte(bits>>8), byte(bits))
	case ValFloat32:
		// Fixed 4-byte body, NO length prefix: the IEEE bits big-endian (format.md code 13). VERBATIM
		// except a NaN is canonicalized to the single quiet pattern 0x7FC00000 (see ValFloat64).
		bits := uint32(v.num)
		if math.IsNaN(float64(math.Float32frombits(bits))) {
			bits = 0x7FC00000
		}
		out := make([]byte, 0, 1+4)
		out = append(out, 0x00) // present
		return appendU32(out, bits)
	default:
		n := v.num
		return encodeNullable(ty, &n)
	}
}

func appendU16(b []byte, v uint16) []byte { return append(b, byte(v>>8), byte(v)) }

// appendString writes a u16-length-prefixed UTF-8 string (the catalog's name/string encoding).
func appendString(b []byte, s string) []byte {
	b = appendU16(b, uint16(len(s)))
	return append(b, s...)
}

func appendU32(b []byte, v uint32) []byte {
	return append(b, byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
}

// appendI64 appends v as 8 big-endian two's-complement bytes (the sequence-entry field encoding).
func appendI64(b []byte, v int64) []byte {
	var s [8]byte
	binary.BigEndian.PutUint64(s[:], uint64(v))
	return append(b, s[:]...)
}

// toImage serializes the whole committed state to one on-disk image (format.md). A thin wrapper
// over Snapshot.toImage for the committed snapshot — txid is written into both meta slots. (The
// writer's working snapshot is serialized directly via Snapshot.toImage at commit; this serves
// callers/tests holding a *Engine.)
func (db *engine) toImage(pageSize uint32, txid uint64) ([]byte, error) {
	return db.committed.ToImage(pageSize, txid)
}

// pageSizeValid reports whether ps is a legal page size: a power of two within
// [minPageSize, maxPageSize] (format.md *Page model* — the nine values {256, 512, … 65536}).
// Power-of-two keeps every page boundary sector-aligned (the SSD target, CLAUDE.md §9) and shrinks
// the legal set; the ps != 0 guard also keeps the pager's pageSize divisor non-zero.
func pageSizeValid(ps int) bool {
	return ps != 0 && ps&(ps-1) == 0 && ps >= minPageSize && ps <= maxPageSize
}

// ToImage serializes this snapshot's whole state to one on-disk image (format.md). pageSize
// is recorded in the meta page; txid is written into both meta slots. A collecting sink over
// writeImage.
func (s *snapshot) ToImage(pageSize uint32, txid uint64) ([]byte, error) {
	return s.toImageSealed(pageSize, txid, nil)
}

// toImageSealed is ToImage of an encrypted database when codec is set: its key block copy at pages 2
// and 3, every body page sealed (spec/fileformat/encrypted.md §4–§7).
func (s *snapshot) toImageSealed(pageSize uint32, txid uint64, codec *pageCodec) ([]byte, error) {
	ps := int(pageSize)
	var image []byte
	_, err := s.writeImage(pageSize, txid, codec, func(index uint32, page []byte) error {
		off := int(index) * ps
		if len(image) < off+ps {
			image = append(image, make([]byte, off+ps-len(image))...)
		}
		copy(image[off:off+ps], page)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return image, nil
}

// checkPageSize is the 0A000 check on a page size an image is built at: a power of two in
// [minPageSize, maxPageSize] (format.md *Page model*), and at least minEncryptedPageSize when the
// image is encrypted. Create and CreateMemory both run it before building anything, so an
// in-memory database refuses the same sizes a file does (api.md §2.1).
func checkPageSize(ps int, encrypted bool) error {
	if ps < minPageSize || (encrypted && ps < minEncryptedPageSize) {
		return newError(FeatureNotSupported, "page size too small for the format")
	}
	if ps > maxPageSize {
		return newError(FeatureNotSupported, "page size too large for the format")
	}
	if ps&(ps-1) != 0 {
		return newError(FeatureNotSupported, "page size must be a power of two")
	}
	return nil
}

// writeImage streams this snapshot's from-scratch image (the bytes ToImage returns) to sink one full
// page at a time, as (page index, page bytes), and returns the image's page count. Pages arrive in no
// particular index order; both meta slots arrive last. The sink sees each page exactly once, so a
// file sink writes the image in bounded memory — host compaction (Database.Compact,
// spec/design/api.md §2.6) relies on this to rewrite a larger-than-RAM file without a whole-image
// buffer. With codec the image is the encrypted variant (encrypted.md): the codec's key block at pages
// 2 and 3, body pages from 4, sealed in seal order (§7).
func (s *snapshot) writeImage(pageSize uint32, txid uint64, codec *pageCodec, sink func(index uint32, page []byte) error) (uint32, error) {
	ps := int(pageSize)
	if err := checkPageSize(ps, codec != nil); err != nil {
		return 0, err
	}
	seal := sealer{ps: ps, cap: capOf(pageSize, codec != nil), codec: codec}.stamped(txid)
	pcap := seal.cap
	// Every check that can refuse the image runs before the first page is sealed.
	if err := checkCatalogTextLengths(s); err != nil {
		return 0, err
	}

	// An encrypted image's key block: the same copy at pages 2 and 3 (encrypted.md §5).
	if codec != nil {
		block := codec.keyBlockPage(ps)
		if err := sink(2, block); err != nil {
			return 0, err
		}
		if err := sink(3, block); err != nil {
			return 0, err
		}
	}

	// Tables in ascending name byte order (no map-iteration order leak).
	keys := make([]string, 0, len(s.tables))
	for k := range s.tables {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// Serialize each table's B-tree post-order, body pages allocated from the first body page. Each
	// page is emitted to the sink as soon as its bytes are final; children precede their parent so
	// parent child-pointers reference already-allocated (and sealed) pages (format.md).
	body := &pageSink{seal: seal, sink: sink}
	rootDataPage := make([]pageRef, len(keys))
	indexRoots := make([][]pageRef, len(keys))
	nextIndex := pcap.firstBody()
	for ti, k := range keys {
		if root := s.stores[k].treeRoot(); root != nil {
			rp, np, err := serializeNode(root, s.stores[k], nextIndex, body)
			if err != nil {
				return 0, err
			}
			rootDataPage[ti] = rp
			nextIndex = np
		}
		// The table's index trees follow its data tree, in catalog (name) order
		// (spec/fileformat/format.md "From-scratch image").
		for _, idx := range s.tables[k].Indexes {
			var r pageRef
			if idx.Kind == indexGist {
				// Serialize the current GiST hierarchy (pages 5/6, gist.md §4.1),
				// allocating from the same counter.
				// Each node page streams to the sink as it is encoded, so the image never holds an
				// index's pages at once (host compaction's bounded memory, api.md §2.6).
				root, err := serializeGistIndex(s, s.tables[k], idx, pcap, nil, nil, func() uint32 { p := nextIndex; nextIndex++; return p },
					func(p gistPage) (pageTag, error) {
						return body.page(p.pageNo, p.pageType, p.itemCount, pageRef{}, p.payload)
					})
				if err != nil {
					return 0, err
				}
				r = root
			} else if istore := s.indexStores[idx.Name]; istore.treeRoot() != nil {
				rp, np, err := serializeNode(istore.treeRoot(), istore, nextIndex, body)
				if err != nil {
					return 0, err
				}
				r = rp
				nextIndex = np
			}
			indexRoots[ti] = append(indexRoots[ti], r)
		}
	}

	// The catalog tree follows the data; its root is the relocatable root_page
	// (spec/fileformat/format.md *Catalog*).
	// PROTOTYPE (leaf_sym.go): each table's symbol-table chain, renumbered like every page of the image.
	symRefs := make([]symChainRef, len(keys))
	for ti, k := range keys {
		st := s.stores[k]
		if !leafSymCol || !st.symTrained {
			continue
		}
		payload := appendColTables(nil, st.colTypes)
		var chain []dirtyPage
		first, err := writeOverflowChain(payload, seal, func() uint32 { p := nextIndex; nextIndex++; return p }, &chain)
		if err != nil {
			return 0, err
		}
		for _, o := range chain {
			if err := body.sink(o.index, o.bytes); err != nil {
				return 0, err
			}
		}
		symRefs[ti] = symChainRef{first: first, length: uint32(len(payload))}
	}
	// A from-scratch image does not carry the snapshot's catalog tree over. It builds one by putting
	// every entry, in ascending key order, into an empty tree (format.md *Catalog*), so the image's
	// catalog pages are a function of the catalog alone.
	store := newTableStore(pcap, catColTypes)
	if _, err := s.syncCatalog(store, nil, keys, rootDataPage, indexRoots, symRefs, pcap); err != nil {
		return 0, err
	}
	var root pageRef
	if r := store.treeRoot(); r != nil {
		rp, np, err := serializeNode(r, store, nextIndex, body)
		if err != nil {
			return 0, err
		}
		root, nextIndex = rp, np
	}
	meta := metaPage(pcap, pageSize, txid, root, nextIndex, pageRef{}, nextIndex-pcap.firstBody())
	for slot := uint32(0); slot < 2; slot++ {
		m := append([]byte(nil), meta...)
		if codec != nil {
			if err := codec.sealMeta(slot, m, nil); err != nil {
				return 0, err
			}
		}
		if err := sink(slot, m); err != nil {
			return 0, err
		}
	}
	return nextIndex, nil
}

// pageSink is the from-scratch serializer's page output: it builds each page's stored bytes through
// the sealer and hands them to the caller's sink.
type pageSink struct {
	seal sealer
	sink func(index uint32, page []byte) error
}

// page emits one B-tree/GiST page and returns the tag a pointer to it binds.
func (b *pageSink) page(index uint32, pageType byte, itemCount uint32, next pageRef, payload []byte) (pageTag, error) {
	bytes, tag, err := b.seal.page(index, pageType, 0, itemCount, next, payload)
	if err != nil {
		return noTag, err
	}
	return tag, b.sink(index, bytes)
}

// serializeGistIndex writes the R-tree directly (gist.md §4.1). A writer's
// path copies can include untouched, already-persisted child references.
// alloc hands out page numbers (a counter for the whole image, the free-list allocator for an
// incremental commit); emit receives each node page, in post-order, once its bytes are final.
// Returns the root (with its tag in an encrypted file); an empty index emits no page and returns root
// 0. emit returns the tag of the page it stored, which an interior entry binds (encrypted.md §2).
func serializeGistIndex(s *snapshot, table *catTable, idx indexDef, pcap pageCap, paging *sharedPaging, kept map[uint32]bool, alloc func() uint32, emit func(gistPage) (pageTag, error)) (pageRef, error) {
	// Each key selects a bound codec from its column or stored expression result type.
	ops := idx.gistOps(table.Columns)
	tree, err := s.currentGistTree(idx.Name, ops)
	if err != nil || tree.isEmpty() {
		return pageRef{}, err
	}
	w := gistPageWriter{ops: ops, tagLen: pcap.tag, alloc: alloc, paging: paging, kept: kept}
	// Check for overlong keys before makePage can truncate a node.
	w.emit = func(p gistPage) (pageTag, error) {
		if len(p.payload) > pcap.c {
			return noTag, newError(DataCorrupted, "GiST node overflows its page")
		}
		return emit(p)
	}
	return w.serialize(tree.root)
}

// serializeNode serializes one node and its subtree post-order, emitting each page to body, and returns
// this node's assigned page index and the next free index. A leaf's payload is its records; an
// interior's is its N+1 child pointers (big-endian u32) then its N records (format.md). A node whose
// payload would exceed the page is an oversized record (over RECORD_MAX) — feature_not_supported.
func serializeNode(n *pnode, store *tableStore, nextIndex uint32, body *pageSink) (pageRef, uint32, error) {
	colTypes := store.colTypes
	pcap := body.seal.cap
	childPages := make([]pageRef, len(n.children))
	for i, c := range n.children {
		// Whole-image serialize renumbers pages from scratch. Under B3 (bplus-reshape.md) every
		// database — in-memory included — is demand-paged, so a clean leaf may be an OnDisk
		// reference into the source store: fault it through the store's pool for the duration of
		// its own serialization (whole-image serialize is not a hot path).
		child := c.node
		if child == nil {
			faulted, err := store.faultLeaf(c.ref())
			if err != nil {
				return pageRef{}, 0, err
			}
			child = faulted
		}
		cp, np, err := serializeNode(child, store, nextIndex, body)
		if err != nil {
			return pageRef{}, 0, err
		}
		childPages[i] = cp
		nextIndex = np
	}
	index := nextIndex
	nextIndex++

	// Encode a leaf's records, spilling over-large values to overflow pages allocated after this
	// node's index (post-order traversal + record-then-column order → deterministic, golden-pinnable
	// layout; only LEAVES allocate chains in v24). A LEAF is column-major (PAX — encodeLeafPAX); an
	// INTERIOR node is the record-free keys+children skeleton (encodeInterior), format.md. A leaf's
	// chains are sealed while its values are encoded, before the leaf (encrypted.md §7).
	var ovf []dirtyPage
	take := func() uint32 { p := nextIndex; nextIndex++; return p }
	var payload []byte
	pageType := pageLeaf
	if len(n.children) > 0 {
		pageType = pageInterior
		payload = encodeInterior(n.keys, childPages, pcap)
	} else {
		n.closeGap()
		// A leaf may be Packed here: a demand-paged load keeps leaves as page blocks and toImage
		// re-serializes them. Materialize through the seam (decodedRows reconstructs a Packed leaf,
		// clones a Decoded one). A deferred large value is written from its stored bytes, its chain
		// copied into the renumbered image (large-values.md §15). Whole-image serialize is not a hot
		// path (create's empty image / golden generator / toImage canonical / compaction), so the
		// clones are acceptable (packed-leaf.md §7).
		rows, err := n.decodedRows()
		if err != nil {
			return pageRef{}, 0, err
		}
		payload, err = encodeLeafPAX(colTypes, store.shape.keyLen, n.keyViews(), rows, body.seal, take, &ovf, &chainSource{paging: store.paging}, n.leafTabs(pcap, store.shape), leafSymCol && n.needsSym(pcap, store.shape))
		if err != nil {
			return pageRef{}, 0, err
		}
	}
	if len(payload) > pcap.c {
		return pageRef{}, 0, newError(FeatureNotSupported, "a record larger than the per-row limit is not supported")
	}
	for _, o := range ovf {
		if err := body.sink(o.index, o.bytes); err != nil {
			return pageRef{}, 0, err
		}
	}
	tag, err := body.page(index, pageType, uint32(n.keyLen()), pageRef{}, payload)
	if err != nil {
		return pageRef{}, 0, err
	}
	return pageRef{page: index, tag: tag}, nextIndex, nil
}

// dirtyPage is one full pageSize image awaiting a pwrite at its index (P6.1 part B).
type dirtyPage struct {
	index uint32
	bytes []byte
}

// incrementalWrite is the pages an incremental commit must write durably, plus the new catalog root
// and high-water for the meta slot (spec/fileformat/format.md, P6.1 part B). file.go pwrites pages,
// then publishes rootPage/pageCount in the alternate meta slot.
type incrementalWrite struct {
	pages []dirtyPage
	// root is the catalog tree's root (with its tag in an encrypted file).
	root      pageRef
	pageCount uint32
	// freeRemaining is the free-list entries this commit did not consume by its tree/catalog pages —
	// all pages dead at the fallback (prior) snapshot, so safe to overwrite this commit. The durable
	// path draws its persisted page_type 7 free-list pages from these (never the high-water) and
	// reclaims this commit's fresh orphans into the persisted list too (serializeFreeList / planFreeList).
	freeRemaining []uint32
	// kept is the committed tree pages the new snapshot still references at the boundary of its dirty
	// region: every clean node or OnDisk leaf a dirty node points at, and every clean tree root. Their
	// subtrees are shared with the previous snapshot, so the live-page delta skips them
	// (liveCount.after, spec/design/memory.md §8.7).
	kept map[uint32]bool
	// sharedChains is the first page of every overflow chain a rewritten record kept (large-values.md
	// §15): the chain is shared with the previous snapshot, so the live-page delta does not count it as
	// orphaned with the leaf that held it before.
	sharedChains map[uint32]bool
	// gistRoots contains all resulting GiST roots, including retained and
	// empty indexes. Publication installs them only if the commit succeeds.
	gistRoots map[string]*gistTree
	// catGrew says the commit adds a catalog entry or lengthens one: the catalog clause of the storage
	// limit's repair exemption (memory.md §8.3).
	catGrew bool
	// Deferral (remap.go): retained is the pages that kept their place though the live-page delta
	// counts them as replaced; remap the remap list this commit publishes (nil: the meta carries
	// none).
	retained uint32
	remap    *remapState
	// retainedIDs is the pages the retained interiors kept (remap.go). They are still live,
	// but the orphan walk descends into the previous snapshot's node at each of them — it must, to
	// reach the leaves and chains orphaned underneath — and would list the page itself, so the
	// incremental reclamation filters them out (incr_reclaim.go). Recording them in kept instead is
	// wrong: that would also skip the subtree, hiding those leaves and chains from the live-page delta.
	retainedIDs []uint32
}

// pageAlloc hands out page indices for an incremental commit: the free-list first (lowest index, the
// pages a prior root abandoned — spec/fileformat/format.md *Reclamation*), then fresh indices at the
// high-water once the free-list is exhausted. The free-list is pre-sorted ascending, so lowest-first
// allocation is deterministic and the bytes stay cross-core identical. Reusing a free page is
// torn-write-safe: it left the free-list only here, becoming part of the new committed version, so it
// is reachable from no fallback snapshot.
type pageAlloc struct {
	free      []uint32
	cursor    int
	next      uint32
	exhausted bool
	// reuse gates whether this commit draws from the free-list. false ⇒ allocate high-water only,
	// leaving the whole free-list unconsumed (cursor stays 0, so freeRemaining carries it all through
	// for persistence): the reader-liveness watermark defers reusing a page a still-open reader on an
	// older snapshot could observe (transactions.md §8 — the free-list generation gate). Reconstruct-on-open
	// and the single-handle case leave it true (oldest_live == committed ⇒ no page is still observed),
	// so the on-disk byte layout is unchanged whenever no reader pins an older version.
	reuse bool
	// allowed, when set, restricts reuse to these free pages — while a relaxed batch is pending, only
	// the pages already free at the floor (spec/design/validated-cow.md §4 rule 3). A free page it
	// passes over stays on the list (skipped). nil allows every free page.
	allowed map[uint32]bool
	skipped []uint32
}

func (a *pageAlloc) take() uint32 {
	for a.reuse && a.cursor < len(a.free) {
		p := a.free[a.cursor]
		a.cursor++
		if a.allowed == nil || a.allowed[p] {
			return p
		}
		a.skipped = append(a.skipped, p)
	}
	p := a.next
	if p == ^uint32(0) {
		a.exhausted = true
		return p
	}
	a.next++
	return p
}

// incrementalImage assembles the dirty body pages + freshly-rewritten catalog for an incremental
// commit, appending page allocation from startPage (the on-disk high-water) — the write path's
// counterpart to the whole-image ToImage (spec/fileformat/format.md, *Allocation & incremental
// commit*). Only dirty nodes are emitted (clean subtrees keep their pages — the incremental win); the
// catalog tree is edited for the entries that changed (a moved root is its table's state entry) and
// its dirty nodes are written like any tree's. The dirty nodes'
// set-once page ids are assigned here. The page size was validated at file creation, so no size check
// is repeated.
func (s *snapshot) incrementalImage(pageSize, startPage uint32, free []uint32, reuse bool, paging *sharedPaging) (incrementalWrite, error) {
	return s.incrementalImageAllowed(pageSize, startPage, free, reuse, nil, paging)
}

// incrementalImageAllowed is incrementalImage with reuse restricted to allowed (nil: every free page).
func (s *snapshot) incrementalImageAllowed(pageSize, startPage uint32, free []uint32, reuse bool, allowed map[uint32]bool, paging *sharedPaging) (incrementalWrite, error) {
	return s.incrementalImageDeferred(pageSize, startPage, free, reuse, allowed, paging, nil)
}

// incrementalImageDeferred is incrementalImageAllowed under the deferred-interior prototype (remap.go):
// with d set, interiors whose only change is a child's page keep their page.
func (s *snapshot) incrementalImageDeferred(pageSize, startPage uint32, free []uint32, reuse bool, allowed map[uint32]bool, paging *sharedPaging, d *deferCtx) (incrementalWrite, error) {
	ps := int(pageSize)
	seal := sealerOf(ps, paging).stamped(s.txid) // s.txid is the txid this commit publishes
	pcap := seal.cap
	// Every check that can refuse the commit runs before the first page is sealed, so a refusal draws
	// no nonce (encrypted.md §8).
	if err := checkCatalogTextLengths(s); err != nil {
		return incrementalWrite{}, err
	}

	keys := make([]string, 0, len(s.tables))
	for k := range s.tables {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// Allocate from the free-list first (reclaiming dead pages), then extend the file — unless the
	// watermark defers reuse (reuse false), in which case only the high-water is drawn and the whole
	// free-list carries through unconsumed for persistence (pageAlloc.reuse, transactions.md §8).
	alloc := &pageAlloc{free: free, next: startPage, reuse: reuse, allowed: allowed}

	var pages []dirtyPage
	kept := make(map[uint32]bool)
	shared := make(map[uint32]bool)
	var gistRoots map[string]*gistTree
	rootDataPage := make([]pageRef, len(keys))
	indexRoots := make([][]pageRef, len(keys))
	var indexColTypes []colType
	for ti, k := range keys {
		if root := s.stores[k].treeRoot(); root != nil {
			rp, err := serializeDirty(root, s.stores[k].colTypes, s.stores[k].shape.keyLen, s.stores[k].memo, seal, alloc, &pages, kept, shared, paging, d)
			if err != nil {
				return incrementalWrite{}, err
			}
			rootDataPage[ti] = rp
		}
		// The table's index trees follow its data tree, in catalog (name) order — only
		// their dirty nodes are written, like any tree (spec/fileformat/format.md
		// "Allocation & incremental commit").
		for _, idx := range s.tables[k].Indexes {
			var r pageRef
			if idx.Kind == indexGist {
				root, err := serializeGistIndex(s, s.tables[k], idx, pcap, paging, kept, alloc.take, func(p gistPage) (pageTag, error) {
					bytes, tag, err := seal.page(p.pageNo, p.pageType, 0, p.itemCount, pageRef{}, p.payload)
					if err != nil {
						return noTag, err
					}
					pages = append(pages, dirtyPage{index: p.pageNo, bytes: bytes})
					return tag, nil
				})
				if err != nil {
					return incrementalWrite{}, err
				}
				r = root
				if gistRoots == nil {
					gistRoots = make(map[string]*gistTree)
				}
				gistRoots[idx.Name] = newDiskGistTree(paging, idx.gistOps(s.tables[k].Columns), root, alloc.next)
			} else if root := s.indexStores[idx.Name].treeRoot(); root != nil {
				rp, err := serializeDirty(root, indexColTypes, 0, nil, seal, alloc, &pages, kept, shared, paging, d)
				if err != nil {
					return incrementalWrite{}, err
				}
				r = rp
			}
			indexRoots[ti] = append(indexRoots[ti], r)
		}
	}

	// PROTOTYPE (leaf_sym.go): a table's symbol tables are written once, to an overflow chain of their
	// own, by the first commit after they are trained; later commits keep the chain (its first page
	// joins kept, so the live count does not orphan it).
	if leafSymCol {
		for _, k := range keys {
			st := s.stores[k]
			switch {
			case !st.symTrained:
			case st.symChain.page != 0:
				kept[st.symChain.page] = true
			default:
				payload := appendColTables(nil, st.colTypes)
				first, err := writeOverflowChain(payload, seal, alloc.take, &pages)
				if err != nil {
					return incrementalWrite{}, err
				}
				st.symChain, st.symChainLen = first, uint32(len(payload))
			}
		}
	}
	// The catalog tree (format.md *Catalog*, *Commit*): edit it now that the other trees' roots are
	// known, then write its dirty nodes like any tree's.
	store := s.catStore(pcap)
	sync, err := s.syncCatalog(store, s.catSync, keys, rootDataPage, indexRoots, s.symRefs(keys), pcap)
	if err != nil {
		return incrementalWrite{}, err
	}
	if s.catMustWrite && len(pages) == 0 && dirtyNodes(store.treeRoot()) == 0 {
		// A relaxed commit writes at least one page: put the database entry (catalog-tree.md §3.3).
		if err := catTouch(store); err != nil {
			return incrementalWrite{}, err
		}
	}
	if err := catMigrate(store, catMigrateTarget(s.catMigrate, alloc)); err != nil {
		return incrementalWrite{}, err
	}
	if d != nil {
		d.planCatalog(store.treeRoot())
	}
	var root pageRef
	if r := store.treeRoot(); r != nil {
		if root, err = serializeDirty(r, catColTypes, 0, store.memo, seal, alloc, &pages, kept, shared, paging, d); err != nil {
			return incrementalWrite{}, err
		}
	}
	sync.root = root.page // the tree's content is named by the page its root was just written to
	s.catSync = sync
	s.catGrew = s.catGrew || sync.grew
	if alloc.exhausted {
		return incrementalWrite{}, newError(ProgramLimitExceeded, "database page limit exceeded")
	}
	w := incrementalWrite{
		pages:         pages,
		root:          root,
		pageCount:     alloc.next,
		freeRemaining: append(alloc.skipped, alloc.free[alloc.cursor:]...),
		kept:          kept,
		sharedChains:  shared,
		gistRoots:     gistRoots,
		catGrew:       s.catGrew,
	}
	if d != nil {
		w.retained, w.remap, w.retainedIDs = d.retained, d.remap, d.retainedIDs
	}
	return w, nil
}

// serializeDirty assigns a page to one dirty node (and its dirty descendants) post-order, appending
// each as a full pageSize page to *pages, and returns this node's page index. A clean node (already
// persisted, page != 0) short-circuits: its whole subtree is on disk unchanged (copy-on-write only
// rebuilds the modified path), so nothing is written and its existing page is returned. The node's
// set-once page id is stored here — safe, as the working tree is owned by the single writer at commit.
// Page indices come from the allocator (free-list first, then the high-water). Mirrors serializeNode
// for the byte layout. Every clean node and OnDisk child it reaches is recorded in kept — the shared
// boundary the live-page delta skips (spec/design/memory.md §8.7).
func serializeDirty(n *pnode, colTypes []colType, keyLen int, memo *compressMemo, seal sealer, alloc *pageAlloc, pages *[]dirtyPage, kept, shared map[uint32]bool, paging *sharedPaging, d *deferCtx) (pageRef, error) {
	if n.page != 0 {
		kept[n.page] = true
		return n.ref(), nil
	}
	childPages := make([]pageRef, len(n.children))
	var moved []int
	for i, c := range n.children {
		// A resident child recurses (dirty descendants get pages); an OnDisk child is a clean leaf
		// already durable at its page — keep it, write nothing (the incremental-commit win).
		if c.node == nil {
			kept[c.page] = true
			childPages[i] = c.ref()
			continue
		}
		wasDirty := c.node.page == 0
		cp, err := serializeDirty(c.node, colTypes, keyLen, memo, seal, alloc, pages, kept, shared, paging, d)
		if err != nil {
			return pageRef{}, err
		}
		childPages[i] = cp
		if d != nil && wasDirty {
			moved = append(moved, i)
		}
	}
	if d != nil && len(n.children) > 0 && n.origin.page != 0 && d.retain[n.origin.page] {
		// Deferral (remap.go): an interior the plan retains keeps its page (deferred-interior.md
		// §9.4); each child that moved off the page its slot resolved to takes an entry keyed by this
		// page and that slot, overwriting any earlier one.
		for _, i := range moved {
			c := n.children[i].node
			if childPages[i].page != c.origin.page {
				d.remap.set(n.origin.page, uint16(i), childPages[i])
			}
		}
		if d.remap.len() > d.capacity {
			// planDeferral counted exactly the entries this adds, so this is a logic error.
			panic("deferral plan overran the remap list")
		}
		n.setRef(n.origin) // its page and, in an encrypted file, that page's tag
		n.stale = d.remap.keys(n.origin.page)
		d.retained++
		d.retainedIDs = append(d.retainedIDs, n.origin.page)
		return n.ref(), nil
	}
	// Encode a leaf's records, spilling over-large values to overflow pages drawn from the same
	// allocator (free-list first, then high-water — large-values.md §12). A dirty leaf may carry
	// rows the lazy load left deferred (a sibling row's mutation dirtied them), and an UPDATE's new
	// row carries its unassigned large values deferred: each is written from its stored bytes, and a
	// deferred external value keeps its existing chain (large-values.md §15) — no chain read, no
	// decompression, no chain write. An INTERIOR node is the record-free keys+children skeleton (v24)
	// — no values, no chains. A leaf's fresh overflow chains are sealed before the leaf (encrypted.md
	// §7), appended to pages as they are sealed.
	var payload []byte
	pageType := pageLeaf
	if len(n.children) > 0 {
		pageType = pageInterior
		payload = encodeInterior(n.keys, childPages, seal.cap)
	} else {
		n.closeGap()
		src := &chainSource{paging: paging, share: true}
		var err error
		var tabs []*symTable
		colCoded := false
		if leafSym || leafSymCol {
			shape := leafShapeFor(colTypes)
			shape.keyLen = keyLen
			tabs = n.leafTabs(seal.cap, shape)
			colCoded = leafSymCol && n.needsSym(seal.cap, shape)
		}
		if n.lazyBase != nil {
			payload, err = encodeLazyLeaf(n, colTypes, keyLen, seal, alloc.take, pages, src, memo)
		} else {
			payload, err = encodeLeafPAXMemo(colTypes, keyLen, n.keys, n.vals, seal, alloc.take, pages, src, tabs, colCoded, memo)
		}
		if err != nil {
			return pageRef{}, err
		}
		for _, p := range src.shared {
			shared[p] = true
		}
	}
	if len(payload) > seal.cap.c {
		return pageRef{}, newError(FeatureNotSupported, "a record larger than the per-row limit is not supported")
	}
	index := alloc.take()
	bytes, tag, err := seal.page(index, pageType, 0, uint32(n.keyLen()), pageRef{}, payload)
	if err != nil {
		return pageRef{}, err
	}
	ref := pageRef{page: index, tag: tag}
	n.setRef(ref)
	*pages = append(*pages, dirtyPage{index: index, bytes: bytes})
	return ref, nil
}

// newTempStorage builds a fresh per-domain storage identity for a TEMP snapshot (temp-tables.md §6,
// bplus-reshape.md): a private in-RAM memoryBlockStore read/written through the SAME pager + packed-leaf
// path as an in-memory database, with a PINNED (unbounded) pool — a temp domain is resident by
// definition (§5) — and within-session compaction ON, so its copy-on-write orphans are reclaimed rather
// than leaked (a temp store is never reopened, so reconstruct-on-open never runs). It seeds the store
// with the empty from-scratch image exactly as an in-memory database does (newInMemoryWithPageSize), so
// pagerFromStore reads the page size and pageCount starts past the meta slots. Zero file writes: this
// byte store is entirely separate from the main database file.
func newTempStorage(pageSize uint32) *storage {
	st, err := newScratchStorage(pageSize, nil)
	if err != nil {
		panic("a fresh temp image always opens: " + err.Error())
	}
	return st
}

// newScratchStorage is newTempStorage sealed under codec when it is set: a rebuild's scratch domain in
// the target layout (spec/design/encryption.md §5), sealed under a throwaway key when the target is
// encrypted.
func newScratchStorage(pageSize uint32, codec *pageCodec) (*storage, error) {
	image, err := newSnapshot(nil).toImageSealed(pageSize, 0, codec) // an empty image resolves nothing
	if err != nil {
		return nil, err
	}
	p, err := pagerFromStore(newMemoryBlockStore(image))
	if err != nil {
		return nil, err
	}
	p.codec = codec
	mt, _ := parseMeta(image[:pageSize])
	paging := newSharedPaging(p, math.MaxInt) // pinned/unbounded, mirroring an in-memory database
	// The domain's first snapshot is built empty, not loaded from this image, so its first commit
	// orphans the image's body pages (the empty catalog tree) rather than finding them by a walk.
	var initial []uint32
	for page := paging.cap().firstBody(); page < mt.pageCount; page++ {
		initial = append(initial, page)
	}
	return &storage{
		pageSize:             pageSize,
		pageCount:            mt.pageCount,
		paging:               paging,
		reclaimWithinSession: true,
		live:                 liveCount{live: uint32(len(initial))},
		initial:              initial,
	}, nil
}

// newAttachedStorage builds a fresh, empty in-RAM storage identity for a host-attached DATABASE-scoped
// in-memory database (spec/design/attached-databases.md §6) — the same recipe as newTempStorage (a
// memoryBlockStore seeded with the empty from-scratch image, a pinned/unbounded pool, within-session
// compaction on), differing only in that its root is DATABASE-scoped (published into roots.attached and
// pinned by the cross-session watermark) rather than session-private. In Slice 1b every attachment is
// in-memory; a file-backed attachment (Slice 2) would open a fileBlockStore here instead.
func newAttachedStorage(pageSize uint32) *storage {
	return newTempStorage(pageSize)
}

// LoadEngine reconstructs a database from an on-disk image (inverse of ToImage). Returns a
// structured data_corrupted (XX001) error for malformed input.
//
// B3 (bplus-reshape.md): the image becomes the engine's byte store — a memoryBlockStore read
// through the SAME demand-paged loader, pager, and Packed leaf path as a file (one read path; the
// eager whole-image readTree loader is gone). The pool is pinned (unbounded): an in-memory
// database is resident by definition (§5), so CacheBytes bounds only file-backed eviction and the
// observable default is unchanged. Basic image validation stays up front so a malformed image is
// XX001 before any store is built. env is the handle's Environment: referenced collations resolve
// against it.
func loadEngine(image []byte, env *Environment) (*engine, error) {
	if len(image) < 12 {
		return nil, newError(DataCorrupted, "image smaller than a meta header")
	}
	pageSize := int(binary.BigEndian.Uint32(image[8:12]))
	if !pageSizeValid(pageSize) || len(image) < pageSize*2 {
		return nil, newError(DataCorrupted, "invalid page size")
	}
	p, err := pagerFromStore(newMemoryBlockStore(image))
	if err != nil {
		return nil, err
	}
	return loadEnginePaged(p, math.MaxInt, env)
}

// LoadEnginePaged opens a file-backed database demand-paged (spec/design/pager.md, P6.4b): it loads
// only the interior B-tree skeleton resident, leaving each leaf an OnDisk page faulted through the
// bounded buffer pool on access — so the resident set is bounded by the pool, not the file size. The
// inverse of an incremental commit, reading pages through pgr instead of a whole image.
//
// This slice reads every leaf page once (to count its rows for length and mark it reachable for the
// free-list), then discards it — memory stays bounded (only the skeleton is retained), but open is
// O(pages). Making open O(skeleton) needs a per-subtree row count in the format (a deferred follow-on,
// pager.md §6); the residency win — a bounded resident set — already holds.
func loadEnginePaged(pgr *pager, capacity int, env *Environment) (*engine, error) {
	return loadEnginePagedCredential(pgr, capacity, env, nil)
}

// loadEnginePagedCredential is loadEnginePaged with the credential that unlocks an encrypted file
// (spec/fileformat/encrypted.md §5, §9): nil for a plaintext file.
func loadEnginePagedCredential(pgr *pager, capacity int, env *Environment, cred *Credential) (*engine, error) {
	pageSize := int(pgr.pageSize)
	if !pageSizeValid(pageSize) {
		return nil, newError(DataCorrupted, "invalid page size")
	}
	if err := unlockPager(pgr, cred, env); err != nil {
		return nil, err
	}
	paging := newSharedPaging(pgr, capacity)
	return loadEngineSharedPaging(paging, env)
}

// adoptHeldCodec prepares pgr to open with a page client's held codec (spec/design/encryption.md §8):
// the file must be encrypted (28P04 otherwise — it was decrypted since), and the codec adopts its
// selected key-block copy, so a later credential change or backup starts from the file's current
// generation. The load then authenticates the meta under the held key (XX001 when it does not).
func adoptHeldCodec(pgr *pager, codec *pageCodec) error {
	// The variant first: a file decrypted since may be smaller than an encrypted one can be.
	var pages [4][]byte
	for i := range 2 {
		var err error
		if pages[i], err = pgr.readBlock(uint32(i)); err != nil {
			return err
		}
	}
	suite, found, err := fileSuite(pages[0], pages[1])
	if err != nil {
		return err
	}
	if !found {
		return newError(DataCorrupted, "no complete valid meta page")
	}
	if suite == 0 {
		return newError(StaleKey, "the database is no longer encrypted; reopen it")
	}
	if int(pgr.pageSize) < minEncryptedPageSize || pgr.allocatedPages < firstBodyEncrypted {
		return newError(DataCorrupted, "encrypted file too small for its key block")
	}
	for i := 2; i < 4; i++ {
		if pages[i], err = pgr.readBlock(uint32(i)); err != nil {
			return err
		}
	}
	selected, err := selectKeyBlock(pages[2], pages[3])
	if err != nil {
		return err
	}
	codec.setKeyBlock(append([]byte(nil), selected...))
	pgr.codec = codec
	return nil
}

// unlockPager learns from the meta slots whether the file is encrypted and, if it is, unlocks it with
// cred (spec/fileformat/encrypted.md §5, §9), installing the codec the pager's paging context seals
// and opens pages with. A plaintext file opened with a credential is 28P03, an encrypted one without
// 28P02, a credential that does not unwrap the data key 28P01.
func unlockPager(pgr *pager, cred *Credential, env *Environment) error {
	if pgr.allocatedPages < 2 {
		// Too short for two meta slots: slot selection reports the corruption.
		if cred == nil {
			return nil
		}
		return newError(DataCorrupted, "no complete valid meta page")
	}
	slot0, err := pgr.readBlock(0)
	if err != nil {
		return err
	}
	slot1, err := pgr.readBlock(1)
	if err != nil {
		return err
	}
	suite, found, err := fileSuite(slot0, slot1)
	if err != nil {
		return err
	}
	switch {
	case !found:
		// Neither slot is CRC-valid: the file declares no variant, so the credential is neither
		// applicable nor inapplicable. Slot selection reports the corruption (XX001).
		return nil
	case suite == 0 && cred == nil:
		return nil
	case suite == 0:
		return newError(CredentialNotApplicable, "a credential was given for a database that is not encrypted")
	case cred == nil:
		return newError(CredentialRequired, "the database is encrypted; a credential is required")
	}
	if int(pgr.pageSize) < minEncryptedPageSize || pgr.allocatedPages < firstBodyEncrypted {
		return newError(DataCorrupted, "encrypted file too small for its key block")
	}
	page2, err := pgr.readBlock(2)
	if err != nil {
		return err
	}
	page3, err := pgr.readBlock(3)
	if err != nil {
		return err
	}
	codec, err := unlockCodec(page2, page3, cred, env.keyStream())
	if err != nil {
		return err
	}
	pgr.codec = codec
	return nil
}

// loadEngineSharedPaging reloads the newest committed root through an existing pager/pool while a
// shared-file participant holds commit SH. Co-resident body pages are append-only, so cached leaves
// remain valid and only the catalog/interior skeleton is rebuilt.
func loadEngineSharedPaging(paging *sharedPaging, env *Environment) (*engine, error) {
	return loadEngineSharedPagingAt(paging, env, loadAt{})
}

// loadAt adjusts loadEngineSharedPagingAt for a backup's walk (spec/design/page-service.md §9): meta
// names the version to load instead of the one recovery selects, and gist sees every GiST R-tree page
// the load reads. A load at a given meta leaves the engine's free list empty: an older version's free
// list may name pages a newer commit reused, which the pager's current recovery dependencies would
// misreport as corrupt.
type loadAt struct {
	meta *meta
	gist func(page uint32)
}

func loadEngineSharedPagingAt(paging *sharedPaging, env *Environment, at loadAt) (*engine, error) {
	pgr := paging.pgr
	pageSize := int(pgr.pageSize)
	if !pageSizeValid(pageSize) {
		return nil, newError(DataCorrupted, "invalid page size")
	}

	var mt meta
	if at.meta != nil {
		mt = *at.meta
	} else {
		selected, err := pgr.selectValidatedMeta()
		if err != nil {
			return nil, err
		}
		mt = selected
		// Deferral (remap.go): the selected meta's remap list redirects child pointers as the
		// skeleton is read.
		paging.remap = mt.remap
		if mt.remap.len() > 0 {
			remapStat('o')
		} else {
			remapStat('n')
		}
	}
	remap := mt.remap

	pcap := paging.cap()
	snap := newSnapshot(env)
	snap.txid = mt.txid
	// Bound before any store is registered, so every store takes this file's capacities.
	snap.storePaging = paging
	statisticsExpected := make(map[statisticsGroupKey][3]int)
	var loadedViews []*viewDef
	// v25: the free-list is read from the persisted chain (below), not reconstructed by a reachability
	// walk — so the catalog + skeleton load no longer tracks a reached set. The live count is the meta's
	// (v34). Catalog GiST roots are enough to open and probe the indexes.
	live := liveCount{live: mt.livePages}
	catPage := pageRef{page: mt.rootPage, tag: mt.rootTag}
	// typesChecked records that every composite type registered so far has passed
	// validateCompositeTypes. A table resolves its column types as it is registered, so the types it
	// reaches must be known-present and acyclic first (composite.md §3).
	typesChecked := true
	// pendingDomains are the domain entries (v58) read so far, erased together before the first entry
	// after them.
	var pendingDomains []*domainType
	// Index stores are keyed by index name alone, so a name repeated across tables would make two
	// tables share one index tree.
	indexNames := map[string]bool{}
	// The catalog tree is read whole and handed to the entry loop below as one run of entries, each
	// body given back the fields its key carries (loadCatalogTree); a table's roots and row count
	// come from its state entry.
	treeCat, err := loadCatalogTree(paging, catPage, remap)
	if err != nil {
		return nil, err
	}
	payload := treeCat.payload
	// The type directory (group 10) is resolved against the registry first: it sorts last, but every
	// table definition, composite type and domain references it (format.md *Load*). Those entries are
	// decoded before any is built, so the availability their references decide (a typmod, a class
	// rule's class) is final when the first table takes its column types.
	dirLoad, err := loadTypeDirectory(treeCat.directory, env.hosts)
	if err != nil {
		return nil, err
	}
	predecoded := make([]any, treeCat.items)
	for i, start := uint32(0), 0; i < treeCat.items; i++ {
		p := start
		start = treeCat.ends[i]
		var obj any
		var err error
		switch payload[p] {
		case 0:
			p++
			obj, err = decodeTableEntry(payload, &p, pcap, dirLoad)
		case 1:
			p++
			obj, err = decodeCompositeTypeEntry(payload, &p, dirLoad)
		case 7:
			p++
			obj, err = decodeDomainEntry(payload, &p, dirLoad)
		default:
			continue
		}
		if err != nil {
			return nil, err
		}
		if p != start {
			return nil, newError(DataCorrupted, "a catalog entry's body is not the length its fields give")
		}
		predecoded[i] = obj
	}
	if err := dirLoad.finish(); err != nil {
		return nil, err
	}
	pos := 0
	for i := uint32(0); i < treeCat.items; i++ {
		if i > 0 && pos != treeCat.ends[i-1] {
			// Each body is consumed whole by its entry's decoder (format.md *Catalog*).
			return nil, newError(DataCorrupted, "a catalog entry's body is not the length its fields give")
		}
		// Each catalog entry is kind-tagged (v9): 1 = a composite-type entry (registered now;
		// its nested refs are validated after the full walk), 0 = a table entry.
		kind, err := readU8(payload, &pos)
		if err != nil {
			return nil, err
		}
		if kind == 7 {
			// A domain entry (v58): collected, then erased together once every domain is read (they
			// lead the stream after the enums, before any type or table names one).
			d := predecoded[i].(*domainType)
			pos = treeCat.ends[i]
			env.hosts.bindDataType(d.Type)
			pendingDomains = append(pendingDomains, d)
			continue
		}
		if kind != 6 && len(pendingDomains) > 0 {
			if err := resolveLoadedDomains(snap, pendingDomains); err != nil {
				return nil, err
			}
			pendingDomains = nil
		}
		if kind == 6 {
			// An enum-type entry (v57): self-contained; loaded before every other entry, so each
			// table and composite field that names one resolves it.
			et, err := decodeEnumTypeEntry(payload, &pos)
			if err != nil {
				return nil, err
			}
			snap.putEnum(et)
			continue
		}
		if kind == 1 {
			ct := predecoded[i].(*compositeType)
			pos = treeCat.ends[i]
			for _, f := range ct.Fields {
				env.hosts.bindDataType(f.Type)
			}
			if snap.domains[ct.Name] != nil {
				return nil, newError(DataCorrupted, "type "+ct.Name+" is both a composite and a domain")
			}
			if err := eraseLoadedFields(snap, ct); err != nil {
				return nil, err
			}
			if snap.enums[ct.Name] != nil {
				return nil, newError(DataCorrupted, "type "+ct.Name+" is both a composite and an enum type")
			}
			snap.putType(ct)
			typesChecked = false
			continue
		}
		if kind == 2 {
			// A sequence entry (v12): self-contained, registered directly (no two-pass).
			sq, err := decodeSequenceEntry(payload, &pos)
			if err != nil {
				return nil, err
			}
			snap.putSequence(sq)
			continue
		}
		if kind == 3 {
			// A collation snapshot (v17): the baked .coll artifact + an is_default flag
			// (spec/design/collation.md §5). The default restores the per-database default.
			coll, isDefault, err := decodeCollationEntry(payload, &pos, env)
			if err != nil {
				return nil, err
			}
			if isDefault {
				snap.defaultCollation = coll.Name
			}
			snap.collations[coll.Name] = coll
			continue
		}
		if kind == 4 {
			if err := decodeStatisticsEntry(payload, &pos, snap, statisticsExpected); err != nil {
				return nil, err
			}
			continue
		}
		if kind == 5 {
			// A view entry (v38): parsed now, validated once every table and view is registered
			// (its dependencies may name later entries).
			v, err := decodeViewEntry(payload, &pos)
			if err != nil {
				return nil, err
			}
			loadedViews = append(loadedViews, v)
			continue
		}
		if kind != 0 {
			return nil, newError(DataCorrupted, "unknown catalog entry kind")
		}
		table := predecoded[i].(*catTable)
		pos = treeCat.ends[i]
		for i := range table.Columns {
			c := &table.Columns[i]
			env.hosts.bindDataType(c.Type)
			if c.Type.hostPath() && c.Default != nil {
				d := bindHostDefault(c.Type.Host.entry, *c.Default)
				c.Default = &d
			}
		}
		if err := eraseLoadedColumns(snap, table); err != nil {
			return nil, err
		}
		// The table's roots and row count are its state entry's (format.md *Table state entry*).
		st, ok := treeCat.state[string(catKey(catGroupState, table.Name))]
		if !ok || len(st.indexRoots) != len(table.Indexes) {
			return nil, newError(DataCorrupted, "table "+table.Name+" has no matching state entry")
		}
		tableRoot, indexRoots, rowCount := st.root, st.indexRoots, st.rowCount
		// Every record stores at least one byte in some leaf — a key-directory entry, or a
		// nonempty stored key in a fixed-key tree (format.md "Leaf node") — so no table holds
		// more rows than the file has room for. Checking keeps a corrupt count from sizing
		// allocations later.
		if uint64(rowCount) > uint64(mt.pageCount)*uint64(pcap.c) {
			return nil, newError(DataCorrupted, "table row count exceeds the file")
		}
		if !typesChecked {
			if err := snap.validateCompositeTypes(); err != nil {
				return nil, err
			}
			typesChecked = true
		}
		for _, c := range table.Columns {
			if r := c.Type.CompositeRefOf(); r != nil && snap.compositeType(r.Name) == nil {
				return nil, newError(DataCorrupted, "table "+table.Name+" references unknown type "+r.Name)
			}
			if r := c.Type.EnumRefOf(); r != nil && snap.enums[r.Name] == nil {
				return nil, newError(DataCorrupted, "table "+table.Name+" references unknown enum type "+r.Name)
			}
		}
		if _, dup := snap.tables[table.Name]; dup {
			return nil, newError(DataCorrupted, "duplicate table name "+table.Name)
		}
		for i := range table.Indexes {
			idx := &table.Indexes[i]
			if idx.Kind == indexGist {
				if err := idx.restoreGistClasses(table.Columns); err != nil {
					return nil, err
				}
			}
			if indexNames[idx.Name] {
				return nil, newError(DataCorrupted, "duplicate index name "+idx.Name)
			}
			indexNames[idx.Name] = true
		}
		name := table.Name
		hasPK := len(table.PKIndices()) > 0
		snap.putTable(table, uint32(pageSize))
		store := snap.stores[name]
		store.attachPaging(paging)
		if table.symChain.first.page != 0 {
			// PROTOTYPE (leaf_sym.go): the per-column symbol tables, from their chain.
			if table.symChain.first.page < pcap.firstBody() || table.symChain.first.page >= mt.pageCount {
				return nil, newError(DataCorrupted, "symbol-table chain is outside the file")
			}
			if err := store.loadSymChain(table.symChain, paging.readBody, pcap); err != nil {
				return nil, err
			}
			table.symChain = symChainRef{}
		}
		// The store resolved each column's ColType from the (types-first) catalog at putTable
		// (spec/design/composite.md §3).
		colTypes := store.colTypes
		if tableRoot.page != 0 {
			// Reads only the interior spine — leaves stay OnDisk; the exact row count was restored
			// from the v28 catalog entry (spec/design/storage.md §6).
			root, err := readSkeleton(paging, tableRoot, colTypes, remap)
			if err != nil {
				return nil, err
			}
			store.setSkeleton(root, rowCount, true)
			if !hasPK {
				// Rowids increase in key order. A delete can leave gaps, so
				// read the last key instead of deriving it from rowCount.
				leaf := root
				for !leaf.isLeaf() {
					leaf, err = resolveChild(leaf.children[len(leaf.children)-1], store.leafSrc())
					if err != nil {
						return nil, err
					}
				}
				if leaf.keyLen() == 0 {
					return nil, newError(DataCorrupted, "non-empty table tree holds no rows")
				}
				last := leaf.keyAt(leaf.keyLen() - 1)
				if len(last) != 8 || decodeInt(scalarInt64, last) == math.MaxInt64 {
					return nil, newError(DataCorrupted, "table rowid key out of range")
				}
				store.BumpRowidTo(decodeInt(scalarInt64, last) + 1)
			}
		}
		// The table's index trees (v5): zero-column demand-paged stores of entry keys
		// (spec/design/indexes.md §3); no spillable columns, so no overflow collection
		// is ever needed.
		for k, idx := range table.Indexes {
			istore := newIndexStore(pcap, idx.Kind)
			if indexRoots[k].page != 0 && idx.Kind == indexGist {
				ops := idx.gistOps(table.Columns)
				tree := newDiskGistTree(paging, ops, indexRoots[k], mt.pageCount)
				istore.gist = tree
				// Backup and storage simulation explicitly enumerate physical pages.
				// Opening an ordinary query handle only retains its authenticated root.
				if at.gist != nil {
					if err := tree.root.walk(map[uint32]bool{}, nil, func(ref pageRef, _ *gistNode) error { at.gist(ref.page); return nil }, nil); err != nil {
						return nil, err
					}
				}
			} else {
				istore.attachPaging(paging)
				if indexRoots[k].page != 0 {
					root, err := readSkeleton(paging, indexRoots[k], nil, remap)
					if err != nil {
						return nil, err
					}
					istore.setSkeleton(root, 0, false)
				}
			}
			snap.putIndexStore(idx.Name, istore)
		}
	}
	if pos != len(payload) {
		return nil, newError(DataCorrupted, "trailing bytes in the catalog tree's entries")
	}
	if len(treeCat.state) != len(snap.tables) {
		return nil, newError(DataCorrupted, "a table state entry names no table")
	}
	for groupKey, counts := range statisticsExpected {
		statistics := snap.columnStatistics(groupKey.table, groupKey.column)
		termCount := 0
		if statistics != nil && statistics.Terms != nil {
			termCount = len(statistics.Terms.Entries)
		}
		if statistics == nil || len(statistics.MCV) != counts[0] || len(statistics.Histogram) != counts[1] || termCount != counts[2] {
			return nil, newError(DataCorrupted, "incomplete statistics entry group")
		}
	}

	if len(pendingDomains) > 0 {
		if err := resolveLoadedDomains(snap, pendingDomains); err != nil {
			return nil, err
		}
		pendingDomains = nil
	}
	// Two-pass: validate the composite-type catalog (existence + acyclicity) — XX001 on a bad
	// reference (spec/design/composite.md §3).
	if err := snap.validateCompositeTypes(); err != nil {
		return nil, err
	}
	// Every domain's erased base names an existing composite / enum (domain.md §7).
	for _, d := range snap.domainsSorted() {
		if r := d.Type.CompositeRefOf(); r != nil && snap.compositeType(r.Name) == nil {
			return nil, newError(DataCorrupted, "domain "+d.Name+" names unknown type "+r.Name)
		}
		if r := d.Type.EnumRefOf(); r != nil && snap.enums[r.Name] == nil {
			return nil, newError(DataCorrupted, "domain "+d.Name+" names unknown enum "+r.Name)
		}
	}
	// Function definitions (v76), once every type a signature may name is in place and before any
	// stored expression that may call one is resolved.
	if err := installLoadedFunctions(snap, treeCat.functions); err != nil {
		return nil, err
	}
	// Operator, aggregate and cast definitions (v77), after the functions they name.
	if err := installLoadedDefinitions(snap, treeCat.definitions); err != nil {
		return nil, err
	}
	if err := validateLoadedReferences(snap); err != nil {
		return nil, err
	}
	// Views (v38): structural checks only — the bodies are parsed, never planned (views.md §3).
	if err := installViews(snap, loadedViews); err != nil {
		return nil, err
	}
	// Publish the restored GiST roots without walking their pages (gist.md §4.1).
	if err := snap.refreshGistTrees(); err != nil {
		return nil, err
	}
	snap.adoptCatalogTree(treeCat)
	db := newEngineIn(env)
	db.pageSize = uint32(pageSize)
	db.pageCount = mt.pageCount
	// v25: load the free-list directly from the persisted chain (meta offset 28) — no reachability
	// walk (spec/fileformat/format.md *Reclamation*).
	if at.meta == nil {
		free, fc, err := readFreeList(paging, pageRef{page: mt.freeListHead, tag: mt.freeListTag}, mt.pageCount)
		if err != nil {
			return nil, err
		}
		db.freePages, db.freeChain = free, fc
	}
	// Every persisted free page is dead at the committed version (the free-list is "as of" mt.txid), so
	// its reuse generation is mt.txid: at open oldest_live == committed and any later reader pins ≥ the
	// committed version, so reuse is safe (transactions.md §8, the free-list generation gate).
	db.freeGenTxid = mt.txid
	// Seed the within-session compaction trigger with the live estimate (page_count minus the
	// free-list), so the first commit after open does not compact spuriously (planFreeList).
	if live := int(mt.pageCount) - len(db.freePages); live > 0 {
		db.liveAtCompaction = uint32(live)
	}
	db.live = live
	if incrOn() && at.meta == nil {
		// The next commit retires this manifest in full.
		in := &incrState{known: true, manifestCount: mt.manifestPages}
		id := mt.manifestHead
		for i := uint32(0); i < mt.manifestPages; i++ {
			block, err := pgr.readBlock(id)
			if err != nil {
				return nil, err
			}
			in.manifest = append(in.manifest, id)
			id = binary.BigEndian.Uint32(block[8:12])
		}
		chain := 0
		if db.freeChain != nil {
			chain = len(db.freeChain.refs)
		}
		// Deferral (remap.go): the loaded list's keys are dead pages held off the free list, not leaks.
		in.tolerated = max(0, int(mt.pageCount)-int(pcap.firstBody())-len(db.freePages)-int(mt.livePages)-chain-int(mt.manifestPages))
		db.incr = in
	}
	db.committed = snap
	db.paging = paging
	// Stores created in a LATER session bind this same pager at creation (snapshot.storePaging), so
	// they join the post-commit residency flip like the loaded stores attached above.
	snap.storePaging = paging
	return db, nil
}

// anySpillableMasked is anySpillable restricted to the columns a query's touched set selects —
// the gate for the masked scan-units walk (cost.md §3 "The touched set"): if no TOUCHED column
// can spill, the whole walk yields zero and is skipped.
func anySpillableMasked(colTypes []colType, mask []bool) bool {
	for i, ty := range colTypes {
		if mask[i] && isSpillable(ty) {
			return true
		}
	}
	return false
}

// anySpillable reports whether any column type can spill out-of-line (large-values.md §12).
func anySpillable(colTypes []colType) bool {
	for _, ty := range colTypes {
		if isSpillable(ty) {
			return true
		}
	}
	return false
}

// collectLeafOverflow walks a table's on-disk B+tree, reading each leaf and adding the overflow chain
// pages its records reference to reached (large-values.md §12). Only leaves own chains in v24 (an
// interior node is record-free) — an interior page contributes just its child pointers to the walk.
// Used only for tables with spillable columns during the paged-open free-list reconstruction; it
// decodes each non-null variable-width span lazily and follows its chains by HEADERS only
// (chainPages — large-values.md §14), so opening a file never materializes or decompresses a large
// value.
func collectLeafOverflow(paging *sharedPaging, pageIdx pageRef, colTypes []colType, reached, seen map[uint32]bool, depth int) error {
	return collectLeafOverflowWith(paging.readBodyUnlocked, paging.cap(), pageIdx, colTypes, reached, seen, depth, paging.remap)
}

// collectLeafOverflowWith is collectLeafOverflow over a page reader: the commit path's reads go
// straight to the pager it already holds, a backup's take the pager lock per page.
func collectLeafOverflowWith(read func(pageRef) ([]byte, error), pcap pageCap, pageIdx pageRef, colTypes []colType, reached, seen map[uint32]bool, depth int, remap *remapState) error {
	if depth > maxTreeDepth {
		return newError(DataCorrupted, "B-tree deeper than any valid tree")
	}
	if seen[pageIdx.page] {
		return newError(DataCorrupted, "B-tree page reached twice")
	}
	seen[pageIdx.page] = true
	block, err := read(pageIdx)
	if err != nil {
		return err
	}
	pg, err := parsePage(block)
	if err != nil {
		return err
	}
	switch pg.pageType {
	case pageLeaf:
		fetch := read
		n := int(pg.itemCount)
		leaf, err := parsePaxLeaf(pg.payload, n, colTypes)
		if err != nil {
			return err
		}
		// Only variable-width (spillable) columns can own a chain; fixed-width regions are
		// skipped entirely, and a NULL (zero-length span) has no bytes to decode.
		for c, ty := range colTypes {
			if _, fixed := fixedValueWidth(ty); fixed {
				continue
			}
			for i := 0; i < n; i++ {
				vb, skip, err := leaf.chainSpan(c, i)
				if skip {
					continue
				}
				if err != nil {
					return err
				}
				p := 0
				// The value is discarded right after markChains (only its chain pages matter), so
				// the paging resolution handle is deliberately dead (nil).
				v, err := readValueLazy(colTypes, c, vb, &p, pcap, nil)
				if err != nil {
					return err
				}
				if err := markChains(storedRow{v}, fetch, pcap, reached); err != nil {
					return err
				}
			}
		}
		return nil
	case pageInterior:
		n := int(pg.itemCount)
		if (pcap.ptr()+4)*n+pcap.ptr() > len(pg.payload) {
			return newError(DataCorrupted, "B-tree interior item count overruns page")
		}
		pos := 0
		cps := make([]pageRef, 0, n+1)
		for i := 0; i < n+1; i++ {
			cp, err := readPageRef(pg.payload, &pos, pcap)
			if err != nil {
				return err
			}
			cps = append(cps, cp)
		}
		if err := remap.resolve(pageIdx.page, cps); err != nil { // remap.go
			return err
		}
		for _, cp := range cps {
			if err := collectLeafOverflowWith(read, pcap, cp, colTypes, reached, seen, depth+1, remap); err != nil {
				return err
			}
		}
		return nil
	default:
		return newError(DataCorrupted, "expected a B-tree node page")
	}
}

// reachablePages collects the catalog, table, index and overflow pages of
// a snapshot for reclamation and live-count verification. Before publication
// the new GiST roots are still in the commit plan. Afterwards the stores
// carry them directly. Both walks include every retained subtree.
func (s *snapshot) reachablePages(paging *sharedPaging, pending map[string]*gistTree) (map[uint32]bool, error) {
	pcap := paging.cap()
	reached := make(map[uint32]bool)
	// The catalog tree is one of s.stores, so the walk below covers its nodes and its entries'
	// overflow chains.
	// Table data trees + their live overflow chains.
	for _, st := range s.stores {
		root := st.treeRoot()
		collectTreePages(root, reached)
		if root != nil && root.page != 0 && anySpillable(st.colTypes) {
			if err := collectLeafOverflow(paging, root.ref(), st.colTypes, reached, map[uint32]bool{}, 1); err != nil {
				return nil, err
			}
		}
		if err := markSymChain(st, paging.readBodyUnlocked, pcap, reached); err != nil {
			return nil, err
		}
	}
	// Secondary/unique index trees (empty-payload, never spillable).
	for _, ist := range s.indexStores {
		collectTreePages(ist.treeRoot(), reached)
	}
	if err := s.walkDiskGist(pending, nil, func(id uint32) { reached[id] = true }); err != nil {
		return nil, err
	}
	return reached, nil
}

// liveCount is the live-page accounting of one committed file state (spec/design/memory.md §8.7): live
// is the number of pages reachable from the catalog root — every B-tree node (the catalog tree's
// among them) and GiST node, and every live overflow page; never the meta slots, free-list pages, or
// manifest pages. It is persisted at meta offset 56 (v34).
type liveCount struct {
	live uint32
}

// after is the accounting once write replaces prev (the committed snapshot this count describes):
// every written page is reachable from the new root, and orphans are the previous tree nodes outside
// the shared subtrees together with any retired overflow pages. A negative count means XX001.
func (lc liveCount) after(write incrementalWrite, prev *snapshot, paging *sharedPaging) (liveCount, error) {
	orphaned, err := orphanedTreePages(prev, write.kept, write.sharedChains, paging, paging.cap())
	if err != nil {
		return liveCount{}, err
	}
	live := int64(lc.live) + int64(len(write.pages)) + int64(write.retained) - int64(orphaned)
	if live < 0 || live > math.MaxUint32 {
		return liveCount{}, newError(DataCorrupted, "live page count out of range")
	}
	return liveCount{live: uint32(live)}, nil
}

// orphanedTreePages counts the tree pages of prev (table data trees and all index trees) that
// the new snapshot no longer references, plus the overflow pages their leaves own (spec/design/memory.md
// §8.7). A subtree whose root page is in kept is shared and skipped whole: a persisted node is
// immutable, so everything under it is shared too. An orphaned leaf orphans every chain it points at
// except the ones a rewritten record kept (shared, large-values.md §15) — a chain is referenced by
// exactly one record of a snapshot, so a kept chain's only old referrer is in an orphaned leaf — and
// each chain's page count follows from its external pointer's stored length. The walk reads only
// orphaned GiST nodes and orphaned leaves of tables with spillable columns.
func orphanedTreePages(prev *snapshot, kept, shared map[uint32]bool, paging *sharedPaging, capacity pageCap) (uint64, error) {
	var count uint64
	for _, st := range prev.stores {
		var colTypes []colType
		if anySpillable(st.colTypes) {
			colTypes = st.colTypes
		}
		n, err := orphanedNodePages(st.treeRoot(), kept, shared, paging, colTypes, capacity)
		if err != nil {
			return 0, err
		}
		count += n
		// PROTOTYPE (leaf_sym.go): a symbol-table chain the new snapshot does not keep.
		if st.symChain.page != 0 && !kept[st.symChain.page] {
			count += st.symRef().pages(capacity)
		}
	}
	if err := prev.walkDiskGist(nil, kept, func(uint32) { count++ }); err != nil {
		return 0, err
	}
	for _, ist := range prev.indexStores {
		n, err := orphanedNodePages(ist.treeRoot(), kept, shared, paging, nil, capacity)
		if err != nil {
			return 0, err
		}
		count += n
	}
	return count, nil
}

// orphanedNodePages counts one subtree's orphaned pages (orphanedTreePages). colTypes is nil for a tree
// whose leaves own no overflow chains.
func orphanedNodePages(n *pnode, kept, shared map[uint32]bool, paging *sharedPaging, colTypes []colType, capacity pageCap) (uint64, error) {
	if n == nil || n.page == 0 || kept[n.page] {
		return 0, nil
	}
	if len(n.children) == 0 {
		return orphanedLeafPages(n.ref(), shared, paging, colTypes, capacity)
	}
	count := uint64(1)
	for _, c := range n.children {
		var sub uint64
		var err error
		switch {
		case c.node != nil:
			sub, err = orphanedNodePages(c.node, kept, shared, paging, colTypes, capacity)
		case kept[c.page]:
		default:
			sub, err = orphanedLeafPages(c.ref(), shared, paging, colTypes, capacity)
		}
		if err != nil {
			return 0, err
		}
		count += sub
	}
	return count, nil
}

// orphanedLeafPages is one orphaned leaf page plus the overflow pages its external values own.
func orphanedLeafPages(pageIdx pageRef, shared map[uint32]bool, paging *sharedPaging, colTypes []colType, capacity pageCap) (uint64, error) {
	if colTypes == nil {
		return 1, nil
	}
	block, err := paging.readBody(pageIdx)
	if err != nil {
		return 0, err
	}
	pg, err := parsePage(block)
	if err != nil {
		return 0, err
	}
	if pg.pageType != pageLeaf {
		return 0, newError(DataCorrupted, "expected a B-tree leaf page")
	}
	n := int(pg.itemCount)
	leaf, err := parsePaxLeaf(pg.payload, n, colTypes)
	if err != nil {
		return 0, err
	}
	count := uint64(1)
	for c, ty := range colTypes {
		if _, fixed := fixedValueWidth(ty); fixed {
			continue
		}
		for i := 0; i < n; i++ {
			vb, skip, err := leaf.chainSpan(c, i)
			if skip {
				continue
			}
			if err != nil {
				return 0, err
			}
			p := 0
			// Only the pointer's stored length matters; the resolution handle is deliberately dead (nil).
			v, err := readValueLazy(colTypes, c, vb, &p, capacity, nil)
			if err != nil {
				return 0, err
			}
			if v.kind != valUnfetched {
				continue
			}
			switch u := v.unfetched(); u.Form {
			case tagExternal, tagExternalComp:
				if shared[u.FirstPage] {
					continue // kept by a rewritten record (large-values.md §15)
				}
				slab := uint64(capacity.chain())
				count += (uint64(u.StoredLen) + slab - 1) / slab
			}
		}
	}
	return count, nil
}

// verifyLivePages, when set, makes every file commit recount its live pages by a reachability walk and
// panic if the incremental count differs (test tooling: the conformance harness's disk pass and the
// storage-limit tests). setVerifyLivePages sets it.
var verifyLivePages atomic.Bool

// setVerifyLivePages turns the live-page self-check of every file commit on or off (spec/design/memory.md
// §8.7) — conformance and test tooling, never a production setting.
func setVerifyLivePages(on bool) { verifyLivePages.Store(on) }

// verifyLiveCount recounts live by reachability and compares it with the incremental count
// (verifyLivePages). Runs after the commit's body pages are written, before publication.
func verifyLiveCount(snap *snapshot, paging *sharedPaging, write incrementalWrite, live liveCount) error {
	if !verifyLivePages.Load() {
		return nil
	}
	reached, err := snap.reachablePages(paging, write.gistRoots)
	if err != nil {
		return err
	}
	if walked := uint64(len(reached)); walked != uint64(live.live) {
		panic(fmt.Sprintf("incremental live page count %d diverged from the reachability walk %d", live.live, walked))
	}
	return nil
}

// unassignPages undoes incrementalImage's page assignment for a plan that will not be written, so the
// snapshot can be planned again (memory.md §8.3). pages is the discarded plan's writes.
func (s *snapshot) unassignPages(pages []dirtyPage) {
	assigned := make(map[uint32]bool, len(pages))
	for _, pg := range pages {
		assigned[pg.index] = true
	}
	for _, st := range s.stores {
		unassignTreePages(st.treeRoot(), assigned)
		if st.symChain.page != 0 && assigned[st.symChain.page] {
			st.symChain, st.symChainLen = pageRef{}, 0 // the plan's chain was never written
		}
	}
	for _, ist := range s.indexStores {
		unassignTreePages(ist.treeRoot(), assigned)
	}
}

// unassignTreePages clears the page ids a discarded incremental plan assigned: a node whose id is in
// assigned was dirty before the plan, so it returns to page 0 and its resident children are visited; a
// node with any other id is clean and its subtree untouched.
func unassignTreePages(n *pnode, assigned map[uint32]bool) {
	if n == nil || n.page == 0 || !assigned[n.page] {
		return
	}
	n.setRef(pageRef{})
	for _, c := range n.children {
		if c.node != nil {
			unassignTreePages(c.node, assigned)
		}
	}
}

// collectTreePages adds every node page of a resident B+tree to reached: an interior/leaf node's own
// set-once page, and each OnDisk child leaf's page (walked without faulting it — the page id is on the
// childRef). A page-0 node is a dirty node not yet persisted (never on a committed tree at compaction
// time); it is skipped so page 0 (a meta slot) is never marked.
func collectTreePages(n *pnode, reached map[uint32]bool) {
	if n == nil {
		return
	}
	if n.page != 0 {
		reached[n.page] = true
	}
	for _, c := range n.children {
		if c.node == nil {
			reached[c.page] = true // an OnDisk leaf: page id known without a fault
		} else {
			collectTreePages(c.node, reached)
		}
	}
}

// readFreeList reads a persisted free-list (v25) by following the page_type 7 chain from head (meta
// offset 28) through the pager, collecting every free page index. head == 0 is an empty free-list.
// The inverse of the serialization in serializeFreeList; replaces the v24 reconstruct-on-open
// reachability walk (spec/fileformat/format.md *Reclamation*).
func readFreeList(paging *sharedPaging, head pageRef, pageCount uint32) ([]uint32, *freeChain, error) {
	free, fc, err := readFreeListWindow(paging, head, pageCount)
	if err != nil {
		return nil, nil, err
	}
	return free, fc, nil
}

// freeChain is the pages the persisted free-list chain occupies, from the head on. They are neither
// live nor free, so the reclamation leak measure subtracts them (format.md *Reclamation*,
// incremental-reclaim.md §3.5).
type freeChain struct {
	refs []pageRef
}

func readFreeListWindow(paging *sharedPaging, head pageRef, pageCount uint32) ([]uint32, *freeChain, error) {
	pcap := paging.cap()
	first := pcap.firstBody()
	var free []uint32
	chain := make(map[uint32]bool)
	last := first - 1
	fc := &freeChain{}
	for p := head; p.page != 0; {
		if p.page < first || p.page >= pageCount || chain[p.page] {
			return nil, nil, newError(DataCorrupted, "invalid free-list chain")
		}
		chain[p.page] = true
		block, err := paging.readBodyUnlocked(p)
		if err != nil {
			return nil, nil, err
		}
		pg, err := parsePage(block)
		if err != nil {
			return nil, nil, err
		}
		if pg.pageType != pageFreelist {
			return nil, nil, newError(DataCorrupted, "invalid free-list page")
		}
		next, content, err := chainContent(pg, pcap)
		if err != nil {
			return nil, nil, err
		}
		if uint64(pg.itemCount)*4 > uint64(len(content)) {
			return nil, nil, newError(DataCorrupted, "invalid free-list page")
		}
		pos := 0
		for i := uint32(0); i < pg.itemCount; i++ {
			e, err := readU32(content, &pos)
			if err != nil {
				return nil, nil, err
			}
			if e <= last {
				return nil, nil, newError(DataCorrupted, "invalid free-list entry")
			}
			last = e
			if e >= pageCount || paging.pgr.manifestProtected[e] {
				return nil, nil, newError(DataCorrupted, "invalid or protected free-list entry")
			}
			free = append(free, e)
		}
		fc.refs = append(fc.refs, p)
		p = next
	}
	if len(fc.refs) == 0 {
		fc = nil
	}
	for _, id := range free {
		if chain[id] {
			return nil, nil, newError(DataCorrupted, "free-list includes its own chain")
		}
	}
	return free, fc, nil
}

// serializeFreeList serializes the full free-list persist (ascending — the pages dead at the new
// committed snapshot, including this commit's fresh orphans) into a page_type 7 chain (v25 —
// spec/fileformat/format.md *Free-list page*), and returns the chain pages, its head (0 when empty),
// the list actually persisted (persist minus the pages the chain occupies), and the new high-water.
//
// The chain's own pages are drawn from safe — the subset of the free-list that is dead at the FALLBACK
// (prior) snapshot too (freeRemaining), so overwriting them this commit is torn-write-safe — NOT from
// the high-water, so persisting the free-list does not grow the file. The high-water is extended only
// if safe is exhausted (rare: a large delete on an otherwise-tight file). A free-list page is consumed
// here, so it never appears in the list it carries; this commit's fresh orphans (in persist, not in
// safe) are persisted but not reused until the next commit (the watermark — still reachable from the
// fallback).
func serializeFreeList(persist, safe []uint32, seal sealer, next uint32) ([]dirtyPage, *freeChain, []uint32, uint32, error) {
	// Nothing worth persisting when it would take the whole list to hold itself (empty, or a lone
	// page): leave the residue in RAM, reclaimed at the next compaction (a bounded transient leak).
	if len(persist) < 2 {
		return nil, nil, append([]uint32(nil), persist...), next, nil
	}
	per := seal.cap.chain() / 4
	if per < 1 {
		per = 1
	}
	// Draw free-list pages (from safe, then the high-water) until they hold every entry that then
	// remains. Each page drawn from safe also removes itself from what must be held (it is in persist),
	// so the loop converges; a high-water page adds a slot without shrinking the content.
	var flIDs []uint32
	si := 0
	hw := next
	safeDrawn := 0
	for {
		content := len(persist) - safeDrawn
		if (content+per-1)/per <= len(flIDs) {
			break
		}
		if si < len(safe) {
			flIDs = append(flIDs, safe[si])
			si++
			safeDrawn++
		} else {
			if hw == ^uint32(0) {
				return nil, nil, nil, 0, newError(ProgramLimitExceeded, "database page limit exceeded")
			}
			flIDs = append(flIDs, hw)
			hw++
		}
	}
	// The persisted list is persist minus the pages drawn from it (the first safeDrawn flIDs).
	drawn := make(map[uint32]bool, safeDrawn)
	for _, id := range flIDs[:safeDrawn] {
		drawn[id] = true
	}
	var persisted []uint32
	for _, p := range persist {
		if !drawn[p] {
			persisted = append(persisted, p)
		}
	}
	// Sealed last page first, so each binds its successor (encrypted.md §7); returned in chain order.
	pages := make([]dirtyPage, len(flIDs))
	fc := &freeChain{refs: make([]pageRef, len(flIDs))}
	var nextRef pageRef
	for ci := len(flIDs) - 1; ci >= 0; ci-- {
		pageNo := flIDs[ci]
		lo := ci * per
		if lo > len(persisted) {
			lo = len(persisted)
		}
		hi := (ci + 1) * per
		if hi > len(persisted) {
			hi = len(persisted)
		}
		chunk := persisted[lo:hi]
		payload := make([]byte, 0, len(chunk)*4)
		for _, e := range chunk {
			var b [4]byte
			binary.BigEndian.PutUint32(b[:], e)
			payload = append(payload, b[:]...)
		}
		bytes, tag, err := seal.page(pageNo, pageFreelist, 0, uint32(len(chunk)), nextRef, payload)
		if err != nil {
			return nil, nil, nil, 0, err
		}
		pages[ci] = dirtyPage{index: pageNo, bytes: bytes}
		nextRef = pageRef{page: pageNo, tag: tag}
		fc.refs[ci] = nextRef
	}
	return pages, fc, persisted, hw, nil
}

// reclaimDue is the periodic reclamation trigger (format.md *Reclamation*; the constants are shared
// data, memory.md §8.4): the pages below the high-water that are not on the free list — live pages
// plus dead ones no list holds yet — exceed compact_min_pages and compact_growth × the live count at
// the last reclamation. The high-water alone never shrinks, so it cannot be the measure: once a file
// crossed 2× live it would stay there and every later commit would walk.
func reclaimDue(pageCount uint32, free int, liveAtCompaction uint32) bool {
	unlisted := uint64(pageCount) - uint64(free)
	return unlisted > uint64(compactMinPages) && unlisted > compactGrowth*uint64(liveAtCompaction)
}

// freeListCandidates computes reclamation once, before the joint free-list and
// manifest allocator reserves any pages. Current body writes include transaction
// orphans and remain protected even when they are unreachable from the new root.
// pending is a relaxed batch's pending set (validated-cow.md §4): manifest dependencies the rebuilt
// list must exclude, though they are not live.
func freeListCandidates(snap *snapshot, paging *sharedPaging, write incrementalWrite, liveAtCompaction uint32, genTxid uint64, canReclaim bool, pending []manifestEntry, incr *incrPlan) ([]uint32, uint32, uint64, bool, error) {
	pageCount, freeRemaining, remap := write.pageCount, write.freeRemaining, write.remap
	// liveAtCompaction==0 is the shared-file handoff sentinel: reconstruct on the first proven-alone
	// commit even when the file is still below the ordinary amortization threshold.
	due := reclaimDue(pageCount, len(freeRemaining), liveAtCompaction)
	if incr != nil { // the leak trigger replaces the 2× rule
		due = incr.due
	}
	compact := canReclaim && (liveAtCompaction == 0 || due)
	persistList := freeRemaining
	if incr != nil && !compact {
		persistList = mergeSortedU32(append([]uint32(nil), freeRemaining...), incr.listed)
	}
	newLive := liveAtCompaction
	newGen := genTxid
	if compact {
		reclaimWalks.Add(1)
		reached, err := snap.reachablePages(paging, write.gistRoots)
		if err != nil {
			return nil, 0, 0, false, err
		}
		for _, w := range write.pages {
			reached[w.index] = true
		}
		newLive = uint32(len(reached))
		for _, e := range pending {
			reached[e.index] = true
		}
		// Deferral (remap.go): an entry dies in the commit that retires its parent (deferred-interior.md
		// §9.5), so every surviving entry's parent and target are live and nothing is held off this list.
		// A rebuild is the place to check it: an entry on a dead parent would be applied to whatever
		// interior is later written at that page.
		for _, k := range remap.sorted() {
			if to := remap.entries[k]; !reached[k.parent] || !reached[to.page] {
				return nil, 0, 0, false, newError(DataCorrupted, "remap entry outlives its parent or target page")
			}
		}
		var free []uint32
		for p := paging.cap().firstBody(); p < pageCount; p++ {
			if !reached[p] {
				free = append(free, p)
			}
		}
		persistList = free
		newGen = snap.txid // the recomputed list is proven dead at snap.txid (the generation gate)
	}
	return persistList, newLive, newGen, compact, nil
}

// readSkeleton reads a table's on-disk B+tree (rooted at rootPage) into a demand-paged skeleton:
// interior nodes resident, every leaf left OnDisk (faulted on first access). Returns the root node
// only — it does not compute a row count because the caller installs the exact v28 catalog count
// alongside the skeleton (spec/design/storage.md §6). A table whose root is itself a single leaf
// has no interior parent to hold an OnDisk reference, so the root leaf is faulted resident
// (spec/design/pager.md §1/§4).
func readSkeleton(paging *sharedPaging, root pageRef, colTypes []colType, remap *remapState) (*pnode, error) {
	c, _, err := readSkeletonNode(paging, root, colTypes, map[uint32]bool{}, 1, remap)
	if err != nil {
		return nil, err
	}
	if c.node != nil {
		return c.node, nil
	}
	return paging.faultLeaf(c.ref(), colTypes)
}

// readSkeletonNode resolves one B+tree node into a childRef WITHOUT reading the leaf level. A leaf
// page yields an OnDisk childRef — its bytes are not read here at all; the parent hands down the page
// id and the leaf faults on first access. An interior page yields a resident childRef — the
// record-free separators + children skeleton (v24) — with its children resolved.
//
// The open-speed trick (spec/design/storage.md §6, v28 catalog count): an interior's children
// are homogeneous — a B+tree keeps every leaf at one depth, so an interior's children are either all
// leaves or all interiors. We resolve only the first child to learn which; if it came back OnDisk (a
// leaf), every sibling is a leaf too and becomes an OnDisk reference WITHOUT a block read. Only
// interior pages are read, so open is O(interior spine) rather than O(leaves) — the second and last
// reason open used to touch every leaf (after v25 dropped the free-list reachability walk) is gone.
// The cost: the first child of each bottom-level interior is still read (to classify the level), i.e.
// ~leaves/fanout leaf reads, negligible beside the former per-leaf walk. A corrupt leaf is now
// surfaced at fault rather than at open (still XX001, never wrong rows — spec/design/storage.md §7);
// the interior spine is still CRC-validated here at open. seen holds the interior pages already
// read: a tree is acyclic and no interior has two parents, so a repeat is a misdirected pointer
// (data_corrupted) rather than a reason to recurse without bound. The returned height (1 for a leaf)
// lets each interior check that its resolved children sit at one depth, the invariant the scan and
// rebalance code relies on.
func readSkeletonNode(paging *sharedPaging, pageIdx pageRef, colTypes []colType, seen map[uint32]bool, depth int, remap *remapState) (childRef, int, error) {
	if depth > maxTreeDepth {
		return childRef{}, 0, newError(DataCorrupted, "B-tree deeper than any valid tree")
	}
	pcap := paging.cap()
	block, err := paging.readBodyUnlocked(pageIdx)
	if err != nil {
		return childRef{}, 0, err
	}
	pg, err := parsePage(block)
	if err != nil {
		return childRef{}, 0, err
	}
	switch pg.pageType {
	case pageLeaf:
		return onDiskRef(pageIdx), 1, nil
	case pageInterior:
		if seen[pageIdx.page] {
			return childRef{}, 0, newError(DataCorrupted, "B-tree interior page reached twice")
		}
		seen[pageIdx.page] = true
		n := int(pg.itemCount)
		// n+1 child pointers plus an n-entry separator directory must fit the payload; checking
		// first keeps a corrupt count from sizing the allocations below.
		if (pcap.ptr()+4)*n+pcap.ptr() > len(pg.payload) {
			return childRef{}, 0, newError(DataCorrupted, "B-tree interior item count overruns page")
		}
		pos := 0
		stale := false
		// Child pointers precede the separator directory (format.md "Interior node").
		childPtrs := make([]pageRef, 0, n+1)
		for i := 0; i < n+1; i++ {
			cp, err := readPageRef(pg.payload, &pos, pcap)
			if err != nil {
				return childRef{}, 0, err
			}
			childPtrs = append(childPtrs, cp)
		}
		// Deferral (remap.go): this page's entries redirect its slots; it is stale if it keys any.
		if err := remap.resolve(pageIdx.page, childPtrs); err != nil {
			return childRef{}, 0, err
		}
		stale = remap.keys(pageIdx.page)
		// v24: the record-free routing skeleton — an end-offset separator directory + key blob.
		// Separators carry no values, so no lazy decode and no chains to mark.
		keys, err := readSeparators(pg.payload, &pos, n)
		if err != nil {
			return childRef{}, 0, err
		}
		// Resolve the first child to classify the level, then avoid reading leaf siblings. A leaf
		// sibling that is not a leaf is caught when it faults (decodeLeafNode).
		children := make([]childRef, 0, n+1)
		first, height, err := readSkeletonNode(paging, childPtrs[0], colTypes, seen, depth+1, remap)
		if err != nil {
			return childRef{}, 0, err
		}
		childrenAreLeaves := first.node == nil
		children = append(children, first)
		for _, cp := range childPtrs[1:] {
			if childrenAreLeaves {
				children = append(children, onDiskRef(cp)) // a leaf sibling — not read at open
				continue
			}
			child, h, err := readSkeletonNode(paging, cp, colTypes, seen, depth+1, remap)
			if err != nil {
				return childRef{}, 0, err
			}
			if h != height {
				return childRef{}, 0, newError(DataCorrupted, "B-tree leaves at unequal depths")
			}
			children = append(children, child)
		}
		return residentRef(&pnode{keys: keys, children: children, page: pageIdx.page, tag: pageIdx.tag, stale: stale}), height + 1, nil
	default:
		return childRef{}, 0, newError(DataCorrupted, "expected a B-tree node page")
	}
}

// readSeparators reads a v24 interior node's separator keys: the N-entry end-offset directory then
// the key blob, pos at the directory's first byte (spec/fileformat/format.md "Interior node").
func readSeparators(payload []byte, pos *int, n int) ([][]byte, error) {
	ends := make([]uint32, n)
	for i := range ends {
		e, err := readU32(payload, pos)
		if err != nil {
			return nil, err
		}
		ends[i] = e
	}
	blob := *pos
	keys := make([][]byte, 0, n)
	prev := uint32(0)
	for _, e := range ends {
		if e < prev || blob+int(e) > len(payload) {
			return nil, newError(DataCorrupted, "interior separator directory out of range")
		}
		key := make([]byte, e-prev)
		copy(key, payload[blob+int(prev):blob+int(e)])
		keys = append(keys, key)
		prev = e
	}
	*pos = blob + int(prev)
	return keys, nil
}

// isSpillable reports whether a value of this type can be stored out-of-line (a variable-length
// type). Fixed-width scalars (int*/boolean/uuid/timestamp*) are tiny and always stay inline
// (spec/design/large-values.md §12). A COMPOSITE is treated as spillable — its opaque inline body
// spills via the same overflow + LZ4 path when a record exceeds RECORD_MAX (spec/design/composite.md
// §4); a small composite is never actually chosen by the plan.
func isSpillable(ty colType) bool {
	if ty.Composite || ty.Elem != nil || ty.RangeElem != nil {
		// An array's opaque inline body spills via the same overflow + LZ4 path (array.md §4). A
		// range's body is its flags byte + bound bodies; a numrange over huge decimals could exceed
		// RECORD_MAX, so it rides the same path (a discrete range is tiny — never actually chosen by
		// the plan, spec/design/ranges.md §4).
		return true
	}
	// json/jsonb are variable-length document bodies that ride the same overflow + LZ4 path as
	// text/bytea when a record exceeds RECORD_MAX (spec/design/json.md §2/§4).
	// A fixed-width decimal slot never leaves its leaf (format.md v51).
	// A variable-width layout class (layout-classes.md §3): varbytes, jsonb, and decimal unless the
	// column has a fixed slot.
	return ty.Scalar.classVariable() && ty.DecSlot == 0
}

// pagePayload is the page payload capacity C = pageSize − pageHeader — the bytes a single page has
// for body content (the B-tree split threshold and the overflow-chain slab size). The in-memory
// store, the whole-image serializer, and the cost meter must all use this one value, or the split
// decision diverges from the serialized layout (the `−12` drift that pageHeader's v7 growth to 16
// silently introduced — format.md §7).
func pagePayload(pageSize uint32) int {
	return int(pageSize) - pageHeader
}

// recordMaxFor is the largest a single LEAF record may serialize to and still satisfy the B+tree
// split contract — RECORD_MAX(C,K) = (C − max(12, 12+16·K))/2 where C = capacity is the page
// payload and K the value-column count (format.md "Why the record cap"). The value is deliberately
// KEPT from v23 (bplus-reshape.md §4.2), re-derived leaf-only: the worst-case (all-variable)
// two-record leaf overhead is 12 + 13·K ≤ 12 + 16·K, so a two-record leaf never overflows. The
// spill planner reduces a record to ≤ this by externalizing values.
func recordMaxFor(capacity, k int) int {
	reserve := recordMaxReserve + 16*k // = max(12, 12+16K) since k ≥ 0
	m := (capacity - reserve) / 2
	if m < 0 {
		m = 0
	}
	return m
}

// fixedValueWidth is the storage width of a FIXED-WIDTH column's value body (the dense leaf slot
// stride — spec/fileformat/format.md v24 "Leaf node"), or (0, false) for a VARIABLE-WIDTH column
// (text / bytea / json / jsonb / composite / array / range, and a decimal column that is not
// numeric(p,s) with p <= 18 — exactly the spillable set).
// The class decides the column's leaf region shape: fixed-width regions are a null bitmap + dense
// untagged slots; variable regions are a value directory + tagged codec bytes (NULL = a
// zero-length span). MUST stay the exact complement of isSpillable.
func fixedValueWidth(ty colType) (int, bool) {
	if ty.Composite || ty.Elem != nil || ty.RangeElem != nil {
		return 0, false
	}
	if ty.DecSlot != 0 {
		return int(ty.DecSlot), true
	}
	// Every type whose layout class has a constant body width (layout-classes.md §3); a varbytes,
	// decimal (without a slot) or jsonb body is variable. A host column is a bytea's body.
	if w, ok := ty.hostBytesWidth(); ok {
		return w, true
	}
	if w := ty.Scalar.classBodyWidth(); w > 0 {
		return w, true
	}
	return 0, false
}

// leafShape is a leaf's column-class shape — the two counts leafOverhead needs beyond N (the fixed
// and variable column counts, fixed + variable = K). Computed once per store from its column types
// and threaded through the B+tree's size arithmetic (pmap), which never sees the types themselves.
type leafShape struct {
	// GIN leaf splits copy the term and maximum storage key up.
	gin      bool
	fixed    int
	variable int
	// elided is the columns a leaf stores no region for (leaf_narrow.go); they keep their column
	// directory entry.
	elided int
	// keyLen is the one length of every key of the tree, or 0 when keys vary (leaf_narrow.go).
	keyLen int
	// forCols is the columns a leaf may write as base plus offsets (leaf_narrow.go).
	forCols []forCol
	// bits is the stored bool columns, each a bit region from two records on (leaf_bits.go): their
	// saving depends on N alone, so leafOverhead takes it.
	bits int
	// dictCols is the string columns a leaf may write as a dictionary (leaf_narrow.go), with what
	// classifying a decoded row needs: the column types, the variable columns, and the bytes the
	// stored fixed-width columns add to every record.
	dictCols   []int
	varCols    []int
	fixedBytes int
	colTypes   []colType
	// itemCols is the variable columns whose content decides a leaf's size: dictionary, symbol-table
	// and typed-array columns (leaf_sym.go). itemDict / itemSym / itemArr give each one's roles (itemArr
	// the element width, 0 when not a typed-array column).
	itemCols []int
	itemDict []bool
	itemSym  []bool
	itemArr  []int
	hasSym   bool
	// itemTab is each item column's per-column symbol table (leafSymCol), nil when it has none;
	// hasSymCol says the shape has a column that may get one.
	itemTab   []*symTable
	hasSymCol bool
	// memo is the writing store's compression memo, set on the copy a store hands its tree for an
	// insert or delete: classifying a row whose record needs a disposition plan then reuses the
	// outcomes the write already paid for. nil compresses again, to the same result.
	memo *compressMemo
}

func (s leafShape) k() int { return s.fixed + s.variable + s.elided }

// leafShapeFor is the shape of a leaf for a table with these value-column types (an index tree —
// empty colTypes — is {0, 0}).
func leafShapeFor(colTypes []colType) leafShape {
	fixed, elided, fixedBytes, bits := 0, 0, 0, 0
	var forCols []forCol
	var dictCols, varCols, itemCols, itemArr []int
	var itemDict, itemSym []bool
	var itemTab []*symTable
	hasSymCol := false
	hasSym := false
	for c, ty := range colTypes {
		if leafElideKey && ty.keyAt != 0 {
			elided++
			continue
		}
		if w, ok := fixedValueWidth(ty); ok {
			fixed++
			fixedBytes += w
			if forEligible(ty) {
				_, raw := ty.hostBytesWidth()
				forCols = append(forCols, forCol{col: c, w: w, dec: ty.DecSlot != 0, scale: ty.DecScale, raw: raw})
			}
			if bitEligible(ty) {
				bits++
			}
			continue
		}
		varCols = append(varCols, c)
		isDict := leafDict && stringPayload(ty)
		if isDict {
			dictCols = append(dictCols, c)
		}
		if isSym, w := symEligible(ty), arrElemWidth(ty); isDict || isSym || w != 0 {
			itemCols = append(itemCols, c)
			itemDict = append(itemDict, isDict)
			itemSym = append(itemSym, isSym)
			itemArr = append(itemArr, w)
			itemTab = append(itemTab, ty.sym.usable())
			hasSym = hasSym || (isSym && leafSym)
			hasSymCol = hasSymCol || (isSym && leafSymCol)
		}
	}
	return leafShape{
		fixed: fixed, variable: len(colTypes) - fixed - elided, elided: elided, forCols: forCols, bits: bits,
		dictCols: dictCols, varCols: varCols, fixedBytes: fixedBytes, colTypes: colTypes,
		itemCols: itemCols, itemDict: itemDict, itemSym: itemSym, itemArr: itemArr, hasSym: hasSym, itemTab: itemTab, hasSymCol: hasSymCol,
	}
}

// leafOverhead is the bytes a leaf's payload carries BEYOND Σ recordSize (format.md "Leaf node"):
// the flags byte, the key directory (2·N, or the 2-byte key length of a fixed-key tree), the column
// directory (2·(K+1)), and per stored region a kind byte plus — fixed-width — the null bitmap
// (ceil(N/8)) or — variable-width — the value directory (2·N). Interior nodes do not use this (their
// payload is 8·N + 4 + Σ sep_len). The bit regions' saving (leaf_bits.go), a function of N alone, is
// taken here too, so a bool column's part is 1 + 2·ceil(N/8) from two records on:
//
//	leafOverhead(N, cols) = 1 + 2·N + 2·(K+1) + F·(1 + ceil(N/8)) + V·(1 + 2·N) − B·bitsSaving(N)
func leafOverhead(n int, shape leafShape) int {
	// PROTOTYPE (leaf_narrow.go): a layout byte when any layout switch is on, and 16-bit directory
	// entries in the narrow layout.
	const dw, lead = 2, 1
	flags := leafFlagsFor(shape.keyLen)
	keyDir := dw * n
	if flags&leafFlagFixedKey != 0 {
		keyDir = 2 // the key length, once
	}
	return lead + keyDir + dw*(shape.k()+1) + shape.fixed*(1+(n+7)/8) + shape.variable*(1+dw*n) - shape.bits*bitsSaving(n)
}

// valueDisp is a value's planned on-disk disposition (large-values.md §2/§12/§13).
type valueDisp uint8

const (
	dispInline valueDisp = iota
	dispInlineComp
	dispExternal
	dispExternalComp
)

// recordPlan is a record's resolved disposition plan: per-column form, the LZ4 block a
// compressed form carries (so the serializer never re-compresses), the on-disk record size
// (the B-tree split weight), and the value_compress slabs the plan's pass-1 attempts cost.
type recordPlan struct {
	disp []valueDisp
	// comp is the LZ4 block of a compressed form, or nil when the block is the one already on a
	// deferred external-compressed value's chain (large-values.md §15) — compLen is its length
	// either way.
	comp          [][]byte
	compLen       []int
	size          int
	compressUnits int
	// external is the bytes externalized values occupy on their overflow chains — the raw payload of
	// an external-plain value, the compressed block of an external-compressed one.
	external int
	// payloadLen is each spillable, non-NULL value's content-payload length |P(v)| (0 otherwise) —
	// the raw length a compressed form records.
	payloadLen []int
}

// inlineHeaderLen is the inline-plain header a leaf writes ahead of a content payload P(v) (format.md
// "Leaf node"): the tag alone, as the value's span gives a string body's length and every other
// spillable payload is the body itself.
const inlineHeaderLen = 1

// valueFacts returns one variable-width value's planning facts: its inline-plain encoded size and
// its content-payload length. A deferred value supplies both from its stored fields, without
// reading its chain or decompressing its block (large-values.md §15).
func valueFacts(ty colType, v Value) (inline, payload int) {
	if v.IsNull() {
		return 0, 0
	}
	if v.kind == valUnfetched {
		u := v.unfetched()
		switch u.Form {
		case 0x00:
			// What it was read from fixes how much of Comp is payload; inlineHeaderLen is what this
			// process writes.
			if stringPayload(ty) {
				payload = len(u.inlinePayload())
			} else {
				payload = len(u.body())
			}
		case tagExternal:
			payload = int(u.StoredLen)
		default:
			payload = int(u.RawLen)
		}
		return payload + inlineHeaderLen, payload
	}
	if !isSpillable(ty) {
		return len(encodeValue(ty, v)), 0
	}
	// A spillable value's inline-plain encoding is its header then its payload P(v), so neither is
	// built just to be measured: a text / bytea / json body's length is its string's.
	if stringPayload(ty) {
		payload = len(v.str())
	} else {
		payload = len(valuePayload(ty, v))
	}
	return inlineHeaderLen + payload, payload
}

// stringPayload reports whether a column's content payload P(v) is a resident value's string body
// verbatim — text, bytea and json (valuePayload).
func stringPayload(ty colType) bool {
	return !ty.Composite && ty.Elem == nil && ty.RangeElem == nil &&
		ty.Scalar.classString()
}

// planningPayload is the content payload P(v) of a value the planner compresses: a resident value's,
// or an inline-deferred value's, read straight from the inline body it holds — the body after a
// text/bytea/json value's length, every other spillable body whole (format.md "Value codec"). No
// decode, so a corrupt span cannot fail planning; resolving it later reports it.
func planningPayload(ty colType, v Value) []byte {
	if v.kind == valUnfetched {
		u := v.unfetched()
		if u.Form != 0x00 {
			panic("BUG: a stored large form's compression outcome is known")
		}
		if stringPayload(ty) {
			return u.inlinePayload()
		}
		return u.body()
	}
	return valuePayload(ty, v)
}

// planningCompress is the LZ4 block of planningPayload, written into scratch. A resident string body
// is compressed in place rather than from a copy of it.
func planningCompress(scratch *lz4Scratch, ty colType, v Value) []byte {
	if v.kind != valUnfetched && stringPayload(ty) {
		scratch.out = lz4CompressInto(scratch.out, &scratch.table, v.str())
	} else {
		scratch.out = lz4CompressInto(scratch.out, &scratch.table, planningPayload(ty, v))
	}
	return scratch.out
}

// planDispositions decides each column's on-disk disposition (large-values.md §3/§12/§13;
// format.md "Large values"). Spill only when forced: if the all-inline-plain record already fits
// RECORD_MAX, nothing is compressed or spilled. Otherwise two passes, each visiting largest
// encoded size first, ties by ascending column index — deterministic, a §8 contract:
// (1) compress eligible values (payload ≥ sCompress), adopting iff the encoded compressed form is
// strictly smaller (store-smaller); (2) externalize values whose current encoded size still beats
// their pointer, moving the bytes pass 1 chose (compressed → a 0x04 chain of the compressed
// block) until the record fits. Shared by the serializer and recordSize (the B-tree split
// weight): in-memory node boundaries must match the serialized pages.
//
// The plan is a function of the row's logical values alone. A deferred value (large-values.md §15)
// contributes its sizes from its stored fields, and the outcome of a compression attempt on it is
// already known from its stored form: an external-plain value was attempted and rejected (pass 2
// ran, so pass 1 visited every candidate first), and an inline- or external-compressed one was
// adopted with the block it stores. Only an inline-deferred value, whose stored form records no
// outcome, is compressed when an attempt reaches it — from the bytes it holds.
func planDispositions(colTypes []colType, key []byte, row storedRow, pcap pageCap) recordPlan {
	return planDispositionsMemo(colTypes, key, row, pcap, nil)
}

// planDispositionsMemo is planDispositions reusing (and recording) the compression outcomes memo
// holds for resident string payloads; a nil memo compresses every attempt.
func planDispositionsMemo(colTypes []colType, key []byte, row storedRow, pcap pageCap, memo *compressMemo) recordPlan {
	capacity := pcap.c
	// Each column's inline-plain contribution to recordSize (the v24 basis — format.md "Record"):
	// a fixed-width column always its width (a NULL occupies a zero-filled slot); a variable-width
	// column 0 when NULL (a zero-length span) else its tagged inline encoding.
	inline := make([]int, len(colTypes))
	plan := recordPlan{
		disp:       make([]valueDisp, len(colTypes)),
		comp:       make([][]byte, len(colTypes)),
		compLen:    make([]int, len(colTypes)),
		payloadLen: make([]int, len(colTypes)),
	}
	size := len(key)
	for i, ty := range colTypes {
		if leafElideKey && ty.keyAt != 0 {
			inline[i] = 0 // rebuilt from the key (leaf_narrow.go)
		} else if w, ok := fixedValueWidth(ty); ok {
			inline[i] = w
		} else {
			var payload int
			inline[i], payload = valueFacts(ty, row[i])
			if isSpillable(ty) {
				plan.payloadLen[i] = payload
			}
		}
		size += inline[i]
	}
	cur := append([]int(nil), inline...)
	max := recordMaxFor(capacity, len(colTypes))
	if size <= max {
		plan.size = size
		return plan
	}
	// Pass 1 — compress (lz4.md): spillable, non-NULL, payload ≥ sCompress; largest inline-plain
	// encoded size first, ties by ascending index. Every attempt is metered (ceil(raw/capacity)
	// value_compress slabs) whether or not store-smaller adopts it — including an attempt whose
	// outcome a deferred value's stored form already records (cost.md §3: the unit counts the
	// logical attempt).
	cand := make([]int, 0, len(colTypes))
	for i := range colTypes {
		if plan.payloadLen[i] >= sCompress {
			cand = append(cand, i)
		}
	}
	sort.SliceStable(cand, func(a, b int) bool { return inline[cand[a]] > inline[cand[b]] })
	for _, i := range cand {
		if size <= max {
			break
		}
		plan.compressUnits += (plan.payloadLen[i] + capacity - 1) / capacity
		var comp []byte
		compLen := -1 // -1: the attempt is known to be rejected
		if v := row[i]; v.kind == valUnfetched && v.unfetched().Form != 0x00 {
			u := v.unfetched()
			switch u.Form {
			case tagInlineComp:
				comp, compLen = u.Comp, len(u.Comp)
			case tagExternalComp:
				compLen = int(u.StoredLen) // the block stays on the value's chain
			}
		} else if block, n, ok := memo.lookup(colTypes[i], v); ok {
			comp, compLen = block, n
		} else {
			// The attempt's block is built in a recycled buffer and copied out only if adopted.
			scratch := lz4ScratchPool.Get().(*lz4Scratch)
			comp = planningCompress(scratch, colTypes[i], v)
			compLen = len(comp)
			if inlineCompOverhead+compLen < inline[i] {
				comp = bytes.Clone(comp)
			} else {
				comp = nil
			}
			lz4ScratchPool.Put(scratch)
			memo.record(colTypes[i], v, comp, compLen)
		}
		if compLen >= 0 && inlineCompOverhead+compLen < inline[i] {
			size = size - cur[i] + inlineCompOverhead + compLen
			cur[i] = inlineCompOverhead + compLen
			plan.disp[i] = dispInlineComp
			plan.comp[i] = comp
			plan.compLen[i] = compLen
		}
	}
	if size <= max {
		plan.size = size
		return plan
	}
	// Pass 2 — externalize: anything whose current encoded size beats its pointer, largest
	// current size first, ties by ascending index. (A NULL is 1 byte and never qualifies.)
	// An encrypted file's external pointer also carries its chain's tag (encrypted.md §2).
	cand = cand[:0]
	for i, ty := range colTypes {
		ptr := externalPtrLen + pcap.tag
		if plan.disp[i] == dispInlineComp {
			ptr = externalCompPtrLen + pcap.tag
		}
		if isSpillable(ty) && cur[i] > ptr {
			cand = append(cand, i)
		}
	}
	sort.SliceStable(cand, func(a, b int) bool { return cur[cand[a]] > cur[cand[b]] })
	for _, i := range cand {
		if size <= max {
			break
		}
		ptr := externalPtrLen + pcap.tag
		next := dispExternal
		if plan.disp[i] == dispInlineComp {
			ptr = externalCompPtrLen + pcap.tag
			next = dispExternalComp
			plan.external += plan.compLen[i]
		} else {
			plan.external += plan.payloadLen[i]
		}
		plan.disp[i] = next
		size = size - cur[i] + ptr
		cur[i] = ptr
	}
	plan.size = size
	return plan
}

// deferredInStoredForm reports, per column, whether the value is deferred AND the record's plan
// stores it in exactly its stored form (large-values.md §15) — the deferred values a rewritten
// record may keep, written from their stored bytes with their chains kept.
func deferredInStoredForm(colTypes []colType, key []byte, row storedRow, capacity pageCap) []bool {
	plan := planDispositions(colTypes, key, row, capacity)
	out := make([]bool, len(row))
	for i, v := range row {
		if v.kind != valUnfetched {
			continue
		}
		switch v.unfetched().Form {
		case 0x00:
			out[i] = plan.disp[i] == dispInline
		case tagInlineComp:
			out[i] = plan.disp[i] == dispInlineComp
		case tagExternal:
			out[i] = plan.disp[i] == dispExternal
		case tagExternalComp:
			out[i] = plan.disp[i] == dispExternalComp
		}
	}
	return out
}

// recordSize is the on-disk size of a record — the weight the page-backed B+tree splits on
// (format.md "Record": key_len + Σ value_size — a fixed-width column always its width, a NULL
// variable-width value 0). Accounts for compression and out-of-line spill: a compressed value
// contributes its compressed inline form, an externalized one its fixed pointer size
// (large-values.md §12/§13). Must equal what the serializer produces, so in-memory node
// boundaries match serialized pages.
func recordSize(colTypes []colType, key []byte, row storedRow, capacity pageCap) int {
	return planDispositions(colTypes, key, row, capacity).size
}

// recordFootprint returns a record's on-disk record size (the split weight) and its stored bytes —
// that size plus the overflow-chain payload of its externalized values (memory.md §7, the
// pending-write measure).
func recordFootprint(colTypes []colType, key []byte, row storedRow, capacity pageCap, memo *compressMemo) (size, stored int) {
	plan := planDispositionsMemo(colTypes, key, row, capacity, memo)
	return plan.size, plan.size + plan.external
}

// recordScanUnits returns the per-record units a scan's up-front cost block charges beyond the
// B-tree nodes (cost.md §3; large-values.md §8/§12/§14): for every column in the query's TOUCHED
// SET (mask), pages = one page_read per overflow chain page (the chain carries the payload for
// external-plain, the COMPRESSED block for external-compressed) and decompress = ceil(raw/capacity)
// value_decompress slabs per compressed stored value (inline- or external-). Zero/zero for a
// fully-inline-plain record or an untouched column.
// spanScanUnits adds the large-value units one stored variable-column span contributes to a scan's
// cost block (cost.md §3) — read straight off its presence tag and pointer fields, the same numbers
// recordScanUnits reads off the unfetched reference readValueLazy would build from these bytes: one
// page_read per overflow-chain page and ceil(raw_len / cap) value_decompress slabs per compressed
// value; nothing for an inline-plain value. A malformed span adds nothing (resolving it reports the
// corruption). Packed-leaf.md §11 Track A4.
func spanScanUnits(span []byte, pcap pageCap, pages, decompress *int) {
	capacity, slab := pcap.c, pcap.chain()
	field := func(at int) (int, bool) {
		if at+4 > len(span) {
			return 0, false
		}
		return int(binary.BigEndian.Uint32(span[at:])), true
	}
	if len(span) == 0 {
		return
	}
	switch span[0] {
	case tagExternal:
		if n, ok := field(5); ok {
			*pages += (n + slab - 1) / slab
		}
	case tagInlineComp:
		if raw, ok := field(1); ok {
			*decompress += (raw + capacity - 1) / capacity
		}
	case tagExternalComp:
		stored, ok1 := field(5)
		raw, ok2 := field(9)
		if ok1 && ok2 {
			*pages += (stored + slab - 1) / slab
			*decompress += (raw + capacity - 1) / capacity
		}
	}
}

// inlinePlainBody returns the inline-plain body of a stored variable-column span — the bytes after a
// 0x00 presence tag — and false when the value is stored out of line or compressed (packed-leaf.md
// §11 Track A4).
func inlinePlainBody(span []byte) ([]byte, bool) {
	if len(span) == 0 || span[0] != 0x00 {
		return nil, false
	}
	return span[1:], true
}

// inlineStringPayload returns the content payload of a leaf's inline-plain string span: tagInlineBare
// and the bytes (leaf_narrow.go). It declines the 0x00 form, which a leaf never holds for a string, so
// the decoder reports it.
func inlineStringPayload(span []byte) ([]byte, bool) {
	if len(span) == 0 || span[0] != tagInlineBare {
		return nil, false
	}
	return span[1:], true
}

// varbytesPayload returns the payload of a varbytes body, only when the body is exactly the length
// prefix plus that many bytes.
func varbytesPayload(body []byte) ([]byte, bool) {
	start, end, ok := varbytesSpan(body, 0)
	if !ok || end != len(body) {
		return nil, false
	}
	return body[start:], true
}

func recordScanUnits(colTypes []colType, key []byte, row storedRow, pcap pageCap, mask []bool) (pages, decompress int) {
	// A chain page holds C − tag bytes (encrypted.md §2); a decompress slab is C.
	capacity, slab := pcap.c, pcap.chain()
	// A lazily-loaded row carries its on-disk forms as unfetched references (large-values.md
	// §14): read the units straight off them — no disposition re-plan. The numbers equal the plan
	// below by construction (the references ARE that plan's stored output, and a rewritten row keeps
	// a deferred value only where its plan stores it in its stored form — §15), so a paged and an
	// in-memory database charge identically (cost.md §3, logical cost). A row that also holds a
	// resident variable-width value (an UPDATE's new row) takes the plan.
	lazy, residentVar := false, false
	for i, v := range row {
		if v.kind == valUnfetched {
			lazy = true
		} else if _, fixed := fixedValueWidth(colTypes[i]); !fixed && !v.IsNull() {
			residentVar = true
		}
	}
	if lazy && !residentVar {
		for i, v := range row {
			if !mask[i] || v.kind != valUnfetched {
				continue
			}
			switch v.unfetched().Form {
			case 0x00:
				// Inline-deferred values live in the record — no chain page, no decompress slab
				// (lazy-record.md §8: cost is invariant; matches the resident plan's dispInline).
			case tagExternal:
				pages += (int(v.unfetched().StoredLen) + slab - 1) / slab
			case tagInlineComp:
				decompress += (int(v.unfetched().RawLen) + capacity - 1) / capacity
			case tagExternalComp:
				pages += (int(v.unfetched().StoredLen) + slab - 1) / slab
				decompress += (int(v.unfetched().RawLen) + capacity - 1) / capacity
			}
		}
		return pages, decompress
	}
	plan := planDispositions(colTypes, key, row, pcap)
	for i, d := range plan.disp {
		if !mask[i] {
			continue // an untouched column's chain/slabs are never read (cost.md §3)
		}
		switch d {
		case dispExternal:
			pages += (plan.payloadLen[i] + slab - 1) / slab
		case dispInlineComp:
			decompress += (plan.payloadLen[i] + capacity - 1) / capacity
		case dispExternalComp:
			pages += (plan.compLen[i] + slab - 1) / slab
			decompress += (plan.payloadLen[i] + capacity - 1) / capacity
		case dispInline:
		}
	}
	return pages, decompress
}

// recordCompressUnits returns the value_compress slabs storing this record costs — one
// ceil(raw/capacity) block per pass-1 compression attempt, adopted or not (cost.md §3;
// large-values.md §13). Charged once per stored row version at the statement's write site,
// never for B-tree re-encodes.
func recordCompressUnits(colTypes []colType, key []byte, row storedRow, capacity pageCap, memo *compressMemo) int {
	return planDispositionsMemo(colTypes, key, row, capacity, memo).compressUnits
}

// compressMemo holds, for one writing transaction's table store, the outcome of each pass-1
// compression attempt on a resident text / bytea / json payload: the block's length and, when
// store-smaller adopts it, the block. The same value is planned for its value_compress charge, its
// B-tree weight, and its commit encoding; with the memo it is compressed once. The outcome depends
// only on the payload bytes, which key the map, so a hit is exact and plans, bytes, and costs are
// unchanged. A key shares the value's string, so the memo retains no copy. The store's writer owns
// it; a clone starts without one, and publication drops it (snapshot.freezeMutationGenerations).
type compressMemo struct {
	mu      sync.Mutex
	entries map[string]compressOutcome
}

type compressOutcome struct {
	block   []byte // nil when the attempt is rejected
	compLen int
}

// lookup returns a recorded outcome for v's payload. A nil memo, or a payload that is not a resident
// string body, never hits.
func (m *compressMemo) lookup(ty colType, v Value) ([]byte, int, bool) {
	if m == nil || v.kind == valUnfetched || !stringPayload(ty) {
		return nil, 0, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.entries[v.str()]
	return o.block, o.compLen, ok
}

// record remembers the outcome of compressing v's payload.
func (m *compressMemo) record(ty colType, v Value, block []byte, compLen int) {
	if m == nil || v.kind == valUnfetched || !stringPayload(ty) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entries == nil {
		m.entries = make(map[string]compressOutcome)
	}
	m.entries[v.str()] = compressOutcome{block: block, compLen: compLen}
}

// valuePayload is a value's content payload P(v) — the bytes stored in the overflow chain when it is
// externalized (large-values.md §12): raw UTF-8 for text / raw bytes for bytea (both in v.Str), the
// decimal body (encoding minus its presence tag) for decimal. Only spillable types reach here.
func valuePayload(ty colType, v Value) []byte {
	if ty.Elem != nil {
		// An array's payload is its body (the ndim/flags/dims header + bitmap + element bodies);
		// a large array spills through the same overflow + LZ4 path (spec/design/array.md §4).
		return encodeArrayBody(*ty.Elem, v.arrayVal())
	}
	if ty.RangeElem != nil {
		// A range's payload is its body (the flags byte + present bound bodies, spec/design/ranges.md §4).
		return encodeRangeBody(*ty.RangeElem, v.rangeVal())
	}
	if ty.Composite {
		// A composite's payload is its body — the encoding minus the leading presence tag, i.e. the
		// null bitmap + present-field bodies (spec/design/composite.md §4).
		return encodeCompositeBody(ty.Fields, *v.composite())
	}
	switch {
	case ty.Scalar.IsTextLike(), ty.Scalar.isVarbytesCarrier():
		return []byte(v.str())
	// jsonb's payload is the tagged-node tree body (spec/design/json.md §2); json's and jsonpath's
	// are the varbytes carrier's, their verbatim / canonical UTF-8 text (§4, jsonpath.md §1).
	case ty.Scalar.isJsonbCarrier():
		return encodeJsonbBody(v.jsonb(), nil)
	case ty.Scalar.IsDecimal():
		return encodeScalar(ty.Scalar, v)[1:] // strip the leading presence tag
	default:
		panic("only spillable values are externalized")
	}
}

// valueFromStringPayload is valueFromPayload for a text / bytea / json payload already held as a
// string (stringPayload types), so the value takes the string without another copy.
func valueFromStringPayload(ty colType, payload string) (Value, error) {
	if ty.Host == byteaHostType {
		return byteaOf(payload), nil
	}
	if ty.Host != nil {
		// A host value's body is a bytea's (host-types.md §8).
		return storedHostValue(ty.Host, payload)
	}
	switch {
	case ty.Scalar.IsText():
		if !utf8.ValidString(payload) {
			return Value{}, newError(DataCorrupted, "non-UTF-8 text value")
		}
		return TextValue(payload), nil
	case ty.Scalar.IsBpchar():
		if !utf8.ValidString(payload) {
			return Value{}, newError(DataCorrupted, "non-UTF-8 text value")
		}
		return bpcharValue(payload), nil
	case ty.Scalar.isVarbytesCarrier():
		return byteaOf(payload), nil
	default: // json
		if !utf8.ValidString(payload) {
			return Value{}, newError(DataCorrupted, "non-UTF-8 json value")
		}
		return JSONValue(payload), nil
	}
}

// valueFromPayload reconstructs a value from the P(v) content gathered from its overflow chain
// (inverse of valuePayload) — large-values.md §12.
func valueFromPayload(ty colType, payload []byte) (Value, error) {
	if ty.Host == byteaHostType {
		return ByteaValue(payload), nil
	}
	if ty.Host.carriesClass() && ty.Elem == nil {
		// A jsonb- or decimal-class host value: its class's built-in value, carrying the type.
		c, err := valueFromPayload(colType{Scalar: ty.Scalar}, payload)
		if err != nil {
			return Value{}, err
		}
		return hostClassValueOf(ty.Host, c), nil
	}
	if ty.Host != nil && !ty.Scalar.isJsonbCarrier() {
		return storedHostValue(ty.Host, string(payload))
	}
	if ty.Elem != nil {
		// An array's payload is its body; decode it with a fresh cursor (spec/design/array.md §4).
		pos := 0
		return readArrayBody(ty, payload, &pos, decodeConstruct)
	}
	if ty.RangeElem != nil {
		// A range's payload is its body; decode it with a fresh cursor (spec/design/ranges.md §4).
		pos := 0
		return readRangeBody(*ty.RangeElem, payload, &pos, decodeConstruct)
	}
	if ty.Composite {
		// A composite's payload is its body (bitmap + present-field bodies); decode it with a fresh
		// cursor (spec/design/composite.md §4).
		pos := 0
		return readCompositeBody(ty, payload, &pos, decodeConstruct)
	}
	switch {
	case ty.Scalar.IsText():
		if !utf8.Valid(payload) {
			return Value{}, newError(DataCorrupted, "non-UTF-8 text value")
		}
		return TextValue(string(payload)), nil
	case ty.Scalar.IsBpchar():
		if !utf8.Valid(payload) {
			return Value{}, newError(DataCorrupted, "non-UTF-8 text value")
		}
		return bpcharValue(string(payload)), nil
	case ty.Scalar.isVarbytesCarrier():
		return ByteaValue(payload), nil
	case ty.Scalar.isJsonbCarrier():
		pos := 0
		n, err := decodeJsonbBody(payload, &pos, decodeConstruct)
		if err != nil {
			return Value{}, err
		}
		return JSONBValue(n), nil
	case ty.Scalar.IsDecimal():
		pos := 0
		return decodeDecimalBody(payload, &pos, decodeConstruct)
	default:
		return Value{}, newError(DataCorrupted, "a non-spillable type was stored external")
	}
}

// encodeInterior builds a v24 INTERIOR node payload (spec/fileformat/format.md "Interior node"):
// N+1 child pointers ‖ an N-entry end-offset separator directory ‖ the separator key blob.
// Record-free — no value codec, no overflow chains; a separator is raw order-preserving key bytes.
func encodeInterior(seps [][]byte, childPages []pageRef, pcap pageCap) []byte {
	var out []byte
	for _, cp := range childPages {
		out = cp.appendTo(out, pcap)
	}
	off := uint32(0)
	for _, s := range seps {
		off += uint32(len(s))
		out = appendU32(out, off)
	}
	for _, s := range seps {
		out = append(out, s...)
	}
	return out
}

// chainSource says where the leaf encoder finds a deferred value's stored bytes, and what it does
// with a deferred external value's existing overflow chain (large-values.md §15). An INCREMENTAL
// commit (share) keeps the chain: the rewritten record stores the same pointer and no chain page is
// written, because a chain page is immutable and the chain stays reachable from exactly one record
// of the new snapshot. A FROM-SCRATCH image renumbers every page, so it copies the chain's stored
// bytes — the raw payload or the compressed block, never decompressed — into a fresh chain. paging
// is the database the pointers name.
type chainSource struct {
	paging *sharedPaging
	share  bool
	// shared collects the first page of every chain the encoder kept, so the live-page count does
	// not count the chain as orphaned with the old leaf (memory.md §8.7).
	shared []uint32
}

func (s *chainSource) fetch(p pageRef) ([]byte, error) {
	if s.paging == nil {
		return nil, newError(DataCorrupted, "deferred large value with no pager at encode")
	}
	return s.paging.readBody(p)
}

// cap is the capacities of the database the pointers name (plaintext when there is none: an
// inline value reads no chain).
func (s *chainSource) cap() pageCap {
	if s.paging == nil {
		return pageCap{}
	}
	return s.paging.cap()
}

func (s *chainSource) readChain(first pageRef, length int) ([]byte, error) {
	var sink []uint32
	return readOverflowChain(first, length, s.fetch, s.cap(), &sink)
}

// resident returns v materialized: a deferred value resolved through the database's pager
// (unmetered, like all commit work), a resident value as is.
func (s *chainSource) resident(ty colType, v Value) (Value, error) {
	if v.kind != valUnfetched {
		return v, nil
	}
	return resolveUnfetched(ty, v.unfetched(), s.fetch, s.cap())
}

// keepChain returns the pointer to the chain carrying a deferred value's stored bytes in the image
// being written: the existing chain itself (shared), or a fresh copy.
func (s *chainSource) keepChain(first pageRef, stored int, seal sealer, take func() uint32, ovf *[]dirtyPage) (pageRef, error) {
	if s.share {
		s.shared = append(s.shared, first.page)
		return first, nil
	}
	bytes, err := s.readChain(first, stored)
	if err != nil {
		return pageRef{}, err
	}
	return writeOverflowChain(bytes, seal, take, ovf)
}

// encodeDisposedValue encodes one value's on-disk body given its planned disposition (the value
// codec, unchanged across the row-major and PAX leaf layouts): an inline-plain value is encodeValue;
// the large-value forms carry a pointer / inline-compressed block and allocate overflow chains via
// take (large-values.md §12/§13). The plan's LZ4 block is reused, so the serializer never
// re-compresses. A deferred value planned in its own stored form is written from its stored bytes —
// an inline body or block verbatim, an external pointer to its kept chain (§15) — so a rewritten
// record never re-reads, decompresses, or recompresses an unchanged value.
func encodeDisposedValue(ty colType, v Value, plan *recordPlan, c int, seal sealer, take func() uint32, ovf *[]dirtyPage, src *chainSource) ([]byte, error) {
	var u *unfetchedValue
	if v.kind == valUnfetched {
		u = v.unfetched()
	}
	pcap := seal.cap
	rawLen := plan.payloadLen[c]
	switch plan.disp[c] {
	case dispExternal:
		if u != nil && u.Form == tagExternal {
			first, err := src.keepChain(u.first(), int(u.StoredLen), seal, take, ovf)
			if err != nil {
				return nil, err
			}
			out := []byte{tagExternal}
			out = appendU32(out, first.page)
			out = appendU32(out, u.StoredLen)
			return append(out, first.tag[:pcap.tag]...), nil
		}
		r, err := src.resident(ty, v)
		if err != nil {
			return nil, err
		}
		// A text / bytea / json body is written to its chain from the string, without a copy.
		var first pageRef
		var length int
		if stringPayload(ty) {
			first, err = writeOverflowChain(r.str(), seal, take, ovf)
			length = len(r.str())
		} else {
			payload := valuePayload(ty, r)
			first, err = writeOverflowChain(payload, seal, take, ovf)
			length = len(payload)
		}
		if err != nil {
			return nil, err
		}
		out := []byte{tagExternal}
		out = appendU32(out, first.page)
		out = appendU32(out, uint32(length))
		return append(out, first.tag[:pcap.tag]...), nil
	case dispInlineComp:
		comp, err := planBlock(plan, c, u, src)
		if err != nil {
			return nil, err
		}
		out := []byte{tagInlineComp}
		out = appendU32(out, uint32(rawLen))
		out = appendU16(out, uint16(len(comp)))
		return append(out, comp...), nil
	case dispExternalComp:
		if u != nil && u.Form == tagExternalComp {
			first, err := src.keepChain(u.first(), int(u.StoredLen), seal, take, ovf)
			if err != nil {
				return nil, err
			}
			out := []byte{tagExternalComp}
			out = appendU32(out, first.page)
			out = appendU32(out, u.StoredLen)
			out = appendU32(out, u.RawLen)
			return append(out, first.tag[:pcap.tag]...), nil
		}
		// The chain carries the COMPRESSED block (its page count follows comp size).
		comp, err := planBlock(plan, c, u, src)
		if err != nil {
			return nil, err
		}
		first, err := writeOverflowChain(comp, seal, take, ovf)
		if err != nil {
			return nil, err
		}
		out := []byte{tagExternalComp}
		out = appendU32(out, first.page)
		out = appendU32(out, uint32(len(comp)))
		out = appendU32(out, uint32(rawLen))
		return append(out, first.tag[:pcap.tag]...), nil
	default:
		if u != nil && u.Form == 0x00 {
			body, err := u.bodyErr()
			if err != nil {
				return nil, err
			}
			if stringPayload(ty) {
				return append([]byte{tagInlineBare}, u.inlinePayload()...), nil
			}
			return append([]byte{0x00}, body...), nil
		}
		r, err := src.resident(ty, v)
		if err != nil {
			return nil, err
		}
		if stringPayload(ty) {
			return append([]byte{tagInlineBare}, valuePayload(ty, r)...), nil
		}
		return encodeValue(ty, r), nil
	}
}

// planBlock is the LZ4 block a compressed disposition stores: the plan's own block, or the one
// already on the deferred value's chain.
func planBlock(plan *recordPlan, c int, u *unfetchedValue, src *chainSource) ([]byte, error) {
	if plan.comp[c] != nil {
		return plan.comp[c], nil
	}
	if u == nil || u.Form != tagExternalComp {
		return nil, newError(DataCorrupted, "a chained LZ4 block with no chain")
	}
	return src.readChain(u.first(), int(u.StoredLen))
}

// encodeLeafPAX builds a v24 PAX (column-major) leaf payload from records in ascending key order
// (format.md "Leaf node"). Values are encoded in (record, column) order — so each external value's
// overflow chain is allocated via take in exactly that order (a node's own page is allocated by
// the caller first; then chains in record-then-column order), keeping the overflow page indices
// golden-pinned. A kept chain (src, large-values.md §15) allocates nothing. The bytes are then
// assembled column-major:
//
//	key dir : keyEnd[0..N)   N u32 END offsets into the key blob (leading 0 implicit)
//	key blob: N keys concatenated (ascending)
//	col dir : colStart[0..K] (K+1) u32 absolute payload offset of each column region; colStart[K]=end
//	col c   : a flags byte (0), then — fixed-width — the null bitmap (ceil(N/8), MSB-first, set =
//	          NULL) + N×width dense UNTAGGED slots (a NULL slot zero-filled), or — variable-width —
//	          an N-entry u32 end-offset value directory + the tagged value bodies (NULL = a
//	          zero-length span)
func encodeLeafPAX(colTypes []colType, keyLen int, keys [][]byte, rows []storedRow, seal sealer, take func() uint32, ovf *[]dirtyPage, src *chainSource, tabs []*symTable, colCoded bool) ([]byte, error) {
	return encodeLeafPAXMemo(colTypes, keyLen, keys, rows, seal, take, ovf, src, tabs, colCoded, nil)
}

// encodeLeafPAXMemo is encodeLeafPAX planning each record with the table store's compression memo.
func encodeLeafPAXMemo(colTypes []colType, keyLen int, keys [][]byte, rows []storedRow, seal sealer, take func() uint32, ovf *[]dirtyPage, src *chainSource, tabs []*symTable, colCoded bool, memo *compressMemo) ([]byte, error) {
	n := len(keys)
	k := len(colTypes)
	// Encode each value in (record, column) order; overflow chains allocate here. A fixed-width
	// column's slot is the untagged inline body (encodeValue minus its 0x00 tag; zeros for NULL);
	// a variable column's bytes are the tagged disposed form (empty for NULL).
	valBytes := make([][][]byte, k) // valBytes[c][i]
	nulls := make([][]bool, k)      // nulls[c][i]
	for c := range valBytes {
		valBytes[c] = make([][]byte, n)
		nulls[c] = make([]bool, n)
	}
	for i := 0; i < n; i++ {
		plan := planDispositionsMemo(colTypes, keys[i], rows[i], seal.cap, memo)
		for c, ty := range colTypes {
			isNull := rows[i][c].IsNull()
			nulls[c][i] = isNull
			w, fixed := fixedValueWidth(ty)
			switch {
			case leafElideKey && ty.keyAt != 0:
				// Not stored. The key must reproduce the value exactly, or readers would see another.
				if isNull || !bytes.Equal(keyColumnSlot(ty, keys[i]), encodeValue(ty, rows[i][c])[1:]) {
					return nil, newError(DataCorrupted, "a key column's value is not recoverable from its key")
				}
				valBytes[c][i] = nil
			case fixed && isNull:
				valBytes[c][i] = make([]byte, w) // a zero-filled slot, never read
			case fixed:
				valBytes[c][i] = encodeValue(ty, rows[i][c])[1:] // the untagged body
			case isNull:
				valBytes[c][i] = nil // a zero-length span
			default:
				b, err := encodeDisposedValue(ty, rows[i][c], &plan, c, seal, take, ovf, src)
				if err != nil {
					return nil, err
				}
				valBytes[c][i] = b
			}
		}
	}
	// PROTOTYPE (leaf_narrow.go): the narrow layout leads with a layout byte and writes every
	// directory entry as a u16.
	const dw = 2
	out, err := encodeLeafKeys(keyLen, keys)
	if err != nil {
		return nil, err
	}
	// Each stored column's region: encodeRegion's (leaf_lazy.go — the one place a region's form and
	// bytes are decided, shared with the patch encoder), or a symbol-table region (leaf_sym.go) when
	// that is smaller. A column that is not stored has an empty region: its directory entry equals the
	// next column's.
	regions := make([][]byte, k)
	symCoded := false
	for c, ty := range colTypes {
		if leafElideKey && ty.keyAt != 0 {
			continue
		}
		regions[c] = encodeRegion(ty, n, valBytes[c], nulls[c])
		tb, colTab := tabFor(tabs, c), false
		if tb == nil && colCoded {
			tb, colTab = ty.sym.usable(), true
		}
		if tb == nil || !symEligible(ty) || arrElemWidth(ty) != 0 {
			continue
		}
		items := make([]dictItem, n)
		for i := 0; i < n; i++ {
			items[i] = spanItem(ty, valBytes[c][i])
		}
		header := inlineHeaderLen
		dictS := 0
		if regions[c][0] == regionDict {
			var acc dictAcc
			for _, it := range items {
				acc.add(it, header)
			}
			dictS = dictSaving(n, acc.d, acc.dup)
		}
		// Code every inline value once: the gain decides, and the bytes are what is written.
		// Not at all when coding cannot save more than the dictionary does (symCanBeat).
		bound := 0
		for _, it := range items {
			if it.kind == dictShared {
				bound += symGainMax(header, len(it.payload))
			}
		}
		gain := 0
		var coded []byte
		var codedEnd []int
		if symCanBeat(n, bound, dictS, tb, colTab) {
			codedEnd = make([]int, n)
			for i, it := range items {
				if it.kind == dictShared {
					at := len(coded)
					coded = tb.appendEnc(coded, it.payload)
					gain += header + len(it.payload) - (len(coded) - at)
				}
				codedEnd[i] = len(coded)
			}
		}
		s := symSaving(n, gain, tb)
		if colTab {
			s = gain - (n+7)/8 // the table is the column's, not the leaf's
		}
		if s <= dictS {
			continue
		}
		symCoded = true
		var reg []byte
		if colTab {
			reg = append(reg, regionSymCol)
		} else {
			reg = append(reg, regionSym)
			reg = tb.appendTable(reg)
		}
		bm := len(reg)
		reg = append(reg, make([]byte, (n+7)/8)...)
		dir := len(reg)
		reg = append(reg, make([]byte, dw*n)...)
		base := len(reg)
		for i, it := range items {
			if it.kind == dictShared {
				lo := 0
				if i > 0 {
					lo = codedEnd[i-1]
				}
				reg = append(reg, coded[lo:codedEnd[i]]...)
			} else {
				reg[bm+i/8] |= 0x80 >> (i % 8)
				reg = append(reg, valBytes[c][i]...)
			}
			off := len(reg) - base
			reg[dir+2*i], reg[dir+2*i+1] = byte(off>>8), byte(off)
		}
		regions[c] = reg
	}
	symStats.leaves.Add(1)
	symStats.rows.Add(int64(n))
	if symCoded {
		symStats.codedLeaves.Add(1)
	}
	// The column directory — the absolute payload offset of each column region, then the payload's
	// end — and the regions.
	cur := len(out) + dw*(k+1)
	for c := 0; c <= k; c++ {
		out = append(out, byte(cur>>8), byte(cur))
		if c < k {
			cur += len(regions[c])
		}
	}
	for _, reg := range regions {
		out = append(out, reg...)
	}
	return out, nil
}

// appendLeafKeyHeader starts the key section for both full and patched leaves.
func appendLeafKeyHeader(out []byte, keyLen int, prefix []byte) []byte {
	flags := leafFlagsFor(keyLen)
	if len(prefix) != 0 {
		flags |= leafFlagPrefix
	}
	out = append(out, flags)
	if keyLen > 0 {
		out = appendU16(out, uint16(keyLen))
	}
	if len(prefix) != 0 {
		out = appendU16(out, uint16(len(prefix)))
		out = append(out, prefix...)
	}
	return out
}

// encodeLeafKeys is the head of a leaf payload (format.md "Leaf node"): the flags byte, the fixed key
// length and the shared key prefix when the leaf has them, the key directory, and the key blob.
func encodeLeafKeys(keyLen int, keys [][]byte) ([]byte, error) {
	n := len(keys)
	if keyLen > 0 {
		for i := 0; i < n; i++ {
			if len(keys[i]) != keyLen {
				return nil, newError(DataCorrupted, "a key's length is not its tree's fixed key length")
			}
		}
	}
	var prefix []byte
	if n >= 2 {
		prefix = keys[0][:leafPrefixLen(n, keys[0], keys[n-1])]
	}
	kp := len(prefix)
	if kp > 0 {
		for i := 0; i < n; i++ {
			if !bytes.HasPrefix(keys[i], prefix) {
				return nil, newError(DataCorrupted, "a leaf key does not share its leaf's key prefix")
			}
		}
	}
	out := appendLeafKeyHeader(nil, keyLen, prefix)
	if keyLen == 0 {
		off := 0
		for i := 0; i < n; i++ {
			off += len(keys[i]) - kp
			out = appendU16(out, uint16(off))
		}
	}
	for i := 0; i < n; i++ {
		out = append(out, keys[i][kp:]...)
	}
	return out, nil
}

// writeOverflowChain writes payload across a chain of overflow pages (C − tag byte slabs, in order),
// allocating each page via take and linking it with nextPage (0 terminates), then seals the pages last
// first so each binds its successor (encrypted.md §7), appending them to ovf as they are sealed.
// Returns the pointer to the first page for the record. payload is always non-empty (only values
// larger than the pointer spill — planDispositions).
func writeOverflowChain[S ~string | ~[]byte](payload S, seal sealer, take func() uint32, ovf *[]dirtyPage) (pageRef, error) {
	slab := seal.cap.chain()
	n := (len(payload) + slab - 1) / slab
	indices := make([]uint32, n)
	for i := range indices {
		indices[i] = take()
	}
	var next pageRef
	for j := n - 1; j >= 0; j-- {
		lo := j * slab
		hi := min(lo+slab, len(payload))
		bytes, tag, err := sealPage(seal, indices[j], pageOverflow, 0, uint32(hi-lo), next, payload[lo:hi])
		if err != nil {
			return pageRef{}, err
		}
		*ovf = append(*ovf, dirtyPage{index: indices[j], bytes: bytes})
		next = pageRef{page: indices[j], tag: tag}
	}
	return next, nil
}

// compositeTypeEntryBytes serializes a composite-type catalog entry's BODY (after its
// entry_kind = 1 byte): name, field count, then per field — name, its type reference (a nested
// composite's (14) or enum's (21) name, an array's (15) or range's (17) element reference, a domain's
// (22) name, a scalar's (26) directory index and typmod), then flags (bit0 not_null)
// (spec/fileformat/format.md *Composite-type entry*).
func compositeTypeEntryBytes(ct *compositeType, w *typeDirWriter) []byte {
	var out []byte
	out = appendU16(out, uint16(len(ct.Name)))
	out = append(out, ct.Name...)
	out = appendU16(out, uint16(len(ct.Fields)))
	for _, f := range ct.Fields {
		out = appendU16(out, uint16(len(f.Name)))
		out = append(out, f.Name...)
		if f.Type.Record != nil {
			panic("an anonymous record is never stored (composite.md §1)")
		}
		switch {
		case f.Domain != nil:
			// A domain-typed field (v58): code 22 + name, or an array of a domain (15, 22 + name); the
			// domain carries the typmod.
			if f.Domain.Element {
				out = append(out, 15)
			}
			out = pushNamedType(out, 22, f.Domain.Name)
		case f.Type.Comp != nil:
			out = pushNamedType(out, 14, f.Type.Comp.Name)
		case f.Type.Enum != nil:
			// An enum-typed field (v57): type code 21 + the enum's name, like a nested composite.
			out = pushNamedType(out, 21, f.Type.Enum.Name)
		case f.Type.Array != nil:
			// An array-typed field (spec/design/array.md §12): code 15, then the same element reference
			// an array column uses (§3), its element typmod included.
			out = append(out, 15)
			out = pushArrayElementType(out, w, *f.Type.Array, typmod{Decimal: f.Decimal, VarcharLen: f.VarcharLen, Temporal: f.Temporal})
		case f.Type.Range != nil:
			// A range-typed field (v41): code 17, then the same element reference a range column uses.
			out = append(out, 17)
			out = pushRangeElementType(out, w, *f.Type.Range)
		default:
			out = w.typeRef(out, f.Type, typmod{Decimal: f.Decimal, VarcharLen: f.VarcharLen, Temporal: f.Temporal})
		}
		var flags byte
		if f.NotNull {
			flags |= 0b1
		}
		out = append(out, flags)
	}
	return out
}

// enumTypeEntryBody is an enum-type entry's body (format.md *Enum-type entry*, v57): label_count
// u32, then per label in sort-key order label_len u8 ‖ label ‖ sort_key_len u8 ‖ sort key. The name
// is the key's.
func enumTypeEntryBody(e *enumType) []byte {
	var out []byte
	out = binary.BigEndian.AppendUint32(out, uint32(len(e.labels)))
	for _, l := range e.labels {
		out = append(out, byte(len(l.Label)))
		out = append(out, l.Label...)
		out = append(out, byte(len(l.SortKey)))
		out = append(out, l.SortKey...)
	}
	return out
}

// decodeEnumTypeEntry decodes an enum-type entry (the loader's kind-6 stream entry: the name, then
// the body). Rejects (XX001) a label over 63 bytes or not UTF-8, a duplicate label, a malformed sort
// key, and sort keys not strictly ascending.
func decodeEnumTypeEntry(buf []byte, pos *int) (*enumType, error) {
	name, err := readString(buf, pos)
	if err != nil {
		return nil, err
	}
	count, err := readU32(buf, pos)
	if err != nil {
		return nil, err
	}
	// Each label takes at least 3 bytes, so a count the entry cannot hold is corrupt before any
	// allocation sized by it.
	rest := len(buf) - *pos
	if rest < 0 {
		rest = 0
	}
	if uint64(count) > uint64(rest/3) {
		return nil, newError(DataCorrupted, "enum label count exceeds the entry")
	}
	labels := make([]*enumLabel, 0, count)
	seen := make(map[string]bool, count)
	for i := uint32(0); i < count; i++ {
		n, err := readU8(buf, pos)
		if err != nil {
			return nil, err
		}
		if int(n) > enumMaxLabelBytes {
			return nil, newError(DataCorrupted, "enum label longer than 63 bytes")
		}
		lb, err := take(buf, pos, int(n))
		if err != nil {
			return nil, err
		}
		if !utf8.Valid(lb) {
			return nil, newError(DataCorrupted, "enum label is not valid UTF-8")
		}
		k, err := readU8(buf, pos)
		if err != nil {
			return nil, err
		}
		kb, err := take(buf, pos, int(k))
		if err != nil {
			return nil, err
		}
		if !enumValidSortKey(kb) {
			return nil, newError(DataCorrupted, "malformed enum sort key")
		}
		if len(labels) > 0 && bytes.Compare(labels[len(labels)-1].SortKey, kb) >= 0 {
			return nil, newError(DataCorrupted, "enum sort keys are not strictly ascending")
		}
		label := string(lb)
		if seen[label] {
			return nil, newError(DataCorrupted, "duplicate enum label")
		}
		seen[label] = true
		labels = append(labels, &enumLabel{Label: label, SortKey: append([]byte(nil), kb...)})
	}
	return newEnumTypeSorted(name, labels), nil
}

// decodeCompositeTypeEntry decodes a composite-type catalog entry's body (inverse of
// compositeTypeEntryBytes); the caller has already consumed the entry_kind byte. Nested composite
// fields hold the referenced type's NAME (resolved/validated after the whole catalog is read — the
// two-pass load).
func decodeCompositeTypeEntry(buf []byte, pos *int, ld *typeDirLoad) (*compositeType, error) {
	name, err := readString(buf, pos)
	if err != nil {
		return nil, err
	}
	fieldCount, err := readU16(buf, pos)
	if err != nil {
		return nil, err
	}
	// CREATE TYPE requires a field; a fieldless type would also give array elements zero-byte bodies.
	if fieldCount == 0 {
		return nil, newError(DataCorrupted, "composite type has no fields")
	}
	fields := make([]compositeField, 0, fieldCount)
	for i := uint16(0); i < fieldCount; i++ {
		fname, err := readString(buf, pos)
		if err != nil {
			return nil, err
		}
		tc, err := readU8(buf, pos)
		if err != nil {
			return nil, err
		}
		var fty dataType
		var fdomain *domainUse
		var tm typmod
		switch {
		case tc == 22:
			// A domain-typed field (v58): the loader fills in the erased type (domain.md §7).
			tn, err := readString(buf, pos)
			if err != nil {
				return nil, err
			}
			fty, fdomain = scalarT(scalarInt32), &domainUse{Name: tn}
		case tc == 15 && *pos < len(buf) && buf[*pos] == 22:
			_, tn, _, err := readArrayElementDecl(buf, pos, ld)
			if err != nil {
				return nil, err
			}
			fty, fdomain = scalarT(scalarInt32), &domainUse{Name: tn, Element: true}
		case tc == 14 || tc == 21:
			tn, err := readString(buf, pos)
			if err != nil {
				return nil, err
			}
			fty = compositeT(tn)
			if tc == 21 {
				fty = enumT(tn)
			}
		case tc == 15:
			// An array-typed field (spec/design/array.md §12): the element reference and its typmod.
			elem, etm, err := readArrayElementType(buf, pos, ld)
			if err != nil {
				return nil, err
			}
			fty, tm = arrayT(elem), etm
		case tc == 17:
			// A range-typed field (v41): the range element reference.
			elem, err := readRangeElementType(buf, pos, ld)
			if err != nil {
				return nil, err
			}
			fty = rangeT(elem)
		case tc == typeRefScalar:
			if fty, tm, err = ld.readType(buf, pos); err != nil {
				return nil, err
			}
		default:
			return nil, newError(DataCorrupted, "unknown field type code")
		}
		flags, err := readU8(buf, pos)
		if err != nil {
			return nil, err
		}
		if flags&^uint8(0b1) != 0 {
			return nil, newError(DataCorrupted, "reserved composite field flag set")
		}
		fields = append(fields, compositeField{Name: fname, Type: fty, Decimal: tm.Decimal, VarcharLen: tm.VarcharLen, Temporal: tm.Temporal, NotNull: flags&0b1 != 0, Domain: fdomain})
	}
	return &compositeType{Name: name, Fields: fields}, nil
}

// sequenceEntryBytes serializes a sequence catalog entry's BODY (after its entry_kind = 2 byte):
// name, then the six fixed i64 fields (big-endian two's-complement, no sign-flip) and a flags byte
// — spec/fileformat/format.md *Sequence entry*. Fixed-width, every field present (no presence tags).
func sequenceEntryBytes(s *sequenceDef) []byte {
	var out []byte
	out = appendU16(out, uint16(len(s.Name)))
	out = append(out, s.Name...)
	out = appendI64(out, s.Increment)
	out = appendI64(out, s.MinValue)
	out = appendI64(out, s.MaxValue)
	out = appendI64(out, s.Start)
	out = appendI64(out, s.Cache)
	out = appendI64(out, s.LastValue)
	var flags byte
	if s.Cycle {
		flags |= 0b1
	}
	if s.IsCalled {
		flags |= 0b10
	}
	if s.OwnedBy != nil {
		flags |= 0b100 // bit2 has_owner (v13)
	}
	out = append(out, flags)
	// The OWNED BY tail (v13): only present when has_owner — owner table name + column ordinal
	// (spec/design/sequences.md §12, format.md *Sequence entry*).
	if s.OwnedBy != nil {
		out = appendU16(out, uint16(len(s.OwnedBy.Table)))
		out = append(out, s.OwnedBy.Table...)
		out = appendU16(out, s.OwnedBy.Column)
	}
	return out
}

// decodeSequenceEntry decodes a sequence catalog entry's body (inverse of sequenceEntryBytes); the
// caller has already consumed the entry_kind byte.
func decodeSequenceEntry(buf []byte, pos *int) (*sequenceDef, error) {
	name, err := readString(buf, pos)
	if err != nil {
		return nil, err
	}
	increment, err := readI64(buf, pos)
	if err != nil {
		return nil, err
	}
	minValue, err := readI64(buf, pos)
	if err != nil {
		return nil, err
	}
	maxValue, err := readI64(buf, pos)
	if err != nil {
		return nil, err
	}
	start, err := readI64(buf, pos)
	if err != nil {
		return nil, err
	}
	cache, err := readI64(buf, pos)
	if err != nil {
		return nil, err
	}
	lastValue, err := readI64(buf, pos)
	if err != nil {
		return nil, err
	}
	flags, err := readU8(buf, pos)
	if err != nil {
		return nil, err
	}
	if flags&^uint8(0b111) != 0 {
		return nil, newError(DataCorrupted, "reserved sequence flag set")
	}
	// The OWNED BY tail (v13): present iff bit2 (has_owner) is set.
	var owner *seqOwner
	if flags&0b100 != 0 {
		ownerTable, err := readString(buf, pos)
		if err != nil {
			return nil, err
		}
		ownerCol, err := readU16(buf, pos)
		if err != nil {
			return nil, err
		}
		owner = &seqOwner{Table: ownerTable, Column: ownerCol}
	}
	return &sequenceDef{
		Name:      name,
		Increment: increment,
		MinValue:  minValue,
		MaxValue:  maxValue,
		Start:     start,
		Cache:     cache,
		Cycle:     flags&0b1 != 0,
		LastValue: lastValue,
		IsCalled:  flags&0b10 != 0,
		OwnedBy:   owner,
	}, nil
}

// collationEntryBytes serializes a collation reference entry's BODY (after its entry_kind = 3 byte,
// v18): a flags byte (bit0 is_default), then metadata ONLY — name + unicode_version + cldr_version +
// description, each u16-len + UTF-8. NO table: it is vendored into the binary and resolved by name on
// open (spec/design/collation.md §2/§5/§9).
func collationEntryBytes(c *compiledCollation, isDefault bool) []byte {
	var out []byte
	var flags byte
	if isDefault {
		flags = 0b1
	}
	out = append(out, flags)
	out = appendString(out, c.Name)
	out = appendString(out, c.UnicodeVersion)
	out = appendString(out, c.CldrVersion)
	out = appendString(out, c.Description)
	return out
}

// decodeCollationEntry decodes a collation reference entry's body (inverse of collationEntryBytes);
// the caller has consumed the entry_kind byte. Reads the metadata, then resolves the compiled table
// from env's loaded set by name (§2/§9) — the table is no longer in the file. Returns the
// resolved collation + whether it is the per-database default (the is_default flag bit).
func decodeCollationEntry(buf []byte, pos *int, env *Environment) (*compiledCollation, bool, error) {
	flags, err := readU8(buf, pos)
	if err != nil {
		return nil, false, err
	}
	if flags&^uint8(0b1) != 0 {
		return nil, false, newError(DataCorrupted, "reserved collation flag set")
	}
	isDefault := flags&0b1 != 0
	name, err := readString(buf, pos)
	if err != nil {
		return nil, false, err
	}
	unicode, err := readString(buf, pos)
	if err != nil {
		return nil, false, err
	}
	cldr, err := readString(buf, pos)
	if err != nil {
		return nil, false, err
	}
	desc, err := readString(buf, pos)
	if err != nil {
		return nil, false, err
	}
	// The file records only the version PIN; the table comes from a loaded bundle (the handle's
	// Environment must provide this collation — collation.md §4/§9). A name no loaded bundle
	// provides at all is the graded verdict's legible refusal (slice 2d, collation.md §12 /
	// compatibility.md §7): the open is refused with XX002 naming the collation + version, rather than
	// degrading the rest of the database (the conservative resolution of compatibility.md §12 open #3 —
	// a version-skewed collation, by contrast, opens and is enforced read-only at write time §14).
	loaded := env.collation(name)
	if loaded == nil {
		return nil, false, newError(CollationVersionMismatch,
			fmt.Sprintf("collation \"%s\" (@ %s/%s) is not provided by any loaded bundle", name, unicode, cldr))
	}
	coll := &compiledCollation{
		Name:           name,
		UnicodeVersion: unicode,
		CldrVersion:    cldr,
		Description:    desc,
		Singles:        loaded.Singles,
		Contractions:   loaded.Contractions,
		maxContraction: loaded.maxContraction,
	}
	return coll, isDefault, nil
}

// viewEntryBytes serializes a view catalog entry's BODY (after its entry_kind = 5 byte) — format.md
// *View entry*: the name; the output columns, each its name, a flags byte (bit0 has_default, v48), and
// the default's text when set; the definition (u32 length); the dependency list (in (name, kind) byte
// order, each table's columns in name byte order); the check option; and the view flags byte (v48:
// bit0 security_barrier, bit1 security_invoker).
func viewEntryBytes(v *viewDef) []byte {
	var out []byte
	out = appendString(out, v.Name)
	out = appendU16(out, uint16(len(v.Columns)))
	for i, c := range v.Columns {
		out = appendString(out, c)
		if d := v.viewDefault(i); d != nil {
			out = append(out, 1)
			out = appendU32(out, uint32(len(d.ExprText)))
			out = append(out, d.ExprText...)
		} else {
			out = append(out, 0)
		}
	}
	out = appendU32(out, uint32(len(v.Definition)))
	out = append(out, v.Definition...)
	out = appendU16(out, uint16(len(v.Deps)))
	for _, d := range v.Deps {
		out = append(out, byte(d.Kind))
		out = appendString(out, d.Name)
		out = appendU16(out, uint16(len(d.Columns)))
		for _, c := range d.Columns {
			out = appendString(out, c)
		}
	}
	out = append(out, byte(v.CheckOption))
	var flags byte
	if v.SecurityBarrier {
		flags |= 1
	}
	if v.SecurityInvoker {
		flags |= 2
	}
	if v.Materialized {
		flags |= 4
	}
	if v.Populated {
		flags |= 8
	}
	out = append(out, flags)
	return out
}

// readLongString reads a u32-length-prefixed UTF-8 string (a view definition or column default).
func readLongString(buf []byte, pos *int, what string) (string, error) {
	n, err := readU32(buf, pos)
	if err != nil {
		return "", err
	}
	if uint64(*pos)+uint64(n) > uint64(len(buf)) {
		return "", newError(DataCorrupted, "truncated "+what)
	}
	b := buf[*pos : *pos+int(n)]
	if !utf8.Valid(b) {
		return "", newError(DataCorrupted, what+" is not UTF-8")
	}
	*pos += int(n)
	return string(b), nil
}

// decodeViewEntry decodes a view catalog entry's body (inverse of viewEntryBytes); the caller has
// consumed the entry_kind byte. The definition is parsed (kept unparsed if it does not parse as a
// subquery_expr) but never planned (views.md §3).
func decodeViewEntry(buf []byte, pos *int) (*viewDef, error) {
	name, err := readString(buf, pos)
	if err != nil {
		return nil, err
	}
	colCount, err := readU16(buf, pos)
	if err != nil {
		return nil, err
	}
	columns := make([]string, 0, colCount)
	defaults := make([]*defaultExprDef, 0, colCount)
	for i := 0; i < int(colCount); i++ {
		c, err := readString(buf, pos)
		if err != nil {
			return nil, err
		}
		columns = append(columns, c)
		flags, err := readU8(buf, pos)
		if err != nil {
			return nil, err
		}
		switch flags {
		case 0:
			defaults = append(defaults, nil)
		case 1:
			text, err := readLongString(buf, pos, "view column default")
			if err != nil {
				return nil, err
			}
			// Text this binary cannot parse is kept, unparsed (spec/design/unparsable-definitions.md).
			expr, perr := parseExpression(text)
			if perr != nil {
				expr = exprNode{}
			}
			defaults = append(defaults, &defaultExprDef{ExprText: text, Expr: expr, Unparsed: perr != nil})
		default:
			return nil, newError(DataCorrupted, "unknown view column flags")
		}
	}
	definition, err := readLongString(buf, pos, "view definition")
	if err != nil {
		return nil, err
	}
	depCount, err := readU16(buf, pos)
	if err != nil {
		return nil, err
	}
	deps := make([]viewDep, 0, depCount)
	for i := 0; i < int(depCount); i++ {
		kind, err := readU8(buf, pos)
		if err != nil {
			return nil, err
		}
		if kind > byte(viewDepType) {
			return nil, newError(DataCorrupted, "unknown view dependency kind")
		}
		depName, err := readString(buf, pos)
		if err != nil {
			return nil, err
		}
		n, err := readU16(buf, pos)
		if err != nil {
			return nil, err
		}
		if viewDepKind(kind) != viewDepTable && n != 0 {
			return nil, newError(DataCorrupted, "a non-table view dependency lists columns")
		}
		var cols []string
		for k := 0; k < int(n); k++ {
			c, err := readString(buf, pos)
			if err != nil {
				return nil, err
			}
			cols = append(cols, c)
		}
		deps = append(deps, viewDep{Kind: viewDepKind(kind), Name: depName, Columns: cols})
	}
	option, err := readU8(buf, pos)
	if err != nil {
		return nil, err
	}
	if option > byte(checkOptionCascaded) {
		return nil, newError(DataCorrupted, "unknown view check option")
	}
	viewFlags, err := readU8(buf, pos)
	if err != nil {
		return nil, err
	}
	if viewFlags&^0b1111 != 0 {
		return nil, newError(DataCorrupted, "unknown view flags")
	}
	// A materialized view (v63, materialized-views.md §5): populated only with materialized, and no
	// view option, check option, or column default.
	materialized := viewFlags&4 != 0
	if viewFlags&8 != 0 && !materialized {
		return nil, newError(DataCorrupted, "a populated view that is not materialized")
	}
	if materialized {
		hasDefault := slices.ContainsFunc(defaults, func(d *defaultExprDef) bool { return d != nil })
		if viewFlags&3 != 0 || option != 0 || hasDefault {
			return nil, newError(DataCorrupted, "a materialized view with a view option or default")
		}
	}
	// A definition this binary cannot parse — typically newer syntax — is kept, unparsed, rather than
	// failing the load (spec/design/unparsable-definitions.md): every use of the view is XX003.
	body, depth, err := parseViewDefinition(definition)
	if err != nil {
		body, depth = nil, 0
	}
	return &viewDef{
		Name: name, Columns: columns, Definition: definition, Deps: deps, Body: body, Depth: depth, Unparsed: err != nil, CheckOption: checkOption(option),
		Defaults: defaults, SecurityBarrier: viewFlags&1 != 0, SecurityInvoker: viewFlags&2 != 0,
		Materialized: materialized, Populated: viewFlags&8 != 0,
	}, nil
}

// checkMatviewTable checks the table half of a materialized view (format.md *A materialized view*,
// v63): it exists, its columns match the view's output names, it carries no constraint, key, or
// column flag other than a collation, and an unpopulated view's table holds no row. Any violation is
// XX001.
func checkMatviewTable(snap *snapshot, v *viewDef) error {
	corrupt := func(msg string) error { return newError(DataCorrupted, msg) }
	table, ok := snap.table(v.Name)
	if !ok {
		return corrupt("a materialized view has no table")
	}
	if len(table.Columns) != len(v.Columns) {
		return corrupt("a materialized view's columns differ from its table's")
	}
	for i, c := range table.Columns {
		if c.Name != v.Columns[i] {
			return corrupt("a materialized view's columns differ from its table's")
		}
	}
	flagged := false
	for _, c := range table.Columns {
		if c.PrimaryKey || c.NotNull || c.Default != nil || c.DefaultExpr != nil || c.Identity != nil ||
			c.Generated != nil || c.GeneratedVirtual || c.Domain != nil {
			flagged = true
		}
	}
	if flagged || len(table.PK) != 0 || len(table.Checks) != 0 || len(table.ForeignKeys) != 0 || len(table.Exclusions) != 0 {
		return corrupt("a materialized view's table has a constraint")
	}
	if !v.Populated {
		if n, ok := snap.store(v.Name).Count(); ok && n != 0 {
			return corrupt("an unpopulated materialized view holds rows")
		}
	}
	return nil
}

// viewDepLess reports whether dependency a sorts before b in the persisted (name bytes, kind code)
// order (format.md *View entry*).
func viewDepLess(a, b viewDep) bool {
	if a.Name != b.Name {
		return a.Name < b.Name
	}
	return a.Kind < b.Kind
}

// installViews validates the loaded views against the catalog and registers them (format.md *View
// entry*): each dependency names an existing table / view / sequence / composite type of its kind,
// each listed column exists in its table, the dependencies are in (name, kind) order without repeats,
// the view-dependency graph is acyclic, and output names are non-empty and unique. Any violation is
// XX001.
func installViews(snap *snapshot, views []*viewDef) error {
	corrupt := func(msg string) error { return newError(DataCorrupted, msg) }
	names := map[string]bool{}
	for _, v := range views {
		if names[v.Name] {
			return corrupt("duplicate view name")
		}
		names[v.Name] = true
	}
	for _, v := range views {
		if len(v.Columns) == 0 {
			return corrupt("a view has no column")
		}
		for i, c := range v.Columns {
			if c == "" || slices.Contains(v.Columns[:i], c) {
				return corrupt("empty or duplicate view column name")
			}
		}
		if _, ok := snap.table(v.Name); (ok && !v.Materialized) || snap.sequence(v.Name) != nil {
			return corrupt("a view name collides with another relation")
		}
		if v.Materialized {
			if err := checkMatviewTable(snap, v); err != nil {
				return err
			}
		}
		for i, d := range v.Deps {
			if i > 0 && !viewDepLess(v.Deps[i-1], d) {
				return corrupt("view dependencies out of order or repeated")
			}
			switch d.Kind {
			case viewDepTable:
				if slices.ContainsFunc(views, func(w *viewDef) bool { return w.Materialized && w.Name == d.Name }) {
					return corrupt("a view records a table dependency on a materialized view")
				}
				table, ok := snap.table(d.Name)
				if !ok {
					return corrupt("a view depends on a missing table")
				}
				for k, c := range d.Columns {
					if slices.Contains(d.Columns[:k], c) {
						return corrupt("duplicate view dependency column")
					}
					if table.ColumnIndex(c) < 0 {
						return corrupt("a view depends on a missing column")
					}
				}
			case viewDepView:
				if !names[d.Name] {
					return corrupt("a view depends on a missing view")
				}
			case viewDepSequence:
				if snap.sequence(d.Name) == nil {
					return corrupt("a view depends on a missing sequence")
				}
			case viewDepType:
				if !snap.typeNameTaken(d.Name) {
					return corrupt("a view depends on a missing type")
				}
			}
		}
	}
	// Acyclicity: repeatedly settle a view whose view dependencies are all settled.
	settled := map[string]bool{}
	for len(settled) < len(views) {
		before := len(settled)
		for _, v := range views {
			if settled[v.Name] {
				continue
			}
			ready := true
			for _, d := range v.Deps {
				if d.Kind == viewDepView && !settled[d.Name] {
					ready = false
					break
				}
			}
			if ready {
				settled[v.Name] = true
			}
		}
		if len(settled) == before {
			return corrupt("a cycle through view dependencies")
		}
	}
	for _, v := range views {
		snap.views[v.Name] = v
	}
	return nil
}

// statisticsColumnEntries is one column's statistics entries: its summary, then its MCV, histogram
// and term items.
func statisticsColumnEntries(s *snapshot, item sortedColumnStatistics) [][]byte {
	var entries [][]byte
	{
		table := s.tables[item.table]
		statistics := item.statistics
		summary := []byte{4, 0}
		summary = appendString(summary, table.Name)
		summary = appendU16(summary, uint16(item.column))
		flags := byte(0)
		if statistics.Stale {
			flags |= 1
		}
		if statistics.DistinctCount != nil {
			flags |= 2
		}
		if statistics.Terms != nil {
			flags |= 4
		}
		summary = append(summary, flags)
		summary = appendI64(summary, statistics.AnalyzedRows)
		summary = appendI64(summary, statistics.NullCount)
		summary = appendI64(summary, statistics.WidthSum)
		distinct := int64(0)
		if statistics.DistinctCount != nil {
			distinct = *statistics.DistinctCount
		}
		summary = appendI64(summary, distinct)
		summary = appendU32(summary, statistics.SampleRows)
		summary = appendU32(summary, statistics.SampleNonNullRows)
		summary = appendU16(summary, uint16(len(statistics.MCV)))
		summary = appendU16(summary, uint16(len(statistics.Histogram)))
		if terms := statistics.Terms; terms != nil {
			summary = appendI64(summary, terms.Occurrences)
			summary = appendI64(summary, terms.UntrackedRows)
			summary = appendU16(summary, uint16(len(terms.Entries)))
		}
		entries = append(entries, summary)

		// A persisted statistics value is a single value, never a leaf slot (format.md v51).
		colType := s.stores[item.table].colTypes[item.column].valueType()
		for ordinal, mcv := range statistics.MCV {
			entry := []byte{4, 1}
			entry = appendString(entry, table.Name)
			entry = appendU16(entry, uint16(item.column))
			entry = appendU16(entry, uint16(ordinal))
			entry = appendU32(entry, mcv.Frequency)
			encoded := encodeValue(colType, mcv.Value.Value)
			entry = appendU16(entry, uint16(len(encoded)))
			entry = append(entry, encoded...)
			entries = append(entries, entry)
		}
		for ordinal, bound := range statistics.Histogram {
			entry := []byte{4, 2}
			entry = appendString(entry, table.Name)
			entry = appendU16(entry, uint16(item.column))
			entry = appendU16(entry, uint16(ordinal))
			encoded := encodeValue(colType, bound.Value)
			entry = appendU16(entry, uint16(len(encoded)))
			entry = append(entry, encoded...)
			entries = append(entries, entry)
		}
		// v42 GIN term items (statistics.md §4.5/§7).
		if terms := statistics.Terms; terms != nil {
			for ordinal, term := range terms.Entries {
				entry := []byte{4, 3}
				entry = appendString(entry, table.Name)
				entry = appendU16(entry, uint16(item.column))
				entry = appendU16(entry, uint16(ordinal))
				entry = appendI64(entry, term.Rows)
				entry = appendU16(entry, uint16(len(term.Term)))
				entry = append(entry, term.Term...)
				entries = append(entries, entry)
			}
		}
	}
	return entries
}

func decodeStatisticsValue(buf []byte, pos *int, s *snapshot, tableKey string, column int) (statisticsValue, error) {
	table := s.tables[tableKey]
	if table == nil || column < 0 || column >= len(table.Columns) {
		return statisticsValue{}, newError(DataCorrupted, "statistics reference an unknown table or column")
	}
	colType := s.stores[tableKey].colTypes[column].valueType() // a single value, never a leaf slot
	valueLen, err := readU16(buf, pos)
	if err != nil {
		return statisticsValue{}, err
	}
	if valueLen == 0 || int(valueLen) > statisticsMaxValueBytes {
		return statisticsValue{}, newError(DataCorrupted, "invalid statistics value length")
	}
	encoded, err := take(buf, pos, int(valueLen))
	if err != nil {
		return statisticsValue{}, err
	}
	valuePos := 0
	value, err := readValue(colType, encoded, &valuePos, nil, nil)
	if err != nil {
		return statisticsValue{}, err
	}
	if valuePos != len(encoded) || !bytes.Equal(encodeValue(colType, value), encoded) {
		return statisticsValue{}, newError(DataCorrupted, "noncanonical statistics value")
	}
	if value.kind == ValNull {
		return statisticsValue{}, newError(DataCorrupted, "statistics values may not be NULL")
	}
	_, _, _, _, collationSkewed := s.collationSkew(table.Columns[column].Collation)
	var coll *compiledCollation
	if table.Columns[column].Collation != "" {
		coll = s.resolveCollation(table.Columns[column].Collation)
	}
	var key []byte
	if !collationSkewed && !table.Columns[column].Type.customKeyUnavailable() {
		key, err = encodeTypedKey(table.Columns[column].Type, value, coll)
		if err != nil {
			return statisticsValue{}, newError(DataCorrupted, "invalid statistics comparison value")
		}
	}
	// A skewed collation's values were ordered with the file-pinned bundle. They remain
	// byte-canonical, but current comparison keys are not valid evidence about their old order.
	// The estimator ignores these facts and upgradeCollations clears them. A custom-key type without
	// its host code (host-types.md §9) has no key at all: its values are kept unkeyed and unchecked
	// for order, so the database still opens.
	// The length-bounded encoded bytes already matched the canonical form.
	if len(key) > statisticsMaxValueBytes {
		return statisticsValue{}, newError(DataCorrupted, "oversized persisted statistics value")
	}
	return statisticsValue{Value: value, Key: key}, nil
}

type statisticsGroupKey struct {
	table  string
	column int
}

func decodeStatisticsEntry(buf []byte, pos *int, s *snapshot, expected map[statisticsGroupKey][3]int) error {
	subkind, err := readU8(buf, pos)
	if err != nil {
		return err
	}
	tableName, err := readString(buf, pos)
	if err != nil {
		return err
	}
	tableKey := tableName
	columnRaw, err := readU16(buf, pos)
	if err != nil {
		return err
	}
	column := int(columnRaw)
	table := s.tables[tableKey]
	if table == nil {
		return newError(DataCorrupted, "statistics reference an unknown table")
	}
	if column >= len(table.Columns) {
		return newError(DataCorrupted, "statistics reference an unknown column")
	}
	_, _, _, _, collationSkewed := s.collationSkew(table.Columns[column].Collation)
	// An unavailable custom-key column's values carry no key (decodeStatisticsValue): skip the
	// key-order checks as for a skewed collation.
	collationSkewed = collationSkewed || table.Columns[column].Type.customKeyUnavailable()
	groupKey := statisticsGroupKey{tableKey, column}
	switch subkind {
	case 0:
		if _, exists := expected[groupKey]; exists {
			return newError(DataCorrupted, "duplicate statistics summary")
		}
		flags, err := readU8(buf, pos)
		if err != nil {
			return err
		}
		analyzedRows, err := readI64(buf, pos)
		if err != nil {
			return err
		}
		nullCount, err := readI64(buf, pos)
		if err != nil {
			return err
		}
		widthSum, err := readI64(buf, pos)
		if err != nil {
			return err
		}
		distinctRaw, err := readI64(buf, pos)
		if err != nil {
			return err
		}
		sampleRows, err := readU32(buf, pos)
		if err != nil {
			return err
		}
		sampleNonNull, err := readU32(buf, pos)
		if err != nil {
			return err
		}
		mcvRaw, err := readU16(buf, pos)
		if err != nil {
			return err
		}
		histRaw, err := readU16(buf, pos)
		if err != nil {
			return err
		}
		distribution := flags&2 != 0
		termFlag := flags&4 != 0
		var termOccurrences, untrackedRows int64
		termCount := 0
		if termFlag {
			if termOccurrences, err = readI64(buf, pos); err != nil {
				return err
			}
			if untrackedRows, err = readI64(buf, pos); err != nil {
				return err
			}
			termRaw, err := readU16(buf, pos)
			if err != nil {
				return err
			}
			termCount = int(termRaw)
		}
		if flags&^byte(7) != 0 || analyzedRows < 0 || nullCount < 0 || nullCount > analyzedRows || widthSum < 0 || int64(sampleRows) > analyzedRows || int(sampleRows) > statisticsSampleRows || sampleNonNull > sampleRows || int(mcvRaw) > statisticsMCVEntries || int(histRaw) > statisticsHistogramBounds || (distribution && distinctRaw < 0) || (!distribution && distinctRaw != 0) || (distribution && distinctRaw > analyzedRows-nullCount) || (histRaw != 0 && histRaw < 2) || distribution != statisticsDistributionEligible(table.Columns[column].Type) ||
			termFlag != termEligible(s.stores[tableKey].colTypes[column]) || termOccurrences < 0 || untrackedRows < 0 ||
			untrackedRows > analyzedRows-nullCount || termCount > statisticsTermEntries {
			return newError(DataCorrupted, "invalid statistics summary")
		}
		statistics := &columnStatistics{AnalyzedRows: analyzedRows, Stale: flags&1 != 0, NullCount: nullCount, WidthSum: widthSum, SampleRows: sampleRows, SampleNonNullRows: sampleNonNull}
		if distribution {
			statistics.DistinctCount = &distinctRaw
		}
		if termFlag {
			statistics.Terms = &termStatistics{Occurrences: termOccurrences, UntrackedRows: untrackedRows}
		}
		s.putColumnStatistics(tableKey, column, statistics)
		expected[groupKey] = [3]int{int(mcvRaw), int(histRaw), termCount}
	case 1:
		counts, exists := expected[groupKey]
		if !exists {
			return newError(DataCorrupted, "statistics MCV precedes its summary")
		}
		ordinalRaw, err := readU16(buf, pos)
		if err != nil {
			return err
		}
		frequency, err := readU32(buf, pos)
		if err != nil {
			return err
		}
		value, err := decodeStatisticsValue(buf, pos, s, tableKey, column)
		if err != nil {
			return err
		}
		statistics := s.columnStatistics(tableKey, column)
		ordinal := int(ordinalRaw)
		if ordinal != len(statistics.MCV) || ordinal >= counts[0] || frequency == 0 || frequency > statistics.SampleNonNullRows {
			return newError(DataCorrupted, "invalid statistics MCV ordinal or frequency")
		}
		if !collationSkewed {
			for _, existing := range statistics.MCV {
				if bytes.Equal(existing.Value.Key, value.Key) {
					return newError(DataCorrupted, "duplicate statistics MCV value")
				}
			}
		}
		if !collationSkewed && len(statistics.MCV) > 0 {
			previous := statistics.MCV[len(statistics.MCV)-1]
			if frequency > previous.Frequency || (frequency == previous.Frequency && bytes.Compare(value.Key, previous.Value.Key) < 0) {
				return newError(DataCorrupted, "statistics MCV values are out of order")
			}
		}
		statistics.MCV = append(statistics.MCV, statisticsMCV{Value: value, Frequency: frequency})
	case 2:
		counts, exists := expected[groupKey]
		if !exists {
			return newError(DataCorrupted, "statistics histogram precedes its summary")
		}
		ordinalRaw, err := readU16(buf, pos)
		if err != nil {
			return err
		}
		value, err := decodeStatisticsValue(buf, pos, s, tableKey, column)
		if err != nil {
			return err
		}
		statistics := s.columnStatistics(tableKey, column)
		ordinal := int(ordinalRaw)
		if ordinal != len(statistics.Histogram) || ordinal >= counts[1] {
			return newError(DataCorrupted, "invalid statistics histogram ordinal")
		}
		if !collationSkewed && len(statistics.Histogram) > 0 && bytes.Compare(statistics.Histogram[len(statistics.Histogram)-1].Key, value.Key) > 0 {
			return newError(DataCorrupted, "statistics histogram is out of order")
		}
		statistics.Histogram = append(statistics.Histogram, value)
	case 3:
		counts, exists := expected[groupKey]
		if !exists {
			return newError(DataCorrupted, "statistics term precedes its summary")
		}
		ordinalRaw, err := readU16(buf, pos)
		if err != nil {
			return err
		}
		rows, err := readI64(buf, pos)
		if err != nil {
			return err
		}
		termLen, err := readU16(buf, pos)
		if err != nil {
			return err
		}
		if termLen == 0 || int(termLen) > statisticsMaxValueBytes || *pos+int(termLen) > len(buf) {
			return newError(DataCorrupted, "invalid statistics term length")
		}
		term := append([]byte(nil), buf[*pos:*pos+int(termLen)]...)
		*pos += int(termLen)
		statistics := s.columnStatistics(tableKey, column)
		nonnull := statistics.AnalyzedRows - statistics.NullCount
		terms := statistics.Terms
		if terms == nil {
			return newError(DataCorrupted, "statistics term under a term-ineligible summary")
		}
		ordinal := int(ordinalRaw)
		if ordinal != len(terms.Entries) || ordinal >= counts[2] || rows < 1 || rows > nonnull {
			return newError(DataCorrupted, "invalid statistics term ordinal or row count")
		}
		for _, existing := range terms.Entries {
			if bytes.Equal(existing.Term, term) {
				return newError(DataCorrupted, "duplicate statistics term")
			}
		}
		if len(terms.Entries) > 0 {
			previous := terms.Entries[len(terms.Entries)-1]
			if rows > previous.Rows || (rows == previous.Rows && bytes.Compare(term, previous.Term) < 0) {
				return newError(DataCorrupted, "statistics terms are out of order")
			}
		}
		terms.Entries = append(terms.Entries, termStatisticsEntry{Term: term, Rows: rows})
	default:
		return newError(DataCorrupted, "unknown statistics entry subkind")
	}
	return nil
}

// validateLoadedReferences checks the catalog facts that need resolved types or span entries, which
// decodeTableEntry cannot see one entry at a time: primary-key and plain B-tree index columns are
// keyable, a GIN index covers one column whose type has an operator class, a foreign key names a
// loaded parent's PK or UNIQUE column set with same-typed columns (constraints.md §6.2), and an
// exclusion constraint names a GiST or non-unique btree index of its own table (a partial GiST
// index backs an exclusion). The engine never writes a file that
// breaks these, and the executor relies on them, so a violation is data_corrupted (storage.md §6).
// Tables are visited in name order so the reported violation is deterministic.
func validateLoadedReferences(snap *snapshot) error {
	keys := make([]string, 0, len(snap.tables))
	for k := range snap.tables {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		t := snap.tables[k]
		colTypes := snap.stores[k].colTypes
		for _, o := range t.PK {
			if !colTypes[o].keyable() {
				return newError(DataCorrupted, "primary key column of table "+t.Name+" is not keyable")
			}
		}
		for _, idx := range t.Indexes {
			if idx.Kind == indexBtree {
				for _, key := range idx.Keys {
					if key.Expr == nil && !colTypes[key.Col].keyable() {
						return newError(DataCorrupted, "index "+idx.Name+" column is not keyable")
					}
				}
			}
			if idx.Kind == indexGist {
				for _, key := range idx.Keys {
					ty := key.gistType(t.Columns)
					// A host column always decodes its bounds (u16 len ‖ bytes); whether the host
					// provides its opclass routines is a per-handle verdict (host-types.md §9).
					if !ty.IsRange() && !isGistScalarType(ty) && !(ty.hostPath() && ty.Host.Gist) {
						return newError(DataCorrupted, "GiST index "+idx.Name+" column has no operator class")
					}
				}
			}
			if idx.Kind != indexGin {
				continue
			}
			if len(idx.Keys) == 0 || len(idx.Keys) > ginMaxKeyColumns {
				return newError(DataCorrupted, fmt.Sprintf("GIN index %s has %d key columns", idx.Name, len(idx.Keys)))
			}
			hostCols := 0
			for _, key := range idx.Keys {
				ty := t.Columns[key.Col].Type
				if ty.Array == nil && ty.IsHost() && !ty.IsJsonb() {
					// A host type's own GIN opclass (v88): recorded as an opclass dependency, which
					// names the column's type; the class must be one an opclass may key.
					if !hostGistClass(hostClassOfCode[ty.Host.ClassCode]) {
						return newError(DataCorrupted, "GIN index "+idx.Name+" column has no operator class")
					}
					if hostCols >= len(idx.OpclassDeps) || !idx.OpclassDeps[hostCols].Type.equal(hostSig(ty.Host.entry)) {
						return newError(DataCorrupted, "GIN index "+idx.Name+" host column has no opclass dependency")
					}
					hostCols++
					continue
				}
				if !termEligible(colTypes[key.Col]) {
					return newError(DataCorrupted, "GIN index "+idx.Name+" column has no operator class")
				}
			}
			if hostCols != len(idx.OpclassDeps) {
				return newError(DataCorrupted, "GIN index "+idx.Name+" has an opclass dependency for no column")
			}
		}
		// v87: a whole column-only GiST index records host functions only for the host operators of the
		// exclusion it backs.
		for _, idx := range t.Indexes {
			if idx.Kind != indexGist || idx.Predicate != nil || len(idx.HostDeps) == 0 || !idx.allColumns() {
				continue
			}
			if !slices.ContainsFunc(t.Exclusions, func(ex exclusionConstraint) bool {
				return ex.Index == idx.Name && slices.ContainsFunc(ex.Elements, func(el exclusionElement) bool { return el.Op == exclHost })
			}) {
				return newError(DataCorrupted, "a non-btree index cannot have host-function dependencies")
			}
		}
		for _, fk := range t.ForeignKeys {
			parent, ok := snap.tables[fk.RefTable]
			if !ok {
				return newError(DataCorrupted, "foreign key "+fk.Name+" references a missing table")
			}
			for i, o := range fk.RefColumns {
				if o >= len(parent.Columns) {
					return newError(DataCorrupted, "invalid foreign-key referenced column ordinal")
				}
				if !fkTypesComparable(t.Columns[fk.Columns[i]].Type, parent.Columns[o].Type) {
					return newError(DataCorrupted, "foreign key "+fk.Name+" pairs columns of incomparable types")
				}
			}
			refSet := sortedUnique(fk.RefColumns)
			matches := len(parent.PK) > 0 && slices.Equal(sortedUnique(parent.PK), refSet)
			for _, ix := range parent.Indexes {
				if cols := ix.columnOrdinals(); ix.Unique && cols != nil && slices.Equal(sortedUnique(cols), refSet) {
					matches = true
				}
			}
			if !matches {
				return newError(DataCorrupted, "foreign key "+fk.Name+" does not reference a unique key")
			}
		}
		for _, ex := range t.Exclusions {
			// The backing index is a GiST index (gist.md §7) or, for EXCLUDE USING btree (v45, §7.2),
			// a NON-unique ordered index whose every operator is =.
			var backing *indexDef
			for i := range t.Indexes {
				ix := &t.Indexes[i]
				if ix.Name == ex.Index && (ix.Kind == indexGist || (ix.Kind == indexBtree && !ix.Unique)) {
					backing = ix
					break
				}
			}
			if backing == nil {
				return newError(DataCorrupted, "exclusion constraint "+ex.Name+" has no backing GiST or btree index")
			}
			// The probe pairs element i with index column i and builds its query from the operator,
			// so the two lists must agree and each operator must fit its column.
			btree := backing.Kind == indexBtree
			cols := backing.columnOrdinals()
			matches := cols != nil && len(cols) == len(ex.Elements)
			for i := 0; matches && i < len(cols); i++ {
				el := ex.Elements[i]
				_, isRange := t.Columns[el.Column].Type.RangeElement()
				colTy := t.Columns[el.Column].Type
				// v87: a host operator needs a column whose type keys its own GiST opclass, over
				// (type, type).
				ownGist := colTy.hostPath() && colTy.Host.Gist && colTy.Host.entry != nil
				fits := (el.Op == exclOverlaps && !btree && isRange) || (el.Op == exclEqual && (btree || isGistScalarType(colTy))) ||
					(el.Op == exclHost && !btree && ownGist && el.Right.equal(hostSig(colTy.Host.entry)))
				matches = el.Column == cols[i] && fits
			}
			if !matches {
				return newError(DataCorrupted, "exclusion constraint "+ex.Name+" does not match its backing GiST index")
			}
		}
	}
	return nil
}

// checkTableRowCount rejects a row count that disagrees with its tree before a table state entry is
// written or trusted. The engine maintains the count exactly, so a disagreement here means the count restored from
// the catalog did not match the leaves it described: a corrupt or misdirected page (storage.md §6).
func checkTableRowCount(rootDataPage uint32, rowCount int64) error {
	if rowCount < 0 || (rootDataPage == 0) != (rowCount == 0) {
		return newError(DataCorrupted, "table row count disagrees with its tree")
	}
	return nil
}

// tableEntryBytes builds one table's definition: its name (u16 length, then the bytes), then the
// body of its table definition entry (format.md *Table definition entry*), whose key carries the
// name. The table's roots and row count are not here: they are its table state entry's
// (catStateBody). w writes the type references (a collecting writer gathers the type directory).
func tableEntryBytes(table *catTable, pcap pageCap, sym symChainRef, w *typeDirWriter) []byte {
	var out []byte
	out = appendU16(out, uint16(len(table.Name)))
	out = append(out, table.Name...)
	out = appendU16(out, uint16(len(table.Columns)))
	for _, col := range table.Columns {
		out = appendU16(out, uint16(len(col.Name)))
		out = append(out, col.Name...)
		if col.Type.Record != nil {
			panic("an anonymous record is never stored (composite.md §1)")
		}
		if col.Domain != nil {
			out = pushDomainColumn(out, w, &col)
			continue
		}
		if col.Type.Comp != nil || col.Type.Enum != nil {
			// A composite column (v9): type_code 14, then flags, then the type name (spec/fileformat/
			// format.md). A composite DEFAULT is always an EXPRESSION default (v44, flags bit3): its
			// expr-text follows the type name. Bit2 (a constant default) is never set. An enum column
			// (v57) is the same with type_code 21 (spec/design/enum.md §4).
			code, tname := byte(14), ""
			if col.Type.Comp != nil {
				tname = col.Type.Comp.Name
			} else {
				code, tname = 21, col.Type.Enum.Name
			}
			out = append(out, code)
			var flags byte
			if col.NotNull {
				flags |= 0b10
			}
			if col.DefaultExpr != nil {
				flags |= 0b1000
			}
			// bit7 is_generated (v55): the generation expression takes the expr-text slot.
			if col.Generated != nil {
				flags |= 0b1000_1000
			}
			out = append(out, flags)
			out = appendU16(out, uint16(len(tname)))
			out = append(out, tname...)
			if de := col.exprTextSlot(); de != nil {
				out = appendU16(out, uint16(len(de.ExprText)))
				out = append(out, de.ExprText...)
			}
			out = pushGeneratedFlags(out, w, &col)
			continue
		}
		if col.Type.Array != nil {
			// An array column (v10): type_code 15, flags, then the element type reference
			// (spec/design/array.md §3). A DEFAULT is always an expression default (v92, flags bit3).
			out = append(out, 15)
			var flags byte
			if col.NotNull {
				flags |= 0b10
			}
			if col.DefaultExpr != nil {
				flags |= 0b1000
			}
			// bit6 has_collation (v36) — a text[] column with a non-C effective collation; the name
			// follows the element reference (spec/design/array.md §3).
			if col.Collation != "" {
				flags |= 0b100_0000
			}
			// bit7 is_generated + bit3 (v55): the generation expression text follows the element
			// reference, before the collation name. bit0 generated_virtual (v62).
			if col.Generated != nil {
				flags |= 0b1000_1000
				if col.GeneratedVirtual {
					flags |= 0b1
				}
			}
			out = append(out, flags)
			out = pushArrayElementType(out, w, *col.Type.Array, columnTypmod(&col))
			out = pushExprText(out, &col)
			out = pushGeneratedFlags(out, w, &col)
			if col.Collation != "" {
				out = appendU16(out, uint16(len(col.Collation)))
				out = append(out, col.Collation...)
			}
			continue
		}
		if col.Type.Range != nil {
			// A range column (v16): type_code 17, flags, then the element type reference (spec/design/
			// ranges.md §3). A DEFAULT is always an expression default (v92, flags bit3).
			out = append(out, 17)
			var flags byte
			if col.NotNull {
				flags |= 0b10
			}
			if col.DefaultExpr != nil {
				flags |= 0b1000
			}
			// bit7 is_generated + bit3 (v55): the generation expression text follows the element
			// reference. bit0 generated_virtual (v62).
			if col.Generated != nil {
				flags |= 0b1000_1000
				if col.GeneratedVirtual {
					flags |= 0b1
				}
			}
			out = append(out, flags)
			out = pushRangeElementType(out, w, *col.Type.Range)
			out = pushExprText(out, &col)
			out = pushGeneratedFlags(out, w, &col)
			continue
		}
		// A scalar column (v74): code 26, flags, then the rest of its type reference — u16 directory
		// index ‖ i32 typmod (format.md *Type reference*) — for a preloaded and a host type alike.
		ref := w.typeRef(nil, col.Type, typmod{Decimal: col.Decimal, VarcharLen: col.VarcharLen, Temporal: col.Temporal})
		out = append(out, ref[0])
		// bit0 (primary_key through v4) is RETIRED in v5 — the pk ordinal list below is
		// the single authority; the bit is reserved, written 0 (spec/fileformat/format.md).
		var flags byte
		if col.NotNull {
			flags |= 0b10
		}
		if col.Default != nil {
			flags |= 0b100
		}
		if col.DefaultExpr != nil {
			// bit3 default_is_expr (v8) — mutually exclusive with bit2 (a column has at most
			// one of a constant or an expression default — spec/fileformat/format.md).
			flags |= 0b1000
		}
		// bit4 is_identity + bit5 identity_always (v15) — an IDENTITY column also carries not_null
		// (bit1) + the nextval expression default (bit3) — spec/design/sequences.md §13.
		if col.Identity != nil {
			flags |= 0b1_0000
			if *col.Identity == identityAlways {
				flags |= 0b10_0000
			}
		}
		// bit6 has_collation (v17) — a text column with a non-C effective collation
		// (spec/design/collation.md §5); the name is appended after the default.
		if col.Collation != "" {
			flags |= 0b100_0000
		}
		// bit7 is_generated (v55) — a stored generated column, always with bit3: its generation
		// expression takes the expr-text slot (generated-columns.md §9). bit0 generated_virtual (v62)
		// — a virtual generated column, only with bit7.
		if col.Generated != nil {
			flags |= 0b1000_1000
			if col.GeneratedVirtual {
				flags |= 0b1
			}
		}
		out = append(out, flags)
		out = append(out, ref[1:]...)
		// A column with a constant DEFAULT (flags bit2) appends its pre-evaluated default value
		// via the same value codec rows use — AFTER the type reference, presence-gated, so a column
		// without a default is byte-unchanged (spec/fileformat/format.md). A DEFAULT NULL is one
		// 0x01. An EXPRESSION default (flags bit3, v8) instead appends its expr-text (u16 length
		// + UTF-8) there, the same token rendering a CHECK uses — bit2/bit3 are exclusive.
		if col.Default != nil {
			if col.Type.hostPath() && !col.Type.Host.preloaded() {
				// A host column's default is in its use's class codec (host-types.md §8).
				out = append(out, encodeScalar(hostClassCarrier(hostClassOfCode[col.Type.Host.ClassCode]), *col.Default)...)
			} else {
				out = append(out, encodeScalar(col.Type.ScalarTy(), *col.Default)...)
			}
		} else if de := col.exprTextSlot(); de != nil {
			out = appendU16(out, uint16(len(de.ExprText)))
			out = append(out, de.ExprText...)
		}
		out = pushGeneratedFlags(out, w, &col)
		// The effective collation name (v17, flags bit6) — last in the per-column entry, so a
		// non-collated column is byte-unchanged (spec/design/collation.md §5).
		if col.Collation != "" {
			out = appendU16(out, uint16(len(col.Collation)))
			out = append(out, col.Collation...)
		}
	}
	// The primary key (v5): count, then the member column ordinals in KEY order
	// (constraints.md §3 — the list persists an order independent of declaration order).
	out = appendU16(out, uint16(len(table.PK)))
	for _, i := range table.PK {
		out = appendU16(out, uint16(i))
	}
	// CHECK constraints (v4): count, then (name, expression text) per check, in the
	// catalog's evaluation order — the text is written back VERBATIM, so the bytes are
	// stable across create → commit → load → commit (spec/fileformat/format.md
	// "Check-expression text").
	out = appendU16(out, uint16(len(table.Checks)))
	for _, check := range table.Checks {
		out = appendU16(out, uint16(len(check.Name)))
		out = append(out, check.Name...)
		out = appendU16(out, uint16(len(check.ExprText)))
		out = append(out, check.ExprText...)
		// v35: check_flags (bit0 has_host_deps — extensibility.md §7.1.3), then the dependency list.
		if len(check.HostDeps) > 0 {
			out = append(out, 1)
			out = appendHostDeps(out, w, check.HostDeps)
		} else {
			out = append(out, 0)
		}
	}
	// Secondary indexes (v5): count, then per index the name, key-column ordinals
	// (index-key order, duplicates allowed), the v6 flags byte (bit0 unique —
	// spec/design/indexes.md §8), and its tree's root page — in the catalog's ascending
	// name byte order (spec/design/indexes.md §6).
	out = appendU16(out, uint16(len(table.Indexes)))
	for _, idx := range table.Indexes {
		out = appendU16(out, uint16(len(idx.Name)))
		out = append(out, idx.Name...)
		out = appendU16(out, uint16(len(idx.Keys)))
		// Each key element is a column ordinal (u16, < col_count so never 0xFFFF) OR, for an
		// EXPRESSION key (v26 — indexes.md §6), the 0xFFFF sentinel + a u16 length + the canonical
		// UTF-8 text (the Check-expression text form).
		for _, k := range idx.Keys {
			if k.Expr != nil {
				out = appendU16(out, 0xFFFF)
				out = appendU16(out, uint16(len(k.Expr.ExprText)))
				out = append(out, k.Expr.ExprText...)
			} else {
				out = appendU16(out, uint16(k.Col))
			}
		}
		// index_flags: bit0 unique (v6), bit1 has_predicate (v27 — a partial index, indexes.md §9),
		// bit2 has_host_deps (v31 — a host-function index dependency, extensibility.md §8.1).
		var iflags byte
		if idx.Unique {
			iflags |= 1
		}
		if idx.Predicate != nil {
			iflags |= 2
		}
		if len(idx.HostDeps) > 0 {
			iflags |= 4
		}
		if !idx.TimezoneDeps.empty() {
			iflags |= 8
		}
		if len(idx.Orders) > 0 {
			iflags |= 16
		}
		if idx.Constraint {
			iflags |= 32
		}
		if len(idx.OpclassDeps) > 0 {
			iflags |= 64
		}
		out = append(out, iflags)
		out = append(out, byte(idx.Kind))
		// v90: one type per GiST expression, after the kind and before the predicate.
		if idx.Kind == indexGist {
			for _, key := range idx.Keys {
				if key.Expr == nil {
					continue
				}
				ty := key.Expr.GistType
				if elem, ok := ty.RangeElement(); ok {
					out = pushRangeElementType(append(out, 17), w, elem)
				} else {
					out = w.typeRef(out, *ty, typmod{})
				}
			}
		}
		if idx.Predicate != nil {
			out = appendU16(out, uint16(len(idx.Predicate.ExprText)))
			out = append(out, idx.Predicate.ExprText...)
		}
		// v31: the host-function dependency list (extensibility.md §8.1) after the predicate — only when
		// bit2 is set. Already sorted by (name, arg-type codes) at CREATE INDEX (a stable order, §8).
		if len(idx.HostDeps) > 0 {
			out = appendHostDeps(out, w, idx.HostDeps)
		}
		if !idx.TimezoneDeps.empty() {
			dynamic := byte(0)
			if idx.TimezoneDeps.Dynamic {
				dynamic = 1
			}
			out = append(out, dynamic)
			out = appendU16(out, uint16(len(idx.TimezoneDeps.Zones)))
			for _, dep := range idx.TimezoneDeps.Zones {
				out = appendString(out, dep.Name)
				out = appendString(out, dep.Version)
				out = appendU32(out, dep.Checksum)
			}
		}
		// v46: the per-element key options (bit0 desc, bit1 nulls_first — indexes.md §11), one byte
		// per key element after every other optional section — only when bit4 is set (some element is
		// not the default ASC NULLS LAST).
		for _, o := range idx.Orders {
			out = append(out, o.toByte())
		}
		// v86: a GiST index's host opclass dependencies (builtin-registration.md §7 step 7c), last —
		// only when bit6 is set.
		if len(idx.OpclassDeps) > 0 {
			out = appendU16(out, uint16(len(idx.OpclassDeps)))
			for _, dep := range idx.OpclassDeps {
				out = w.sigRef(out, dep.Type)
				out = appendString(out, dep.Opclass)
				out = appendString(out, dep.ComponentID)
				out = appendU32(out, dep.Version)
			}
		}
	}
	// Foreign keys (v11): count, then per FK the name, the local-column ordinals (into THIS
	// table, list order), the referenced table name, the referenced-column ordinals (into the
	// PARENT, list order), and the v30 actions byte (bits 0-2 on_delete, bits 3-5 on_update; v40 bit 6
	// MATCH FULL) — in the catalog's ascending name byte order (spec/design/constraints.md §6.9). An FK owns no
	// B-tree (no root page).
	out = appendU16(out, uint16(len(table.ForeignKeys)))
	for _, fk := range table.ForeignKeys {
		out = appendU16(out, uint16(len(fk.Name)))
		out = append(out, fk.Name...)
		out = appendU16(out, uint16(len(fk.Columns)))
		for _, c := range fk.Columns {
			out = appendU16(out, uint16(c))
		}
		out = appendU16(out, uint16(len(fk.RefTable)))
		out = append(out, fk.RefTable...)
		out = appendU16(out, uint16(len(fk.RefColumns)))
		for _, c := range fk.RefColumns {
			out = appendU16(out, uint16(c))
		}
		actions := fkActionCode(fk.OnDelete) | (fkActionCode(fk.OnUpdate) << 3)
		if fk.MatchFull {
			actions |= 1 << 6 // v40: MATCH FULL (constraints.md §6.3)
		}
		out = append(out, actions)
	}
	// EXCLUDE constraints (v21): count, then per exclusion the name, the backing GiST index name, and
	// the (column ordinal u16, operator strategy u8) element vector (&& = 0, = 1), in ascending
	// name byte order (spec/design/gist.md §7/§8). The backing index is stored like any GiST
	// index (in the index list above); this entry layers the operator vector the probe needs.
	out = appendU16(out, uint16(len(table.Exclusions)))
	for _, ex := range table.Exclusions {
		out = appendU16(out, uint16(len(ex.Name)))
		out = append(out, ex.Name...)
		out = appendU16(out, uint16(len(ex.Index)))
		out = append(out, ex.Index...)
		out = appendU16(out, uint16(len(ex.Elements)))
		for _, el := range ex.Elements {
			out = appendU16(out, uint16(el.Column))
			out = append(out, exclusionOpCode(el.Op))
			if el.Op == exclHost {
				// v87: a host operator's symbol and right operand type (builtin-registration.md §7
				// step 7d).
				out = appendString(out, el.Symbol)
				out = w.sigRef(out, el.Right)
			}
		}
	}
	if leafSymCol {
		// PROTOTYPE (leaf_sym.go): the table's symbol-table chain, a pointer and its payload length.
		out = sym.first.appendTo(out, pcap)
		out = appendU32(out, sym.length)
	}
	return out
}

// exclusionOpCode is the 1-byte on-disk code for an EXCLUDE element operator (format.md): && = 0,
// = 1, a host opclass's operator = 2 (v87).
func exclusionOpCode(op exclusionOp) byte {
	switch op {
	case exclEqual:
		return 1
	case exclHost:
		return 2
	}
	return 0
}

// exclusionOpFromCode decodes an EXCLUDE element operator code; an unsupported code in an
// otherwise-valid file is XX001 (reserved for future GiST exclusion operators).
func exclusionOpFromCode(c byte) (exclusionOp, error) {
	switch c {
	case 0:
		return exclOverlaps, nil
	case 1:
		return exclEqual, nil
	case 2:
		return exclHost, nil
	default:
		return 0, newError(DataCorrupted, "unsupported exclusion-constraint operator code")
	}
}

// fkActionCode is the v30 three-bit on-disk referential-action code.
func fkActionCode(a fkAction) byte {
	switch a {
	case fkRestrict:
		return 1
	case fkCascade:
		return 2
	case fkSetNull:
		return 3
	case fkSetDefault:
		return 4
	default:
		return 0
	}
}

// fkActionFromCode decodes a v30 three-bit code; reserved codes are XX001.
func fkActionFromCode(c byte) (fkAction, error) {
	switch c {
	case 0:
		return fkNoAction, nil
	case 1:
		return fkRestrict, nil
	case 2:
		return fkCascade, nil
	case 3:
		return fkSetNull, nil
	case 4:
		return fkSetDefault, nil
	default:
		return 0, newError(DataCorrupted, "unsupported foreign-key action code")
	}
}

// checkCatalogTextLengths refuses a catalog that stores an expression text — a column DEFAULT, a
// CHECK, an expression index key, a partial-index predicate — longer than 65535 bytes: each has a u16
// length (format.md *Catalog*), so a longer one cannot be written. 0A000, before any page is
// (views.md §3; a catalog entry itself may span pages since v48).
func checkCatalogTextLengths(s *snapshot) error {
	tooLong := func(t string) bool { return len(t) > 0xFFFF }
	for _, table := range s.tablesSorted() {
		long := false
		for _, c := range table.Columns {
			if c.DefaultExpr != nil && tooLong(c.DefaultExpr.ExprText) {
				long = true
			}
			if c.Generated != nil && tooLong(c.Generated.ExprText) {
				long = true
			}
		}
		for _, c := range table.Checks {
			if tooLong(c.ExprText) {
				long = true
			}
		}
		for _, ix := range table.Indexes {
			for _, k := range ix.Keys {
				if k.Expr != nil && tooLong(k.Expr.ExprText) {
					long = true
				}
			}
			if ix.Predicate != nil && tooLong(ix.Predicate.ExprText) {
				long = true
			}
		}
		if long {
			return newError(FeatureNotSupported, fmt.Sprintf("a stored expression of table %s is longer than 65535 bytes", table.Name))
		}
	}
	return nil
}

// metaPage encodes a dependency-free checkpoint meta. Incremental commits add
// their v33 manifest fields and inline entries, then reseal the full-page CRC.
//
// In pcap's encrypted layout (encrypted.md §6) the meta also carries the suite and its reserve at
// offsets 6/7 and the tags of the catalog root and the free-list head at 64 and 80; the commit seals
// it (pageCodec.sealMeta) when it writes the slot.
func metaPage(pcap pageCap, pageSize uint32, txid uint64, root pageRef, pageCount uint32, freeList pageRef, livePages uint32) []byte {
	p := make([]byte, pageSize)
	copy(p[0:4], magic[:])
	binary.BigEndian.PutUint16(p[4:], formatVersion)
	if pcap.encrypted() {
		p[6] = suiteXAES
		p[7] = cryptoReserve
		copy(p[64:80], root.tag[:])
		copy(p[80:96], freeList.tag[:])
	}
	binary.BigEndian.PutUint32(p[8:], pageSize)
	binary.BigEndian.PutUint64(p[12:], txid)
	binary.BigEndian.PutUint32(p[20:], root.page)
	binary.BigEndian.PutUint32(p[24:], pageCount)
	binary.BigEndian.PutUint32(p[28:], freeList.page) // v25: the persisted free-list head (0 = empty)
	binary.BigEndian.PutUint32(p[56:], livePages)     // v34: the exact live page count (memory.md §8.7)
	binary.BigEndian.PutUint32(p[32:], metaCRC(p))
	return p
}

// makePage is a catalog/B-tree page's full pageSize bytes (header + payload, zero-padded). ToImage
// copies it into the image; an incremental commit pwrites it directly (file.go). Single-sources the
// page byte layout.
func makePage[S ~string | ~[]byte](ps int, pageType byte, itemCount, nextPage uint32, payload S) []byte {
	return makeStampedPage(ps, pageType, itemCount, nextPage, payload, 0)
}

// makeStampedPage is makePage carrying a txid16 stamp at header offset 2 (page_stamp.go), written
// before the checksum so the page's own CRC-32 covers it.
func makeStampedPage[S ~string | ~[]byte](ps int, pageType byte, itemCount, nextPage uint32, payload S, stamp uint16) []byte {
	p := make([]byte, ps)
	p[0] = pageType
	binary.BigEndian.PutUint16(p[2:], stamp)
	binary.BigEndian.PutUint32(p[4:], itemCount)
	binary.BigEndian.PutUint32(p[8:], nextPage)
	copy(p[pageHeader:], payload)
	// The per-page checksum (v7) is computed last, over every byte but its own field at [12,16).
	binary.BigEndian.PutUint32(p[12:], pageCRC(p))
	return p
}

// meta holds a validated meta slot's salient fields.
type meta struct {
	// suite is the meta's suite byte (offset 6): 0 plaintext, suiteXAES encrypted (encrypted.md §6).
	suite    byte
	txid     uint64
	rootPage uint32
	// rootTag and freeListTag are the catalog root's and the free-list head's tags (encrypted.md §6;
	// zero in plaintext).
	rootTag     pageTag
	freeListTag pageTag
	// pageCount is the on-disk page high-water — the next free page an incremental commit appends at
	// (P6.1 part B).
	pageCount uint32
	// freeListHead is the persisted free-list head (v25 — meta offset 28): the first page_type 7 page,
	// or 0 for an empty free-list. Open follows this chain instead of reconstructing the free-list.
	freeListHead uint32
	// livePages is the exact live page count (v34 — meta offset 56, spec/design/memory.md §8.7).
	livePages     uint32
	manifestHead  uint32
	dirtyCount    uint32
	manifestPages uint32
	manifestCRC   uint64
	// remap is the meta's remap list (format.md *Remap list*); nil when it carries none.
	remap *remapState
}

// parseMeta validates a standalone meta block; ok=false if it is not a valid meta. Shared by readMeta
// (whole image) and the demand-paged loader (which reads meta slots 0/1 as individual blocks).
func parseMeta(m []byte) (meta, bool) {
	if len(m) < 64 || !pageSizeValid(len(m)) || binary.BigEndian.Uint32(m[8:12]) != uint32(len(m)) {
		return meta{}, false
	}
	if !bytes.Equal(m[0:4], magic[:]) {
		return meta{}, false
	}
	if binary.BigEndian.Uint16(m[4:6]) != formatVersion {
		return meta{}, false
	}
	// Offsets 6/7: the encryption suite and its reserve (encrypted.md §6) — 0, 0 in plaintext.
	var suite byte
	switch {
	case m[6] == 0 && m[7] == 0:
	case m[6] == suiteXAES && int(m[7]) == cryptoReserve && len(m) >= minEncryptedPageSize:
		suite = suiteXAES
	default:
		return meta{}, false
	}
	if metaCRC(m) != binary.BigEndian.Uint32(m[32:36]) {
		return meta{}, false
	}
	pcap := capOf(uint32(len(m)), suite != 0)
	first := pcap.firstBody()
	pageCount := binary.BigEndian.Uint32(m[24:28])
	root := binary.BigEndian.Uint32(m[20:24])
	if pageCount <= first || root < first || root >= pageCount {
		return meta{}, false
	}
	head := binary.BigEndian.Uint32(m[36:40])
	count := binary.BigEndian.Uint32(m[40:44])
	esize := manifestEntrySize
	pages := binary.BigEndian.Uint32(m[44:48])
	chainCRC := binary.BigEndian.Uint64(m[48:56])
	body := pageCount - first
	if count > body || pages > body || uint64(count)+uint64(pages) > uint64(body) ||
		(head == 0) != (pages == 0) || (head != 0 && (head < first || head >= pageCount)) ||
		(pages == 0 && chainCRC != 0) || (count == 0 && pages != 0) {
		return meta{}, false
	}
	lo, hi := manifestInlineAreaOf(m, pcap)
	inline := min(int(count), (hi-lo)/esize)
	// Offset 60 is remap_entries (format.md *Remap list*), validated with the slot.
	remap, ok := decodeRemap(m, first, pageCount)
	if !ok {
		return meta{}, false
	}
	if !zeroBytes(m[lo+esize*inline:hi]) || uint64(count) > uint64(inline)+uint64(pages)*uint64(manifestOverflowCapacity(len(m))) {
		return meta{}, false
	}
	// v25: offset 28 is the free-list head — 0 (empty) or a real body page in [first, page_count).
	freeListHead := binary.BigEndian.Uint32(m[28:32])
	if freeListHead != 0 && (freeListHead < first || freeListHead >= pageCount) {
		return meta{}, false
	}
	// Bytes 60–63 are reserved zero (format.md *Meta page*) unless the deferred-interior layout gives
	// them to remap_entries; decodeRemap enforced either above. Slot selection validates the reserved
	// fields: all four implementations must agree, or they recover different generations from one
	// damaged file.
	// v34: the live pages are a subset of the body pages.
	livePages := binary.BigEndian.Uint32(m[56:60])
	if livePages > body {
		return meta{}, false
	}
	var rootTag, freeListTag pageTag
	if suite != 0 {
		copy(rootTag[:], m[64:80])
		copy(freeListTag[:], m[80:96])
	}
	if freeListHead == 0 && freeListTag != noTag {
		return meta{}, false
	}
	return meta{
		suite:         suite,
		rootTag:       rootTag,
		freeListTag:   freeListTag,
		txid:          binary.BigEndian.Uint64(m[12:20]),
		rootPage:      binary.BigEndian.Uint32(m[20:24]),
		pageCount:     pageCount,
		freeListHead:  freeListHead,
		livePages:     livePages,
		manifestHead:  head,
		dirtyCount:    count,
		manifestPages: pages,
		manifestCRC:   chainCRC,
		remap:         remap,
	}, true
}

// readMeta validates one meta slot of a whole image; ok=false if it is not a valid meta.
func readMeta(image []byte, ps, slot int) (meta, bool) {
	off := slot * ps
	if off+ps > len(image) {
		return meta{}, false
	}
	return parseMeta(image[off : off+ps])
}

// selectMeta picks the valid slot with the highest txid (tie → slot 0); the lone
// valid slot on a torn write; error if neither is valid (format.md).
func selectMeta(image []byte, ps int) (meta, error) {
	if !pageSizeValid(ps) {
		return meta{}, newError(DataCorrupted, "invalid page size")
	}
	p := &pager{store: newMemoryBlockStore(image), pageSize: uint32(ps), allocatedPages: uint32(len(image) / ps)}
	return p.selectValidatedMeta()
}

// page is a parsed page: header fields + a borrowed payload slice.
type page struct {
	pageType byte
	// flags is header byte 1: on a catalog page, bit0 continued (v48); 0 elsewhere.
	flags     byte
	itemCount uint32
	nextPage  uint32
	payload   []byte
}

// parsePage parses one standalone page block (header + payload). The single-block reader the
// demand-paged loader and fault path use (a page read through the pager is exactly one block);
// readPage slices it out of a whole image.
func parsePage(block []byte) (page, error) {
	if len(block) < pageHeader {
		return page{}, newError(DataCorrupted, "page shorter than its header")
	}
	// Verify the per-page checksum (v7) before trusting any header field — a mismatch is silent
	// at-rest corruption (format.md *Page header*; storage.md §6).
	if pageCRC(block) != binary.BigEndian.Uint32(block[12:16]) {
		return page{}, newError(DataCorrupted, "page checksum mismatch (corrupted page)")
	}
	if block[1] != 0 {
		// page_flags is reserved on every page type (format.md *Page header*, v56).
		return page{}, newError(DataCorrupted, "reserved page flags set")
	}
	return page{
		pageType:  block[0],
		flags:     block[1],
		itemCount: binary.BigEndian.Uint32(block[4:8]),
		nextPage:  binary.BigEndian.Uint32(block[8:12]),
		payload:   block[pageHeader:],
	}, nil
}

func readPage(image []byte, ps int, index uint32) (page, error) {
	off := int(index) * ps
	if off+ps > len(image) {
		return page{}, newError(DataCorrupted, "page index out of range")
	}
	return parsePage(image[off : off+ps])
}

// pageBlock returns one page's full block, copied out of a whole image — the overflow-chain fetch for
// the in-memory load path (readTree, large-values.md §12).
func pageBlock(image []byte, ps int, index uint32) ([]byte, error) {
	off := int(index) * ps
	if off+ps > len(image) {
		return nil, newError(DataCorrupted, "page index out of range")
	}
	out := make([]byte, ps)
	copy(out, image[off:off+ps])
	return out, nil
}

// paxLeaf is a validated PAX (column-major) leaf's page-backed directories + spans (format.md v24
// "Leaf node"). keyEnd and each variable region's ends remain zero-copy views into the page payload.
// paxRegion is one leaf column region's parsed shape (v24 — format.md "Leaf node"),
// class-dependent: a fixed-width region is a null bitmap + dense untagged slots; a variable region
// is an end-offset value directory + tagged codec bytes (NULL = a zero-length span).
type paxRegion struct {
	// Keep only one slice for mutually exclusive encodings. A variable region's
	// packed bytes are its end-offset directory (including dictionaries). For
	// fixed regions they are either FOR offsets or a bool value bitmap.
	packed []byte
	body   []byte         // dense slots, or the variable-length value blob
	bitmap []byte         // fixed: null bitmap (MSB-first, set = NULL)
	codes  []byte         // dictionary only: entry number for each row
	exc    *paxExceptions // kind 6 only: exception rows, bodies and search mask
	lazy   *lazyRegion    // symbol or typed-array region rebuilt on first use

	width   int    // fixed slot width, or zero for a variable region
	forBase uint64 // FOR value i is forBase + offset i
	// Cache UTF-8 validation only on immutable variable regions. Access
	// atomically after publication (leaf_text.go). Zero disables caching.
	textState uint32
	// Region extents and elided column positions fit the page's u16 offsets.
	stored uint16 // encoded region size when different from the plain size
	keyAt  uint16 // elided: read width bytes here in the reconstructed key
	forBW  uint8  // 0, 1, 2 or 4 bytes per offset
	elided bool
	isFOR  bool
	isBits bool // value i is bit i of packed, MSB-first
}

// variable returns a variable region's end-offset directory, its body, and the directory entry width.
func (l *paxLeaf) variable(r *paxRegion) (ends, body []byte, dw int, err error) {
	if r.lazy != nil {
		m := r.lazy.plain()
		return m.ends, m.body, 4, m.err
	}
	return r.packed, r.body, l.dw, nil
}

type paxLeaf struct {
	keyBlob []byte // the key bytes in the retained page payload (suffixes, under keyPrefix)
	keyEnd  []byte // zero-copy N×u32 big-endian end-offset directory in the retained page
	regions []paxRegion
	// dw is the byte width of a directory entry: 4, or 2 in the narrow layout (leaf_narrow.go).
	dw int
	// keyLen, when nonzero, is the one length of every key: the page has no key directory.
	keyLen int
	// keyPrefix, when set, is the prefix every key shares: keyBlob and keyEnd hold the keys without
	// it. Keys are compared prefix-aware (compareKey, searchPrefixed); a full key is built only as a
	// transient for the row that needs it (key, keysRange), never kept by the leaf.
	keyPrefix []byte
	n         int
	// keyStored is the bytes the page spends on keys, layout byte included: key length, prefix,
	// directory and blob.
	keyStored int
	// payload is the page payload the views above are slices of (leaf_lazy.go).
	payload []byte
	// end is the payload's content length, colStart[K]: the bytes past it are the page's unused tail.
	end int
}

// paxDirEnd reads entry i from a directory that parsePaxLeaf already validated in full. Keeping
// directories as page views removes their per-leaf integer-array allocations while retaining O(1)
// access to keys and variable-width values.
func paxDirEnd(directory []byte, i, dw int) uint32 {
	if dw == 2 {
		at := i * 2
		_ = directory[at+1]
		return uint32(directory[at])<<8 | uint32(directory[at+1])
	}
	at := i * 4
	_ = directory[at+3] // one bounds check for the four direct byte reads below
	return uint32(directory[at])<<24 |
		uint32(directory[at+1])<<16 |
		uint32(directory[at+2])<<8 |
		uint32(directory[at+3])
}

// Check the extent once, then validate every offset directly in the
// page. Equal adjacent offsets denote an empty span.
func paxDirectory(payload []byte, pos *int, count, minSpan int, unordered string) (int, error) {
	if count < 0 || count > len(payload)/2 {
		return 0, newError(DataCorrupted, "unexpected end of page data")
	}
	dir, err := take(payload, pos, 2*count)
	if err != nil {
		return 0, err
	}
	var prev uint16
	for len(dir) >= 2 {
		end := binary.BigEndian.Uint16(dir)
		if int(end)-int(prev) < minSpan {
			if end < prev {
				return 0, newError(DataCorrupted, unordered)
			}
			return 0, newError(DataCorrupted, "PAX leaf key too short for its key column")
		}
		prev = end
		dir = dir[2:]
	}
	return int(prev), nil
}

// parsePaxLeaf decodes a v24 PAX leaf payload's directories into key spans and per-column regions
// (format.md "Leaf node"). Column regions are validated to be contiguous, in order, within the
// payload, and matching their class shape; a malformed directory, a set region flags bit, or a
// region whose extent disagrees with its class shape is data_corrupted. Because the page body is
// zero-padded to the page size, the authoritative content end is colStart[K], not len(payload).
func parsePaxLeaf(payload []byte, n int, colTypes []colType) (*paxLeaf, error) {
	return parsePaxLeafBlock(payload, n, colTypes, sharedLeafBlock, nil)
}

type leafBacking uint8

const (
	sharedLeafBlock leafBacking = iota // retained by the store
	ownedLeafBlock                     // a fresh, independent read
	windowLeafBlock                    // detach before publishing the node
	foldLeafBlock                      // no publication, immediate scalar fold only
)

// A private fold reuses one set of views. Neither the node nor its
// descriptors ever enter the pool or a single-flight result.
type foldLeafScratch struct {
	node       pnode
	packed     packedLeaf
	dirs       paxLeaf
	regions    []paxRegion
	exceptions []paxExceptions
}

// A cursor scans a single immutable set of columns. Compute layout facts
// on its first miss. Never cache validation results between pages.
type scanLeafLayout struct {
	scratch *foldLeafScratch
	columns []paxColumn
	keyNeed int // minimum length of every key, including any shared prefix
}

type paxColumn struct {
	width                     int
	fixed, canFOR, bits, dict bool
}

func paxColumnFor(ty colType) paxColumn {
	w, fixed := fixedValueWidth(ty)
	return paxColumn{width: w, fixed: fixed, canFOR: forEligible(ty), bits: bitEligible(ty), dict: stringPayload(ty)}
}

func parsePaxLeafBlock(payload []byte, n int, colTypes []colType, backing leafBacking, layout *scanLeafLayout) (*paxLeaf, error) {
	k := len(colTypes)
	if layout != nil && layout.columns == nil {
		layout.columns = make([]paxColumn, k)
		for c, ty := range colTypes {
			layout.columns[c] = paxColumnFor(ty)
			if ty.keyAt != 0 {
				layout.keyNeed = max(layout.keyNeed, int(ty.keyAt)-1+layout.columns[c].width)
			}
		}
	}
	pos := 0
	// The leaf flags byte (format.md "Leaf node"): fixed key length, shared key prefix.
	const dw = 2
	keyLen := 0
	var keyPrefix []byte
	lflags, err := readU8(payload, &pos)
	if err != nil {
		return nil, err
	}
	if lflags&^(leafFlagFixedKey|leafFlagPrefix) != 0 {
		return nil, newError(DataCorrupted, "PAX leaf flags has a reserved bit set")
	}
	if lflags&leafFlagFixedKey != 0 {
		kl, err := readU16(payload, &pos)
		if err != nil {
			return nil, err
		}
		if kl == 0 {
			return nil, newError(DataCorrupted, "PAX leaf fixed key length is zero")
		}
		keyLen = int(kl)
	}
	if lflags&leafFlagPrefix != 0 {
		pl, err := readU16(payload, &pos)
		if err != nil {
			return nil, err
		}
		if pl == 0 || pos+int(pl) > len(payload) || (keyLen > 0 && int(pl) >= keyLen) {
			return nil, newError(DataCorrupted, "PAX leaf key prefix length is invalid")
		}
		keyPrefix = payload[pos : pos+int(pl)]
		pos += int(pl)
	}
	sufLen := keyLen - len(keyPrefix) // the stored length of each key, when fixed
	keyDir := pos
	prev := 0
	if keyLen > 0 {
		// Bound the product before multiplying a stored row count on 32-bit hosts.
		if n < 0 || n > (len(payload)-pos)/sufLen {
			return nil, newError(DataCorrupted, "PAX leaf key blob overruns page")
		}
		prev = n * sufLen
	} else {
		// Check all elided key slots in the existing offset walk.
		need := 0
		if layout != nil {
			need = layout.keyNeed
		} else {
			for c := range colTypes {
				if at := colTypes[c].keyAt; at != 0 {
					w, _ := fixedValueWidth(colTypes[c])
					need = max(need, int(at)-1+w)
				}
			}
		}
		prev, err = paxDirectory(payload, &pos, n, max(0, need-len(keyPrefix)), "PAX leaf key directory not ascending")
		if err != nil {
			return nil, err
		}
	}
	keyBlob := pos
	if keyBlob+prev > len(payload) {
		return nil, newError(DataCorrupted, "PAX leaf key blob overruns page")
	}
	pos = keyBlob + prev
	keyStored := pos
	colDir := pos
	colRegions := colDir + (k+1)*dw
	colPos := colDir
	start16, err := readU16(payload, &colPos)
	if err != nil {
		return nil, err
	}
	if int(start16) != colRegions {
		return nil, newError(DataCorrupted, "PAX leaf column directory start mismatch")
	}
	// Decide on backing before building any column views. A read-ahead
	// window always detaches. A private block detaches only for a useful
	// saving. The whole page was checksummed before trusting any offset.
	if colRegions > len(payload) {
		return nil, newError(DataCorrupted, "PAX leaf column directory overruns page")
	}
	if backing == windowLeafBlock || backing == ownedLeafBlock {
		used := int(binary.BigEndian.Uint16(payload[colRegions-dw:]))
		if used < colRegions || used > len(payload) {
			return nil, newError(DataCorrupted, "PAX leaf column region out of range")
		}
		if backing == windowLeafBlock || heapAllocSize(used) <= heapAllocSize(cap(payload)+pageHeader)*7/8 {
			buf := make([]byte, used)
			copy(buf, payload)
			payload = buf
			if keyPrefix != nil {
				keyPrefix = payload[keyDir-len(keyPrefix) : keyDir]
			}
		}
	}
	keyEnd := payload[keyDir:keyBlob]
	keyBytes := payload[keyBlob:colDir]
	var scratch *foldLeafScratch
	var regions []paxRegion
	if backing == foldLeafBlock {
		if layout.scratch == nil {
			layout.scratch = &foldLeafScratch{regions: make([]paxRegion, k)}
		}
		scratch = layout.scratch
		clear(scratch.exceptions) // release any previous private block
		regions = scratch.regions // Each validated region overwrites its whole slot.
	} else {
		regions = make([]paxRegion, k)
	}
	start := int(start16)
	for c := range colTypes {
		end16, err := readU16(payload, &colPos)
		if err != nil {
			return nil, err
		}
		end := int(end16)
		if start > end || end > len(payload) {
			return nil, newError(DataCorrupted, "PAX leaf column region out of range")
		}
		var column paxColumn
		if layout != nil {
			column = layout.columns[c]
		} else {
			column = paxColumnFor(colTypes[c])
		}
		w, fixed := column.width, column.fixed
		if at := colTypes[c].keyAt; at != 0 {
			if start != end {
				return nil, newError(DataCorrupted, "PAX leaf key column has a stored region")
			}
			if keyLen > 0 && int(at)-1+w > keyLen {
				return nil, newError(DataCorrupted, "PAX leaf key too short for its key column")
			}
			regions[c] = paxRegion{width: w, elided: true, keyAt: at - 1}
			continue
		}
		if start == end {
			return nil, newError(DataCorrupted, "PAX leaf column region is empty")
		}
		p := start
		flags, err := readU8(payload, &p)
		if err != nil {
			return nil, err
		}
		if flags == regionBits && column.bits {
			// A bool column as bits (leaf_bits.go), read in place.
			r, err := parseBits(payload, p, end, n)
			if err != nil {
				return nil, err
			}
			r.stored = uint16(end - start)
			regions[c] = r
			start = end
			continue
		}
		if fixed && flags == regionFOR && column.canFOR {
			// Base plus offsets (leaf_narrow.go): rebuild the dense full-width slots.
			bm := p
			p += (n + 7) / 8
			if p+w+1 > end {
				return nil, newError(DataCorrupted, "PAX leaf narrow region overruns its extent")
			}
			bitmap := payload[bm:p]
			base := beUint(payload[p : p+w])
			bw := int(payload[p+w])
			p += w + 1
			if (bw != 0 && bw != 1 && bw != 2 && bw != 4) || bw >= w || p+n*bw != end {
				return nil, newError(DataCorrupted, "PAX leaf narrow region extent mismatch")
			}
			regions[c] = paxRegion{width: w, bitmap: bitmap, isFOR: true, forBW: uint8(bw), forBase: base, packed: payload[p:end], stored: uint16(end - start)}
			start = end
			continue
		}
		if fixed && flags == regionBlocks && leafBlocks > 0 && column.canFOR {
			// PROTOTYPE (leaf_blocks.go): base plus offsets in fixed blocks.
			r, err := parseBlocks(payload, p, end, n, w)
			if err != nil {
				return nil, err
			}
			r.stored = uint16(end - start)
			regions[c] = r
			start = end
			continue
		}
		if fixed && flags == regionRuns && leafRuns != leafRunsOff && column.canFOR {
			// PROTOTYPE (leaf_runs.go): base plus offsets in runs.
			r, err := parseRuns(payload, p, end, n, w)
			if err != nil {
				return nil, err
			}
			r.stored = uint16(end - start)
			regions[c] = r
			start = end
			continue
		}
		if fixed && flags == regionPFOR && column.canFOR {
			// Base plus offsets with exceptions (leaf_pfor.go), read in place.
			var exc *paxExceptions
			if scratch != nil {
				if scratch.exceptions == nil {
					scratch.exceptions = make([]paxExceptions, k)
				}
				exc = &scratch.exceptions[c]
			}
			r, err := parsePFORInto(payload, p, end, n, w, exc)
			if err != nil {
				return nil, err
			}
			r.stored = uint16(end - start)
			regions[c] = r
			start = end
			continue
		}
		if flags == regionDict && column.dict {
			// A dictionary (leaf_narrow.go): the region's directory and blob are the entries', and a
			// value's span is its code's entry.
			d16, err := readU16(payload, &p)
			if err != nil {
				return nil, err
			}
			d := int(d16)
			endsStart := p
			vprev, err := paxDirectory(payload, &p, d, 0, "PAX leaf dictionary directory not ascending")
			if err != nil {
				return nil, err
			}
			blob := p
			if d == 0 || d > 256 || blob+vprev+n != end {
				return nil, newError(DataCorrupted, "PAX leaf dictionary region extent mismatch")
			}
			codes := payload[blob+vprev : end]
			for _, code := range codes {
				if int(code) >= d {
					return nil, newError(DataCorrupted, "PAX leaf dictionary code out of range")
				}
			}
			regions[c] = paxRegion{textState: textUnchecked, packed: payload[endsStart:blob], body: payload[blob : blob+vprev], codes: codes, stored: uint16(end - start)}
			start = end
			continue
		}
		if (flags == regionArr && arrElemWidth(colTypes[c]) != 0) || ((flags == regionSym || flags == regionSymCol) && (leafSym || leafSymCol) && symEligible(colTypes[c])) {
			ty := colTypes[c]
			// A symbol-table or typed-array region (leaf_sym.go): kept as its bytes. A typed-array value
			// is decoded alone when read; a symbol-table region is rebuilt on first use.
			lz := &lazyRegion{kind: flags, ty: ty, raw: payload[p:end], n: n, dw: dw}
			if flags == regionArr {
				// Validated at the parse, though rebuilt on first use (format.md "Leaf node").
				if err := lz.buildArrIndex(); err != nil {
					return nil, err
				}
			}
			if flags == regionSymCol {
				// Coded with the column's table, which the table's catalog entry holds.
				if ty.sym.usable() == nil {
					return nil, newError(DataCorrupted, "PAX leaf region is coded with a column table the table does not have")
				}
				lz.kind, lz.col = regionSym, true
				lz.tab.Store(ty.sym)
			} else if flags == regionSym {
				size, err := symTableSize(lz.raw)
				if err != nil {
					return nil, err
				}
				lz.tabSize = size
			}
			regions[c] = paxRegion{lazy: lz, stored: uint16(end - start)}
			start = end
			continue
		}
		if flags != 0 {
			return nil, newError(DataCorrupted, "PAX leaf region flags has a reserved bit set")
		}
		if fixed {
			body := p + (n+7)/8
			if body > end || body+n*w != end {
				return nil, newError(DataCorrupted, "PAX leaf fixed region extent mismatch")
			}
			regions[c] = paxRegion{width: w, bitmap: payload[p:body], body: payload[body:end]}
		} else {
			endsStart := p
			vprev, err := paxDirectory(payload, &p, n, 0, "PAX leaf value directory not ascending")
			if err != nil {
				return nil, err
			}
			if p > end || p+vprev != end {
				return nil, newError(DataCorrupted, "PAX leaf variable region extent mismatch")
			}
			regions[c] = paxRegion{textState: textUnchecked, packed: payload[endsStart:p], body: payload[p:end]}
		}
		start = end
	}
	var leaf *paxLeaf
	if scratch != nil {
		leaf = &scratch.dirs
	} else {
		leaf = &paxLeaf{}
	}
	*leaf = paxLeaf{keyBlob: keyBytes, keyEnd: keyEnd, regions: regions, dw: dw, keyLen: keyLen, keyPrefix: keyPrefix, n: n, keyStored: keyStored, payload: payload, end: start}
	return leaf, nil
}

// key returns record i's key: a borrowed span of the retained page block, or, when the page stores a
// shared prefix, a fresh copy the caller owns (the leaf keeps no rebuilt keys).
func (l *paxLeaf) key(i int) []byte {
	if l.keyPrefix != nil {
		return l.cloneKey(i)
	}
	if l.keyLen > 0 {
		return l.keyBlob[i*l.keyLen : (i+1)*l.keyLen]
	}
	lo := uint32(0)
	if i > 0 {
		lo = paxDirEnd(l.keyEnd, i-1, l.dw)
	}
	return l.keyBlob[lo:paxDirEnd(l.keyEnd, i, l.dw)]
}

// compareKey is bytes.Compare(key(i), probe), without building key i: the probe is compared with the
// shared prefix, then with the stored suffix.
func (l *paxLeaf) compareKey(i int, probe []byte) int {
	kp := l.keyPrefix
	if len(probe) < len(kp) {
		if c := bytes.Compare(kp[:len(probe)], probe); c != 0 {
			return c
		}
		return 1 // key i extends the probe
	}
	if c := bytes.Compare(kp, probe[:len(kp)]); c != 0 {
		return c
	}
	return bytes.Compare(l.suffix(i), probe[len(kp):])
}

// keysRange returns keys [lo, hi) as spans: views of the page, or for a page that stores a shared
// prefix, keys built into one transient blob the caller holds.
func (l *paxLeaf) keysRange(lo, hi int, out [][]byte) [][]byte {
	if l.keyPrefix == nil {
		for i := lo; i < hi; i++ {
			out = append(out, l.key(i))
		}
		return out
	}
	if lo == hi {
		return out
	}
	// Fixed widths include the prefix. Variable widths use cumulative
	// suffix ends, so the two range boundaries give the total directly.
	size := (hi - lo) * l.keyLen
	if l.keyLen == 0 {
		size = (hi-lo)*len(l.keyPrefix) + int(paxDirEnd(l.keyEnd, hi-1, l.dw))
		if lo > 0 {
			size -= int(paxDirEnd(l.keyEnd, lo-1, l.dw))
		}
	}
	blob := make([]byte, 0, size)
	for i := lo; i < hi; i++ {
		at := len(blob)
		blob = append(blob, l.keyPrefix...)
		blob = append(blob, l.suffix(i)...)
		out = append(out, blob[at:len(blob):len(blob)])
	}
	return out
}

// suffix returns record i's stored key bytes: the key, or the key without the leaf's shared prefix.
func (l *paxLeaf) suffix(i int) []byte {
	if l.keyLen > 0 {
		w := l.keyLen - len(l.keyPrefix)
		return l.keyBlob[i*w : (i+1)*w]
	}
	lo := uint32(0)
	if i > 0 {
		lo = paxDirEnd(l.keyEnd, i-1, l.dw)
	}
	return l.keyBlob[lo:paxDirEnd(l.keyEnd, i, l.dw)]
}

// cloneKey returns an owned copy of record i's key, without rebuilding the leaf's other keys.
func (l *paxLeaf) cloneKey(i int) []byte {
	suf := l.suffix(i)
	out := make([]byte, len(l.keyPrefix)+len(suf))
	copy(out, l.keyPrefix)
	copy(out[len(l.keyPrefix):], suf)
	return out
}

// searchPrefixed is pnode.search for a leaf with a shared key prefix: the probe is compared with the
// prefix once, then with the stored suffixes, so a lookup does not rebuild the keys.
func (l *paxLeaf) searchPrefixed(key []byte) (int, bool) {
	kp := len(l.keyPrefix)
	if len(key) < kp || !bytes.Equal(key[:kp], l.keyPrefix) {
		// The probe differs from every key within the prefix: it sorts before all of them or after.
		if bytes.Compare(key, l.keyPrefix) < 0 {
			return 0, false
		}
		return l.n, false
	}
	rest := key[kp:]
	// Consecutive fixed keys give a direct slot. Verify it before
	// returning so gaps and arbitrary key encodings still work.
	if w := len(rest); l.n >= 8 && l.keyLen == len(key) && w > 0 && w <= 4 {
		var delta int64
		for j, b := range rest {
			delta = delta*256 + int64(b) - int64(l.keyBlob[j])
		}
		if delta >= 0 && delta < int64(l.n) && bytes.Equal(l.suffix(int(delta)), rest) {
			return int(delta), true
		}
	}
	lo, hi := 0, l.n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		switch bytes.Compare(l.suffix(mid), rest) {
		case 0:
			return mid, true
		case -1:
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return lo, false
}

// isNull reports whether value (record i, column c) is NULL — the region bitmap (fixed-width) or
// the zero-length span (variable), with NO value decode (format.md "Leaf node").
func (l *paxLeaf) isNull(c, i int) bool {
	r := &l.regions[c]
	if r.width > 0 {
		return !r.elided && r.bitmap[i/8]&(0x80>>(i%8)) != 0
	}
	if r.lazy != nil {
		null, _, _ := r.lazy.peek(i)
		return null
	}
	if r.codes != nil {
		i = int(r.codes[i])
	}
	ends, _, dw, err := l.variable(r)
	if err != nil {
		return false // value reports it
	}
	lo := uint32(0)
	if i > 0 {
		lo = paxDirEnd(ends, i-1, dw)
	}
	return paxDirEnd(ends, i, dw) == lo
}

// value returns the bytes of value (record i, column c): a variable value's tagged codec bytes, a
// view into the page payload, or a fixed-width value's untagged body (fixedSlot), which buf holds
// when the page does not store it whole. A NULL fixed slot must never be read (the bitmap is the
// sole authority — isNull first). buf may be nil for a variable column.
func (l *paxLeaf) value(c, i int, buf *[16]byte) ([]byte, error) {
	r := &l.regions[c]
	if r.width > 0 {
		if buf == nil {
			buf = new([16]byte)
		}
		return l.fixedSlot(r, i, buf), nil
	}
	if r.lazy != nil && r.lazy.kind == regionArr {
		return r.lazy.arrSpan(i), nil
	}
	if r.codes != nil {
		i = int(r.codes[i])
	}
	ends, body, dw, err := l.variable(r)
	if err != nil {
		return nil, err
	}
	lo := uint32(0)
	if i > 0 {
		lo = paxDirEnd(ends, i-1, dw)
	}
	hi := paxDirEnd(ends, i, dw)
	if int(hi) > len(body) {
		return nil, newError(DataCorrupted, "PAX leaf value offset out of range")
	}
	return body[lo:hi], nil
}

// fixedSlot returns fixed-width value i of region r as its untagged value body: a view of the page
// for a plain region, otherwise built into buf from the base and offset, or from the key. Nothing is
// built per leaf, so a resident leaf holds only its page (pager.md §3).
func (l *paxLeaf) fixedSlot(r *paxRegion, i int, buf *[16]byte) []byte {
	w := r.width
	switch {
	case r.isBits:
		buf[0] = r.bit(i)
		return buf[:1]
	case r.isFOR:
		if r.exc != nil && r.exc.mask>>(uint(i)>>r.exc.shift)&1 != 0 {
			if b := r.pfExc(i); b != nil {
				return b
			}
		}
		putBEUint(buf[:w], r.forBase+r.forAt(i))
		return buf[:w]
	case r.elided:
		return l.keySlot(i, int(r.keyAt), w, buf)
	}
	return r.body[i*w : (i+1)*w]
}

// forValue is present value i of a base-plus-offsets region as a big-endian unsigned integer: the
// exception's stored body, or the base plus offset i.
func (r *paxRegion) forValue(i int) uint64 {
	if r.exc != nil && r.exc.mask>>(uint(i)>>r.exc.shift)&1 != 0 {
		if b := r.pfExc(i); b != nil {
			return beUint(b)
		}
	}
	return r.forBase + r.forAt(i)
}

// forAt is offset i of a base-plus-offsets region.
func (r *paxRegion) forAt(i int) uint64 {
	switch r.forBW {
	case 1:
		return uint64(r.packed[i])
	case 2:
		return uint64(binary.BigEndian.Uint16(r.packed[2*i:]))
	case 4:
		return uint64(binary.BigEndian.Uint32(r.packed[4*i:]))
	}
	return 0
}

// fixedU64 is present fixed-width value i of a region of an integer-like column (forEligible, or a
// key column of width at most 8) read as a big-endian unsigned integer, without building its body.
func (l *paxLeaf) fixedU64(r *paxRegion, i int) uint64 {
	switch {
	case r.isBits:
		return uint64(r.bit(i))
	case r.isFOR:
		return r.forValue(i)
	case r.elided:
		var buf [16]byte
		return beUint(l.keySlot(i, int(r.keyAt), r.width, &buf))
	}
	return beUint(r.body[i*r.width : (i+1)*r.width])
}

// keySlot returns bytes [at, at+w) of key i: a view of the shared prefix or of the stored suffix, or,
// for a span that crosses the prefix's end, the two parts joined in buf (allocated when nil).
func (l *paxLeaf) keySlot(i, at, w int, buf *[16]byte) []byte {
	kp := len(l.keyPrefix)
	switch {
	case at+w <= kp:
		return l.keyPrefix[at : at+w]
	case at >= kp:
		suf := l.suffix(i)
		return suf[at-kp : at-kp+w]
	}
	var out []byte
	if buf != nil && w <= len(buf) {
		out = buf[:w]
	} else {
		// No buffer, or a bytes(n) host key wider than any built-in slot (host-types.md §8).
		out = make([]byte, w)
	}
	copy(out, l.keyPrefix[at:])
	copy(out[kp-at:], l.suffix(i))
	return out
}

// valueLen is the bytes value (record i, column c) contributes to recordSize — the slot width
// (fixed-width, NULL included) or the span length (variable; 0 for NULL). Derivable from the
// directories alone, with no value decode (packed-leaf.md §3/§5).
func (l *paxLeaf) valueLen(c, i int) int {
	r := &l.regions[c]
	if r.elided {
		return 0
	}
	if r.width > 0 {
		return r.width
	}
	if r.lazy != nil && r.lazy.kind == regionArr {
		// The count byte gives the plain span's length (decodeArr), without rebuilding the region.
		return arrSpanLen(r.lazy.raw[i], arrElemWidthOf(r.lazy.ty))
	}
	if r.codes != nil {
		i = int(r.codes[i])
	}
	ends, _, dw, err := l.variable(r)
	if err != nil {
		return 0
	}
	lo := uint32(0)
	if i > 0 {
		lo = paxDirEnd(ends, i-1, dw)
	}
	return int(paxDirEnd(ends, i, dw) - lo)
}

// packedLeaf is a faulted leaf's block-backed resident form (packed-leaf.md §5): the validated PAX
// directory views plus the table's column types, retained instead of
// discarded. It holds NO decoded storedRow — row/value reconstruct on demand via readValueLazy over
// the O(1) column spans. Because the directory/blob fields are sub-slices of the page block, retaining them
// keeps that block alive (Go GC — the equivalent of Rust's Arc<[u8]> pin), so a resident leaf is
// ≈ pageSize for fixed-width and variable-length data alike (§9). colTypes is a shared slice header
// (the table's list), so a resident leaf copies no column types.
type packedLeaf struct {
	dirs     *paxLeaf
	colTypes []colType
	// paging is the database's shared pager — stamped into each deferred external value so it can
	// self-resolve at the evaluator's column access (the B4 demand-fault backstop,
	// bplus-reshape.md §5). A plain pointer (GC — no Rust-style weak ref needed).
	paging *sharedPaging
	// cap is the database's capacities: an external value's pointer carries a tag in an encrypted
	// file.
	cap pageCap
	n   int
	// inline caches inlineOnly (leaf_lazy.go): 0 not yet known, 1 yes, 2 no.
	inline atomic.Uint32
	// held is the heap this resident leaf holds: its payload's allocation and its structs (pager.md
	// §3). Nothing is built on a read, so it does not grow.
	held int
}

// structBytes is the heap held by the leaf's structs beyond its payload: the node, the leaf and its
// directories, one region per column, and each typed-array region's state and row index, at the
// allocator's size classes.
func (p *packedLeaf) structBytes() int {
	n := heapAllocSize(int(unsafe.Sizeof(pnode{}))) + heapAllocSize(int(unsafe.Sizeof(packedLeaf{}))) +
		heapAllocSize(int(unsafe.Sizeof(paxLeaf{}))) +
		heapAllocSize(cap(p.dirs.regions)*int(unsafe.Sizeof(paxRegion{})))
	for c := range p.dirs.regions {
		if p.dirs.regions[c].exc != nil {
			n += heapAllocSize(int(unsafe.Sizeof(paxExceptions{})))
		}
		if lz := p.dirs.regions[c].lazy; lz != nil {
			n += heapAllocSize(int(unsafe.Sizeof(lazyRegion{}))) + heapAllocSize(4*cap(lz.arrStart))
		}
	}
	return n
}

// residentBytes is what the buffer pool charges for this node: a faulted leaf's held bytes. The pool
// holds only faulted (Packed) leaves; any other node is charged a page.
func (n *pnode) residentBytes() int {
	if n.packed != nil {
		return n.packed.held
	}
	return 8 << 10
}

// heapSizeClasses is the Go allocator's small-object size classes (runtime/sizeclasses.go, Go 1.26):
// an allocation of n bytes holds the first class at least n. Larger objects take whole 8 KiB pages.
var heapSizeClasses = [...]int{
	0, 8, 16, 24, 32, 48, 64, 80, 96, 112, 128, 144, 160, 176, 192, 208, 224,
	240, 256, 288, 320, 352, 384, 416, 448, 480, 512, 576, 640, 704, 768, 896, 1024, 1152, 1280, 1408,
	1536, 1792, 2048, 2304, 2688, 3072, 3200, 3456, 4096, 4864, 5376, 6144, 6528, 6784, 6912, 8192,
	9472, 9728, 10240, 10880, 12288, 13568, 14336, 16384, 18432, 19072, 20480, 21760, 24576, 27264,
	28672, 32768,
}

// heapAllocSize is the bytes an n-byte heap allocation holds (heapSizeClasses). It approximates the
// runtime's rounding and is used only to charge the buffer pool, never in a result or cost.
func heapAllocSize(n int) int {
	if n <= 0 {
		return 0
	}
	if n > 32768 {
		return (n + 8191) &^ 8191
	}
	lo, hi := 0, len(heapSizeClasses)-1
	for lo < hi {
		mid := (lo + hi) / 2
		if heapSizeClasses[mid] < n {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return heapSizeClasses[lo]
}

func (p *packedLeaf) key(i int) []byte { return p.dirs.key(i) }

// recordWeight derives the exact serialized record size only when mutation/rebalance needs it.
func (p *packedLeaf) recordWeight(i int) uint32 {
	w := len(p.dirs.keyPrefix) + len(p.dirs.suffix(i))
	for c := range p.colTypes {
		w += p.dirs.valueLen(c, i)
	}
	return uint32(w)
}

// value reconstructs value (record i, column c) — the O(1) PAX column span (packed-leaf.md §4). A
// NULL is answered from the region bitmap / zero-length span with no decode. A fixed-width slot is
// the untagged inline body, decoded eagerly (deferring a fixed-width scalar buys nothing,
// lazy-record.md §6); a variable value's span takes the lazy tag path — a spillable body becomes an
// inline-deferred unfetchedValue (a block view). Byte-identical to the eager value, moved from
// fault-time to touch-time (§8); a corrupt touched inline body surfaces XX001 here.
func (p *packedLeaf) value(c, i int) (Value, error) {
	return p.valueInto(c, i, nil)
}

// A non-nil scratch lets a metadata-only reader reuse its deferred
// handle. It lives for one expression evaluation, never in a retained row.
func (p *packedLeaf) valueInto(c, i int, scratch *unfetchedValue) (Value, error) {
	if r := &p.dirs.regions[c]; r.width > 0 {
		return p.fixedAt(r, c, i)
	}
	if p.dirs.isNull(c, i) {
		return NullValue(), nil
	}
	if lz := p.dirs.regions[c].lazy; lz != nil {
		// A symbol-table or typed-array region (leaf_sym.go): a value stored raw is read from the
		// page; an inline one is deferred with its region, which is rebuilt only if the value is used.
		if _, raw, ok := lz.peek(i); ok {
			pos := 0
			return readValueLazyInto(p.colTypes, c, raw, &pos, p.cap, p.paging, scratch)
		}
		return deferredValue(scratch, unfetchedValue{Form: 0x00, lazy: lz, lazyIdx: i, bare: stringPayload(p.colTypes[c]), types: p.colTypes, typeIdx: c}), nil
	}
	vb, err := p.dirs.value(c, i, nil)
	if err != nil {
		return Value{}, err
	}
	pos := 0
	return readValueLazyInto(p.colTypes, c, vb, &pos, p.cap, p.paging, scratch)
}

// fixedAt is value (record i, column c) of fixed-width region r: NULL from the bitmap (an elided key
// column has none and is never NULL), a plain slot decoded from the page, any other through
// fixedValue. One region load and no call on the plain path, which every fixed-width scan takes.
func (p *packedLeaf) fixedAt(r *paxRegion, c, i int) (Value, error) {
	if r.bitmap != nil && r.bitmap[i>>3]&(0x80>>(i&7)) != 0 {
		return NullValue(), nil
	}
	if r.body != nil {
		w := r.width
		return fixedBody(&p.colTypes[c], r.body[i*w:(i+1)*w])
	}
	if r.isBits {
		return bitValue(&p.colTypes[c], r, i), nil
	}
	return p.fixedValue(c, i)
}

// fixedBody decodes a fixed-width column's untagged value body: readInlineBody for the only types
// that have one (a scalar, or a fixed-width numeric slot), without copying the column type.
func fixedBody(ty *colType, slot []byte) (Value, error) {
	if ty.DecSlot != 0 {
		return slotDecimal(ty, fixedDecimalValue(slot, ty.DecScale)), nil
	}
	pos := 0
	if ty.Host != nil {
		return readHostInline(ty, slot, &pos, decodeConstruct)
	}
	return readInlineScalar(ty.Scalar, slot, &pos, decodeConstruct)
}

// fixedValue decodes present fixed-width value (record i, column c) from the page in place: a
// base-plus-offsets value straight from its integer, a plain or elided one from its slot's bytes,
// which the page holds (a slot that crosses a shared key prefix's end is joined into a small
// buffer).
func (p *packedLeaf) fixedValue(c, i int) (Value, error) {
	r := &p.dirs.regions[c]
	ty := &p.colTypes[c]
	if r.isBits {
		return bitValue(ty, r, i), nil
	}
	if r.isFOR {
		return forValue(ty, r.width, r.forValue(i))
	}
	var slot []byte
	if r.elided {
		l := p.dirs
		at, w, kp := int(r.keyAt), r.width, len(l.keyPrefix)
		if at < kp && at+w > kp {
			// The value crosses the shared prefix's end: join its two parts without a buffer.
			head, tail := l.keyPrefix[at:], l.suffix(i)[:w-(kp-at)]
			if w <= 8 {
				return forValue(ty, w, beUint(head)<<(8*len(tail))|beUint(tail))
			}
			// A wider key-derivable body (a bytes(n) class): join it and decode it by its type.
			var small [16]byte
			buf := small[:0]
			if w > len(small) {
				buf = make([]byte, 0, w)
			}
			buf = append(append(buf, head...), tail...)
			return fixedBody(ty, buf)
		}
		slot = l.keySlot(i, at, w, nil)
	} else {
		slot = r.body[i*r.width : (i+1)*r.width]
	}
	return fixedBody(ty, slot)
}

// forValue is the value of an eligible column (forEligible) whose value body, read as a big-endian
// integer of w bytes, is u: the value readInlineBody decodes from that body — including its time
// range check (XX001, spec/design/time.md §5).
func forValue(ty *colType, w int, u uint64) (Value, error) {
	x := int64(u - uint64(1)<<(8*w-1))
	if ty.DecSlot != 0 {
		return slotDecimal(ty, decimalValueSlot(x, ty.DecScale)), nil
	}
	if e := ty.Host; e != nil {
		if ty.Scalar.IsInteger() {
			// An integer class's value, under the use's class (layout-classes.md §13.7 7i); a
			// built-in's stored range checked (time's, XX001).
			return storedIntValueOf(e, x)
		}
		// A bytes(2|4|8) body is the stored big-endian integer's own bytes (host-types.md §8).
		var b [8]byte
		for k := 0; k < w; k++ {
			b[k] = byte(u >> (8 * (w - 1 - k)))
		}
		return hostValueOf(e, string(b[:w])), nil
	}
	return IntValue(x), nil
}

// valueResolved is value for a reader that uses the value at once (packed-leaf.md §11 Track A5): a
// present inline body is decoded straight from its stored span, skipping the deferred handle and the
// span walk that builds it; an out-of-line or compressed value keeps the deferred route and is
// resolved here. The result is the value resolving value's handle would give.
func (p *packedLeaf) valueResolved(c, i int) (Value, error) {
	if r := &p.dirs.regions[c]; r.width > 0 {
		return p.fixedAt(r, c, i)
	}
	if p.dirs.isNull(c, i) {
		return NullValue(), nil
	}
	if lz := p.dirs.regions[c].lazy; lz != nil && lz.kind == regionArr {
		return lz.arrValue(i) // decoded alone from the page
	}
	ty := p.colTypes[c]
	vb, err := p.dirs.value(c, i, nil)
	if err != nil {
		return Value{}, err
	}
	pos := 0
	if len(vb) > 0 && vb[0] == 0x00 && !stringPayload(ty) {
		pos = 1
		return readInlineBody(ty, vb, &pos, decodeConstruct)
	}
	if len(vb) > 0 && vb[0] == tagInlineBare && stringPayload(ty) {
		// An inline string stored without its length: the rest of the span is its payload.
		return valueFromPayload(ty, vb[1:])
	}
	v, err := readValueLazy(p.colTypes, c, vb, &pos, p.cap, p.paging)
	if err != nil || v.kind != valUnfetched {
		return v, err
	}
	return resolveUnfetchedSelf(v.unfetched())
}

// valueSpan returns the stored bytes of value (record i, column c), borrowed from the page — a
// variable column's tagged codec bytes (presence tag + inline body or out-of-line pointer), a
// fixed-width column's untagged slot — and false for NULL (packed-leaf.md §11 Track A4). A span the
// directories place outside the payload yields an empty slice, which no span reader accepts (the
// caller falls back to the decoder, which reports the corruption). buf holds a fixed-width value the
// page does not store whole; it may be nil for a variable column.
func (p *packedLeaf) valueSpan(c, i int, buf *[16]byte) ([]byte, bool) {
	if p.dirs.isNull(c, i) {
		return nil, false
	}
	vb, err := p.dirs.value(c, i, buf)
	if err != nil {
		return []byte{}, true
	}
	return vb, true
}

// row reconstructs the whole value row i (every column). The rowAt whole-record path.
func (p *packedLeaf) row(i int) (storedRow, error) {
	return p.rowInto(i, nil)
}

// rowInto reconstructs in column order into caller-owned storage. No value payload
// is mutated: overwriting a slot leaves previously copied Values intact.
func (p *packedLeaf) rowInto(i int, row storedRow) (storedRow, error) {
	if cap(row) < len(p.colTypes) {
		row = make(storedRow, len(p.colTypes))
	} else {
		row = row[:len(p.colTypes)]
	}
	for c := range p.colTypes {
		v, err := p.value(c, i)
		if err != nil {
			return nil, err
		}
		row[c] = v
	}
	return row, nil
}

// decodeLeafNode decodes a single leaf page block into a resident node, for the demand-paging fault
// path (spec/design/pager.md §4; paging.go faultLeaf). block is one page; page is its page id, stamped
// on the node so a later incremental commit keeps it clean. Decoding is LAZY (large-values.md §14):
// an external/compressed value becomes an unfetchedValue reference — no chain read, no decompression —
// resolved later only for the columns a query touches (or on demand at the evaluator's column
// access — the B4 backstop; paging is stamped into every deferred value for that).
//
// backing describes how long block stays valid and whether it can be trimmed (pager.md §3).
func decodeLeafNode(block []byte, pageID pageRef, colTypes []colType, paging *sharedPaging, backing leafBacking) (*pnode, error) {
	return decodeLeafWithLayout(block, pageID, colTypes, paging, backing, nil)
}

func decodeLeafWithLayout(block []byte, pageID pageRef, colTypes []colType, paging *sharedPaging, backing leafBacking, layout *scanLeafLayout) (*pnode, error) {
	pg, err := parsePage(block)
	if err != nil {
		return nil, err
	}
	if pg.pageType != pageLeaf {
		return nil, newError(DataCorrupted, "demand-paged a non-leaf page")
	}
	n := int(pg.itemCount)
	leaf, err := parsePaxLeafBlock(pg.payload, n, colTypes, backing, layout)
	if err != nil {
		return nil, err
	}
	if backing == foldLeafBlock {
		// Admission is already exhausted. Count one logical block of
		// progress without measuring this unpublished scratch node.
		scratch := layout.scratch
		scratch.packed = packedLeaf{dirs: leaf, colTypes: colTypes, paging: paging, cap: paging.cap(), n: n, held: len(block)}
		scratch.node = pnode{packed: &scratch.packed, page: pageID.page, tag: pageID.tag}
		return &scratch.node, nil
	}
	held := heapAllocSize(cap(block))
	if &leaf.payload[0] != &pg.payload[0] { // detached, no page header or unused tail
		held = heapAllocSize(cap(leaf.payload))
	}
	// Packed form (packed-leaf.md §5): retain the block (via the paxLeaf's block-view slices) + the
	// PAX directories, decode NO values. parsePaxLeaf validated + parsed the directories in one pass
	// with no value decode, so a malformed directory still surfaces data_corrupted here; a malformed
	// value body surfaces XX001 only when the column is touched (§8). Keys and weights are derivable
	// from the directories alone (§3): the weight is len(key) + Σ_c valueLen(c, i) (the v24
	// record_size), exactly what the writer split on — so the resident leaf is ≈ pageSize (§9),
	// never an inflated row vector.
	var pcap pageCap
	if paging != nil {
		pcap = paging.cap()
	}
	packed := &packedLeaf{dirs: leaf, colTypes: colTypes, paging: paging, cap: pcap, n: n}
	packed.held = held + packed.structBytes()
	return &pnode{packed: packed, page: pageID.page, tag: pageID.tag}, nil
}

// A GiST expression result is encoded as a scalar or a range with its element reference.
// The catalog can open without a resolver, including when a function is unavailable.
func readGistExpressionType(buf []byte, pos *int, ld *typeDirLoad) (dataType, error) {
	code, err := readU8(buf, pos)
	if err != nil {
		return dataType{}, err
	}
	switch code {
	case 17:
		elem, err := readRangeElementType(buf, pos, ld)
		if err != nil {
			return dataType{}, err
		}
		return rangeT(elem), nil
	case typeRefScalar:
		ty, tm, err := ld.readType(buf, pos)
		if err != nil {
			return dataType{}, err
		}
		if tm != (typmod{}) || hostTypmodOf(ty) != nil {
			return dataType{}, newError(DataCorrupted, "a type modifier in a GiST expression result")
		}
		return ty, nil
	default:
		return dataType{}, newError(DataCorrupted, "invalid GiST expression result type")
	}
}

// The v86 dependency list follows host keys, including repeated columns.
// Match against the stored layout flags after resolving domains, even when
// the current environment does not have the type or its operator class.
func (def *indexDef) restoreGistClasses(columns []catColumn) error {
	n := 0
	for i, key := range def.Keys {
		ty := key.gistType(columns)
		if !ty.hostPath() || !ty.Host.Gist {
			continue
		}
		if n >= len(def.OpclassDeps) || def.OpclassDeps[n].Type.CanonicalName() != ty.Host.Name {
			return newError(DataCorrupted, "GiST index "+def.Name+" host key has no matching opclass dependency")
		}
		def.Keys[i].GistName = def.OpclassDeps[n].Opclass
		n++
	}
	if n != len(def.OpclassDeps) {
		return newError(DataCorrupted, "GiST index "+def.Name+" has an opclass dependency for no key")
	}
	return nil
}

// decodeTableEntry decodes one table definition as tableEntryBytes writes it: the name, then the
// definition entry's body, giving the *Table with its pk list, checks and index definitions. The
// roots and the row count come from the table's state entry (decodeCatState).
func decodeTableEntry(buf []byte, pos *int, pcap pageCap, ld *typeDirLoad) (*catTable, error) {
	name, err := readString(buf, pos)
	if err != nil {
		return nil, err
	}
	colCount, err := readU16(buf, pos)
	if err != nil {
		return nil, err
	}
	columns := make([]catColumn, 0, colCount)
	for i := uint16(0); i < colCount; i++ {
		cname, err := readString(buf, pos)
		if err != nil {
			return nil, err
		}
		tc, err := readU8(buf, pos)
		if err != nil {
			return nil, err
		}
		if tc == 22 {
			col, err := decodeDomainColumn(buf, pos, ld, cname)
			if err != nil {
				return nil, err
			}
			columns = append(columns, col)
			continue
		}
		if tc == 14 || tc == 21 {
			// A composite column (v9): flags, then the type name (spec/fileformat/format.md), then
			// (v44, flags bit3) the expression DEFAULT's text. Only bit1 (not_null), bit3
			// (default_is_expr) and bit7 (is_generated, with bit3) may be set — a composite never has a
			// constant default, an identity, a collation or a virtual generation.
			flags, err := readU8(buf, pos)
			if err != nil {
				return nil, err
			}
			if flags&0b01 != 0 {
				return nil, newError(DataCorrupted, "reserved column flag bit0 set")
			}
			if flags&^0b1000_1011 != 0 {
				return nil, newError(DataCorrupted, "invalid composite column flags")
			}
			isGenerated, err := containerGeneratedFlag(flags)
			if err != nil {
				return nil, err
			}
			tname, err := readString(buf, pos)
			if err != nil {
				return nil, err
			}
			var defaultExpr, generated *defaultExprDef
			if flags&0b1000 != 0 {
				if defaultExpr, err = readStoredExpr(buf, pos); err != nil {
					return nil, err
				}
			}
			if isGenerated {
				generated, defaultExpr = defaultExpr, nil
				if generated.HostDeps, err = readGeneratedFlags(buf, pos, ld, false); err != nil {
					return nil, err
				}
			}
			// An enum column (v57, type code 21) takes the composite column's layout and flag rules
			// (spec/design/enum.md §4).
			cty := compositeT(tname)
			if tc == 21 {
				cty = enumT(tname)
			}
			columns = append(columns, catColumn{
				Name:        cname,
				Type:        cty,
				NotNull:     flags&0b10 != 0,
				DefaultExpr: defaultExpr,
				Generated:   generated,
			})
			continue
		}
		if tc == 15 {
			// An array column (v10): flags, then the element type reference (array.md §3), then the
			// text of its expression default (v92, bit3) or generation expression (bit3 + bit7).
			flags, err := readU8(buf, pos)
			if err != nil {
				return nil, err
			}
			// bit0 generated_virtual (v62) only with bit7 is_generated.
			if flags&0b1000_0001 == 0b1 {
				return nil, newError(DataCorrupted, "generated_virtual set without is_generated")
			}
			isGenerated, err := containerGeneratedFlag(flags)
			if err != nil {
				return nil, err
			}
			elem, elemDomain, elemTm, err := readArrayElementDecl(buf, pos, ld)
			if err != nil {
				return nil, err
			}
			var defaultExpr, generated *defaultExprDef
			if flags&0b1000 != 0 {
				if defaultExpr, err = readStoredExpr(buf, pos); err != nil {
					return nil, err
				}
			}
			if isGenerated {
				generated, defaultExpr = defaultExpr, nil
				if generated.HostDeps, err = readGeneratedFlags(buf, pos, ld, flags&0b1 != 0); err != nil {
					return nil, err
				}
			}
			// bit6 has_collation (v36): a text[] column's non-C collation name follows the element
			// reference; the bit on any other element type is corrupt (spec/design/array.md §3). An
			// array of a domain is checked when the loader erases it (domain.md §7).
			collation := ""
			if flags&0b100_0000 != 0 {
				if elemDomain == "" && !elem.IsTextLike() {
					return nil, newError(DataCorrupted, "has_collation set on a non-text array column")
				}
				if collation, err = readString(buf, pos); err != nil {
					return nil, err
				}
			}
			var cdomain *domainUse
			if elemDomain != "" {
				cdomain = &domainUse{Name: elemDomain, Element: true}
			}
			columns = append(columns, catColumn{
				Name:        cname,
				Type:        arrayT(elem),
				Decimal:     elemTm.Decimal,
				VarcharLen:  elemTm.VarcharLen,
				Temporal:    elemTm.Temporal,
				NotNull:     flags&0b10 != 0,
				DefaultExpr: defaultExpr,
				Generated:   generated,
				Collation:   collation,
				Domain:      cdomain,

				GeneratedVirtual: flags&0b1 != 0,
			})
			continue
		}
		if tc == 17 {
			// A range column (v16): flags, then the element type reference (spec/design/ranges.md §3).
			flags, err := readU8(buf, pos)
			if err != nil {
				return nil, err
			}
			// bit0 generated_virtual (v62) only with bit7 is_generated.
			if flags&0b1000_0001 == 0b1 {
				return nil, newError(DataCorrupted, "generated_virtual set without is_generated")
			}
			if flags&0b100_0000 != 0 {
				return nil, newError(DataCorrupted, "invalid range column flags")
			}
			isGenerated, err := containerGeneratedFlag(flags)
			if err != nil {
				return nil, err
			}
			elem, err := readRangeElementType(buf, pos, ld)
			if err != nil {
				return nil, err
			}
			var defaultExpr, generated *defaultExprDef
			if flags&0b1000 != 0 {
				if defaultExpr, err = readStoredExpr(buf, pos); err != nil {
					return nil, err
				}
			}
			if isGenerated {
				generated, defaultExpr = defaultExpr, nil
				if generated.HostDeps, err = readGeneratedFlags(buf, pos, ld, flags&0b1 != 0); err != nil {
					return nil, err
				}
			}
			columns = append(columns, catColumn{
				Name:        cname,
				Type:        rangeT(elem),
				NotNull:     flags&0b10 != 0,
				DefaultExpr: defaultExpr,
				Generated:   generated,

				GeneratedVirtual: flags&0b1 != 0,
			})
			continue
		}
		if tc != typeRefScalar {
			return nil, newError(DataCorrupted, "unknown type code")
		}
		// A scalar column (v74): flags, then the rest of its type reference — u16 directory index ‖
		// i32 typmod (format.md *Type reference*).
		flags, err := readU8(buf, pos)
		if err != nil {
			return nil, err
		}
		ty, tm, err := ld.readType(buf, pos)
		if err != nil {
			return nil, err
		}
		// A host column's use of a registered type (a non-empty component): no identity and no
		// collation (host-types.md §8).
		hostCol := ty.hostPath() && !ty.Host.preloaded() && ty.Host.ComponentID != ""
		if hostCol && flags&0b111_0000 != 0 {
			return nil, newError(DataCorrupted, "invalid host column flags")
		}
		// bit0 was the primary_key flag through v4; v5 retired it (the pk list below is
		// the authority) and reserves it as must-be-zero. bit6 = has_collation (v17); bit7 is
		// is_generated (v55): always with bit3, never with bit2 or bit4 (generated-columns.md §9).
		// v62 gives bit0 back as generated_virtual, valid only with bit7.
		if flags&0b1000_0001 == 0b1 {
			return nil, newError(DataCorrupted, "generated_virtual set without is_generated")
		}
		isGenerated := flags&0b1000_0000 != 0
		if isGenerated && (flags&0b1000 == 0 || flags&0b1_0100 != 0) {
			return nil, newError(DataCorrupted, "invalid is_generated column flags")
		}
		// bit4 is_identity + bit5 identity_always (v15) — identity_always is meaningful only with
		// is_identity (spec/design/sequences.md §13).
		if flags&0b11_0000 == 0b10_0000 {
			return nil, newError(DataCorrupted, "identity_always set without is_identity")
		}
		var identity *identityKind
		if flags&0b1_0000 != 0 {
			k := identityByDefault
			if flags&0b10_0000 != 0 {
				k = identityAlways
			}
			identity = &k
		}
		// The default follows the type reference (spec/fileformat/format.md): a CONSTANT default
		// (flags bit2) is a value via the same value codec rows use — never externalized, so no
		// overflow reader is needed (a 0x02 tag here would be a corrupt catalog). An EXPRESSION
		// default (flags bit3, v8) is instead the expr-text (u16 length + UTF-8), re-parsed with
		// the ordinary expression parser (unparsed if it fails, like a stored check). The two bits
		// are mutually exclusive — both set is a corrupt catalog.
		if flags&0b1100 == 0b1100 {
			return nil, newError(DataCorrupted, "column has both a constant and an expression default")
		}
		var defaultVal *Value
		if flags&0b100 != 0 {
			var dv Value
			if ty.hostPath() && !ty.Host.preloaded() {
				// A host column's default is in its use's class codec (host-types.md §8).
				dv, err = readHostDefault(ty.Host, buf, pos)
			} else {
				var sink []uint32
				ct := scalarColType(ty.ScalarTy())
				if ty.hostPath() {
					// A preloaded type's default is in its entry's codec (uuid's 16 raw bytes).
					ct = hostColType(ty.Host.entry)
				}
				dv, err = readValue(ct, buf, pos, nil, &sink)
			}
			if err != nil {
				return nil, err
			}
			defaultVal = &dv
		}
		// Text this binary cannot parse is kept, unparsed (spec/design/unparsable-definitions.md).
		var defaultExpr, generated *defaultExprDef
		if flags&0b1000 != 0 {
			if defaultExpr, err = readStoredExpr(buf, pos); err != nil {
				return nil, err
			}
		}
		if isGenerated {
			generated, defaultExpr = defaultExpr, nil
			if generated.HostDeps, err = readGeneratedFlags(buf, pos, ld, flags&0b1 != 0); err != nil {
				return nil, err
			}
		}
		// The effective collation (v17, flags bit6) — appended last; a non-collated column has the
		// bit clear and reads nothing (spec/design/collation.md §5).
		collation := ""
		if flags&0b100_0000 != 0 {
			collation, err = readString(buf, pos)
			if err != nil {
				return nil, err
			}
		}
		columns = append(columns, catColumn{
			Name:       cname,
			Type:       ty,
			Decimal:    tm.Decimal,
			VarcharLen: tm.VarcharLen,
			Temporal:   tm.Temporal,
			// PrimaryKey is set from the pk list below.
			NotNull:     flags&0b10 != 0,
			Default:     defaultVal,
			DefaultExpr: defaultExpr,
			Identity:    identity,
			Generated:   generated,
			Collation:   collation,

			GeneratedVirtual: flags&0b1 != 0,
		})
	}
	// The primary key (v5): member ordinals in KEY order. Each must name a real column,
	// once; membership sets the per-column convenience flag.
	pkCount, err := readU16(buf, pos)
	if err != nil {
		return nil, err
	}
	pk := make([]int, 0, pkCount)
	for i := uint16(0); i < pkCount; i++ {
		ord, err := readU16(buf, pos)
		if err != nil {
			return nil, err
		}
		o := int(ord)
		if o >= len(columns) || slices.Contains(pk, o) {
			return nil, newError(DataCorrupted, "invalid primary key ordinal")
		}
		columns[o].PrimaryKey = true
		pk = append(pk, o)
	}
	// CHECK constraints (v4): the stored expression text re-parses with the ordinary
	// expression parser. Text this binary cannot parse (a newer jed's syntax) is kept, unparsed
	// (spec/design/unparsable-definitions.md §3.2).
	checkCount, err := readU16(buf, pos)
	if err != nil {
		return nil, err
	}
	checks := make([]checkConstraint, 0, checkCount)
	for i := uint16(0); i < checkCount; i++ {
		checkName, err := readString(buf, pos)
		if err != nil {
			return nil, err
		}
		exprText, err := readString(buf, pos)
		if err != nil {
			return nil, err
		}
		expr, perr := parseExpression(exprText)
		if perr != nil {
			expr = exprNode{}
		}
		// v35: check_flags (bit0 has_host_deps; reserved bits are XX001), then the dependency list.
		cflags, err := readU8(buf, pos)
		if err != nil {
			return nil, err
		}
		if cflags&^1 != 0 {
			return nil, newError(DataCorrupted, "a check_flags reserved bit is set")
		}
		var checkDeps []hostFuncDep
		if cflags&1 != 0 {
			if checkDeps, err = readHostDeps(buf, pos, ld); err != nil {
				return nil, err
			}
		}
		checks = append(checks, checkConstraint{Name: checkName, ExprText: exprText, Expr: expr, Unparsed: perr != nil, HostDeps: checkDeps})
	}
	// Secondary indexes (v5): name + key-column ordinals + the v6 flags byte (bit0
	// unique; the rest reserved-zero) + root page, in the catalog's (name-byte
	// ascending) order — a reader trusts the order. Duplicate ordinals within one index
	// are legal (indexes.md §1).
	indexCount, err := readU16(buf, pos)
	if err != nil {
		return nil, err
	}
	indexes := make([]indexDef, 0, indexCount)
	for i := uint16(0); i < indexCount; i++ {
		iname, err := readString(buf, pos)
		if err != nil {
			return nil, err
		}
		kc, err := readU16(buf, pos)
		if err != nil {
			return nil, err
		}
		if kc == 0 {
			return nil, newError(DataCorrupted, "index with no key columns")
		}
		keys := make([]indexKey, 0, kc)
		for j := uint16(0); j < kc; j++ {
			ord, err := readU16(buf, pos)
			if err != nil {
				return nil, err
			}
			if ord == 0xFFFF {
				// An expression key (v26): the sentinel, then the canonical text; re-parse it. Text this
				// binary cannot parse is kept, unparsed (spec/design/unparsable-definitions.md §3.4).
				text, err := readString(buf, pos)
				if err != nil {
					return nil, err
				}
				expr, perr := parseExpression(text)
				if perr != nil {
					expr = exprNode{}
				}
				keys = append(keys, indexKey{Expr: &indexKeyExpr{ExprText: text, Expr: expr, Unparsed: perr != nil}})
				continue
			}
			if int(ord) >= len(columns) {
				return nil, newError(DataCorrupted, "invalid index column ordinal")
			}
			keys = append(keys, indexKey{Col: int(ord)})
		}
		iflags, err := readU8(buf, pos)
		if err != nil {
			return nil, err
		}
		// bit0 unique (v6), bit1 has_predicate (v27 — a partial index, indexes.md §9), bit2
		// has_host_deps (v31 — a host-function index dependency, extensibility.md §8.1); rest reserved.
		if iflags&^uint8(0b111_1111) != 0 {
			return nil, newError(DataCorrupted, "reserved index flag set")
		}
		// bit5 is_constraint (v50): only a unique index backs a UNIQUE constraint.
		if iflags&0b10_0000 != 0 && iflags&0b01 == 0 {
			return nil, newError(DataCorrupted, "a constraint index must be unique")
		}
		ikind, err := readU8(buf, pos) // v13: index_kind byte (0 = btree, 1 = GIN); v20: 2 = GiST
		if err != nil {
			return nil, err
		}
		if ikind > 2 {
			return nil, newError(DataCorrupted, "unsupported index kind")
		}
		// bit6 has_opclass_deps (v86): only a GiST index (v88: or a GIN index) keys a host opclass.
		if iflags&0b100_0000 != 0 && indexKind(ikind) != indexGist && indexKind(ikind) != indexGin {
			return nil, newError(DataCorrupted, "a non-GiST index with host opclass dependencies")
		}
		hasPredicate := iflags&0b10 != 0
		depsAllowed := indexKind(ikind) == indexBtree
		switch indexKind(ikind) {
		case indexGin:
			if hasPredicate || slices.ContainsFunc(keys, func(k indexKey) bool { return k.Expr != nil }) {
				return nil, newError(DataCorrupted, "a GIN index cannot have a predicate or expression key")
			}
		case indexGist:
			if iflags&1 != 0 {
				return nil, newError(DataCorrupted, "a GiST index cannot be unique")
			}
			depsAllowed = hasPredicate
			for _, key := range keys {
				if key.Expr == nil {
					continue
				}
				ty, err := readGistExpressionType(buf, pos, ld)
				if err != nil {
					return nil, err
				}
				key.Expr.GistType = &ty
				depsAllowed = true
			}
		}
		// v27: the partial-index predicate canonical text follows index_root_page (bit1 set) — re-parse
		// it; text this binary cannot parse is kept, unparsed (spec/design/unparsable-definitions.md).
		var predicate *indexKeyExpr
		if hasPredicate {
			text, perr := readString(buf, pos)
			if perr != nil {
				return nil, perr
			}
			expr, perr := parseExpression(text)
			if perr != nil {
				expr = exprNode{}
			}
			predicate = &indexKeyExpr{ExprText: text, Expr: expr, Unparsed: perr != nil}
		}
		// v31: the host-function dependency list follows the predicate when bit2 is set
		// (extensibility.md §8.1). Only a btree index or a GiST index carries one: a partial one's
		// predicate, or (v87) the host operators of the exclusion it backs, checked with the table.
		hasHostDeps := iflags&0b100 != 0
		if hasHostDeps && !depsAllowed && indexKind(ikind) != indexGist {
			return nil, newError(DataCorrupted, "a non-btree index cannot have host-function dependencies")
		}
		var hostDeps []hostFuncDep
		if hasHostDeps {
			if hostDeps, err = readHostDeps(buf, pos, ld); err != nil {
				return nil, err
			}
		}
		timezoneDeps := timeZoneDeps{}
		if iflags&8 != 0 {
			if !depsAllowed {
				return nil, newError(DataCorrupted, "a non-btree index cannot have timezone dependencies")
			}
			dynamic, err := readU8(buf, pos)
			if err != nil {
				return nil, err
			}
			count, err := readU16(buf, pos)
			if err != nil {
				return nil, err
			}
			if dynamic > 1 || (dynamic == 0 && count == 0) {
				return nil, newError(DataCorrupted, "invalid timezone dependency header")
			}
			timezoneDeps.Dynamic = dynamic == 1
			for d := uint16(0); d < count; d++ {
				name, err := readString(buf, pos)
				if err != nil {
					return nil, err
				}
				version, err := readString(buf, pos)
				if err != nil {
					return nil, err
				}
				checksum, err := readU32(buf, pos)
				if err != nil {
					return nil, err
				}
				if name == "" || version == "" || (len(timezoneDeps.Zones) > 0 && timezoneDeps.Zones[len(timezoneDeps.Zones)-1].Name >= name) {
					return nil, newError(DataCorrupted, "invalid timezone dependency order or name/version")
				}
				timezoneDeps.Zones = append(timezoneDeps.Zones, timeZoneDep{Name: name, Version: version, Checksum: checksum})
			}
		}
		// v46: bit4 has_key_options — one option byte per key element (bit0 desc, bit1 nulls_first;
		// the rest reserved), B-tree only, and never all-default (the writer omits that list).
		var orders []keyOrder
		if iflags&0b1_0000 != 0 {
			if indexKind(ikind) != indexBtree {
				return nil, newError(DataCorrupted, "a non-btree index cannot have key options")
			}
			orders = make([]keyOrder, len(keys))
			allDefault := true
			for i := range orders {
				b, err := readU8(buf, pos)
				if err != nil {
					return nil, err
				}
				o, ok := keyOrderFromByte(b)
				if !ok {
					return nil, newError(DataCorrupted, "reserved index key option bit set")
				}
				orders[i] = o
				if !o.isDefault() {
					allDefault = false
				}
			}
			if allDefault {
				return nil, newError(DataCorrupted, "index key options are all default")
			}
		}
		// v86: bit6 has_opclass_deps — u16 count (≥ 1, ≤ the key count) ‖ per dependency a type
		// reference (no typmod) ‖ u16 opclass name ‖ u16 component ‖ u32 version.
		var opclassDeps []hostOpclassDep
		if iflags&0b100_0000 != 0 {
			n, err := readU16(buf, pos)
			if err != nil {
				return nil, err
			}
			if n == 0 || int(n) > len(keys) {
				return nil, newError(DataCorrupted, "invalid host opclass dependency count")
			}
			for d := uint16(0); d < n; d++ {
				ty, err := ld.readSig(buf, pos)
				if err != nil {
					return nil, err
				}
				name, err := readString(buf, pos)
				if err != nil {
					return nil, err
				}
				comp, err := readString(buf, pos)
				if err != nil {
					return nil, err
				}
				version, err := readU32(buf, pos)
				if err != nil {
					return nil, err
				}
				if !ty.isHost() || name == "" || comp == "" {
					return nil, newError(DataCorrupted, "invalid host opclass dependency")
				}
				opclassDeps = append(opclassDeps, hostOpclassDep{Type: ty, Opclass: name, ComponentID: comp, Version: version})
			}
		}
		indexes = append(indexes, indexDef{Name: iname, Keys: keys, Unique: iflags&0b01 != 0, Constraint: iflags&0b10_0000 != 0, Kind: indexKind(ikind), Predicate: predicate, HostDeps: hostDeps, TimezoneDeps: timezoneDeps, Orders: orders, OpclassDeps: opclassDeps})

	}
	// Foreign keys (v11): name + local ordinals + referenced table + referenced ordinals + the
	// actions byte, in the catalog's (name byte ascending) order — a reader trusts the
	// order. The local ordinals index THIS table; the referenced ordinals index the PARENT (whose
	// entry may be decoded later, so they are not cross-checked here — the writer keeps them
	// valid; a structurally impossible FK is rejected below).
	fkCount, err := readU16(buf, pos)
	if err != nil {
		return nil, err
	}
	foreignKeys := make([]foreignKey, 0, fkCount)
	for i := uint16(0); i < fkCount; i++ {
		fname, err := readString(buf, pos)
		if err != nil {
			return nil, err
		}
		lc, err := readU16(buf, pos)
		if err != nil {
			return nil, err
		}
		if lc == 0 {
			return nil, newError(DataCorrupted, "foreign key with no columns")
		}
		cols := make([]int, 0, lc)
		for j := uint16(0); j < lc; j++ {
			ord, err := readU16(buf, pos)
			if err != nil {
				return nil, err
			}
			if int(ord) >= len(columns) {
				return nil, newError(DataCorrupted, "invalid foreign-key column ordinal")
			}
			cols = append(cols, int(ord))
		}
		refTable, err := readString(buf, pos)
		if err != nil {
			return nil, err
		}
		rc, err := readU16(buf, pos)
		if err != nil {
			return nil, err
		}
		if rc != lc {
			return nil, newError(DataCorrupted, "foreign-key referencing/referenced column count mismatch")
		}
		refCols := make([]int, 0, rc)
		for j := uint16(0); j < rc; j++ {
			ord, err := readU16(buf, pos)
			if err != nil {
				return nil, err
			}
			refCols = append(refCols, int(ord))
		}
		actions, err := readU8(buf, pos)
		if err != nil {
			return nil, err
		}
		if actions&0b1000_0000 != 0 {
			return nil, newError(DataCorrupted, "reserved foreign-key action bit set")
		}
		onDelete, err := fkActionFromCode(actions & 0b111)
		if err != nil {
			return nil, err
		}
		onUpdate, err := fkActionFromCode((actions >> 3) & 0b111)
		if err != nil {
			return nil, err
		}
		foreignKeys = append(foreignKeys, foreignKey{
			Name:       fname,
			Columns:    cols,
			RefTable:   refTable,
			RefColumns: refCols,
			MatchFull:  actions&0b100_0000 != 0,
			OnDelete:   onDelete,
			OnUpdate:   onUpdate,
		})
	}
	// EXCLUDE constraints (v21): name + backing GiST index name + the (column ordinal, operator)
	// element vector, in name order (spec/design/gist.md §7/§8).
	excCount, err := readU16(buf, pos)
	if err != nil {
		return nil, err
	}
	exclusions := make([]exclusionConstraint, 0, excCount)
	for i := uint16(0); i < excCount; i++ {
		ename, err := readString(buf, pos)
		if err != nil {
			return nil, err
		}
		iname, err := readString(buf, pos)
		if err != nil {
			return nil, err
		}
		ec, err := readU16(buf, pos)
		if err != nil {
			return nil, err
		}
		if ec == 0 {
			return nil, newError(DataCorrupted, "exclusion constraint with no elements")
		}
		elements := make([]exclusionElement, 0, ec)
		for j := uint16(0); j < ec; j++ {
			ord, err := readU16(buf, pos)
			if err != nil {
				return nil, err
			}
			if int(ord) >= len(columns) {
				return nil, newError(DataCorrupted, "invalid exclusion-constraint column ordinal")
			}
			opb, err := readU8(buf, pos)
			if err != nil {
				return nil, err
			}
			op, err := exclusionOpFromCode(opb)
			if err != nil {
				return nil, err
			}
			el := exclusionElement{Column: int(ord), Op: op}
			if op == exclHost {
				// v87: u16 symbol ‖ the right operand's type reference.
				if el.Symbol, err = readString(buf, pos); err != nil {
					return nil, err
				}
				if el.Symbol == "" {
					return nil, newError(DataCorrupted, "an exclusion-constraint host operator with no symbol")
				}
				if el.Right, err = ld.readSig(buf, pos); err != nil {
					return nil, err
				}
			}
			elements = append(elements, el)
		}
		exclusions = append(exclusions, exclusionConstraint{Name: ename, Index: iname, Elements: elements})
	}
	var sym symChainRef
	if leafSymCol {
		if sym.first, err = readPageRef(buf, pos, pcap); err != nil {
			return nil, err
		}
		if sym.length, err = readU32(buf, pos); err != nil {
			return nil, err
		}
		if (sym.first.page == 0) != (sym.length == 0) {
			return nil, newError(DataCorrupted, "symbol-table chain and its length disagree")
		}
	}
	return &catTable{Name: name, Columns: columns, PK: pk, Checks: checks, Indexes: indexes, ForeignKeys: foreignKeys, Exclusions: exclusions, symChain: sym}, nil
}

// readValueLazy reads one value (column c of a table with the shared resolved types) lazily
// (spec/design/large-values.md §14): inline-plain and NULL decode as today, but an
// external/compressed form becomes an unfetchedValue reference holding exactly the record's pointer
// fields — no chain read, no decompression. Every deferred reference is stamped with its
// resolution handles (types+c always, paging on the external forms — bplus-reshape.md §5, B4) so
// it can self-resolve at the evaluator's column access. The scan layer resolves the references
// for the columns a query touches (resolveUnfetched); a commit writes the rest from their stored
// bytes, keeping their chains (large-values.md §15); a touched-set miss resolves on demand
// (resolveUnfetchedSelf).
func readValueLazy(types []colType, c int, buf []byte, pos *int, pcap pageCap, paging *sharedPaging) (Value, error) {
	return readValueLazyInto(types, c, buf, pos, pcap, paging, nil)
}

func deferredValue(scratch *unfetchedValue, u unfetchedValue) Value {
	if scratch == nil {
		scratch = new(unfetchedValue)
	}
	*scratch = u
	return Value{kind: valUnfetched, ref: scratch}
}

func readValueLazyInto(types []colType, c int, buf []byte, pos *int, pcap pageCap, paging *sharedPaging, scratch *unfetchedValue) (Value, error) {
	ty := types[c]
	tag, err := readU8(buf, pos)
	if err != nil {
		return Value{}, err
	}
	switch tag {
	case 0x00:
		// A present inline value (lazy-record.md §12, L3): a variable-length / structured body (the
		// isSpillable set — §6) is DEFERRED as an unfetchedValue (Form 0x00) referencing the shared page
		// block — FORM (a), zero-copy (§5a): keep the span as a SLICE of the faulted page block
		// instead of copying it. A Go slice keeps its backing array alive under GC, so the leaf's one
		// page block stays resident and is shared by every deferred value in it (the scan-emit clone
		// is then a slice-header copy, never a byte copy) — resident leaf memory tracks ≈ pageSize,
		// the honest buffer-pool bound (§9). The block is read fresh per fault (blockstore.readAt)
		// and never mutated after decode (copy-on-write commits write new pages), so the view is
		// stable. A fixed-width scalar is decoded eagerly (deferring it buys nothing — §6).
		// resolveUnfetched reconstructs a touched one from the span, byte-identically (readInlineBody
		// in construct mode).
		if stringPayload(ty) {
			// A leaf stores an inline string as tag 0x05 and its bytes (format.md "Leaf node").
			return Value{}, newError(DataCorrupted, "length-prefixed inline form on a string column of a leaf")
		}
		if isSpillable(ty) {
			span, err := inlineBodySpan(ty, buf, pos)
			if err != nil {
				return Value{}, err
			}
			return deferredValue(scratch, unfetchedValue{Form: 0x00, Comp: span, types: types, typeIdx: c}), nil
		}
		return readInlineBody(ty, buf, pos, decodeConstruct)
	case tagInlineBare:
		// An inline string stored without its length: the rest of the span is the payload
		// (leaf_narrow.go). Deferred like the 0x00 form, as a view of the page.
		if !stringPayload(ty) {
			return Value{}, newError(DataCorrupted, "bare inline form on a non-string column")
		}
		span := buf[*pos:]
		*pos = len(buf)
		return deferredValue(scratch, unfetchedValue{Form: 0x00, Comp: span, bare: true, types: types, typeIdx: c}), nil
	case 0x01:
		return NullValue(), nil
	case tagExternal:
		first, err := readU32(buf, pos)
		if err != nil {
			return Value{}, err
		}
		length, err := readU32(buf, pos)
		if err != nil {
			return Value{}, err
		}
		ref, err := readPointerTag(buf, pos, first, pcap)
		if err != nil {
			return Value{}, err
		}
		return deferredValue(scratch, unfetchedValue{Form: tagExternal, FirstPage: first, firstTag: ref.tag, StoredLen: length, types: types, typeIdx: c, paging: paging}), nil
	case tagInlineComp:
		rawLen, err := readU32(buf, pos)
		if err != nil {
			return Value{}, err
		}
		compLen, err := readU16(buf, pos)
		if err != nil {
			return Value{}, err
		}
		compSlice, err := take(buf, pos, int(compLen))
		if err != nil {
			return Value{}, err
		}
		// The scratch reader can borrow the compressed span from the leaf.
		comp := compSlice
		if scratch == nil {
			comp = make([]byte, len(compSlice))
			copy(comp, compSlice)
		}
		return deferredValue(scratch, unfetchedValue{Form: tagInlineComp, RawLen: rawLen, Comp: comp, types: types, typeIdx: c}), nil
	case tagExternalComp:
		first, err := readU32(buf, pos)
		if err != nil {
			return Value{}, err
		}
		stored, err := readU32(buf, pos)
		if err != nil {
			return Value{}, err
		}
		rawLen, err := readU32(buf, pos)
		if err != nil {
			return Value{}, err
		}
		ref, err := readPointerTag(buf, pos, first, pcap)
		if err != nil {
			return Value{}, err
		}
		return deferredValue(scratch, unfetchedValue{Form: tagExternalComp, FirstPage: first, firstTag: ref.tag, StoredLen: stored, RawLen: rawLen, types: types, typeIdx: c, paging: paging}), nil
	default:
		return Value{}, newError(DataCorrupted, "invalid value presence tag")
	}
}

// resolveUnfetched materializes an unfetched reference into its plain Value
// (spec/design/large-values.md §14): gather the overflow chain through fetch for an external
// form, decompress a compressed one, and reconstruct by column type. Decompression errors are
// data_corrupted, surfaced only when the value is actually touched.
func resolveUnfetched(ty colType, u *unfetchedValue, fetch func(pageRef) ([]byte, error), pcap pageCap) (Value, error) {
	var sink []uint32
	switch u.Form {
	case 0x00:
		// Inline-deferred (lazy-record.md §5b, L2): the bytes are already owned — no chain read, no
		// decompression. Re-run the decoder over the captured span in construct mode.
		if u.lazy != nil && u.lazy.kind == regionArr {
			return u.lazy.arrValue(u.lazyIdx) // decoded alone from the page
		}
		body, err := u.bodyErr()
		if err != nil {
			return Value{}, err
		}
		if u.bare {
			return valueFromPayload(ty, body)
		}
		p := 0
		return readInlineBody(ty, body, &p, decodeConstruct)
	case tagExternal:
		if stringPayload(ty) {
			// Gather a text / bytea / json chain straight into the value's string.
			var b strings.Builder
			b.Grow(min(int(u.StoredLen), decodePreallocCap))
			if err := walkOverflowChain(u.first(), int(u.StoredLen), fetch, pcap, &sink, func(slab []byte) { b.Write(slab) }); err != nil {
				return Value{}, err
			}
			return valueFromStringPayload(ty, b.String())
		}
		payload, err := readOverflowChain(u.first(), int(u.StoredLen), fetch, pcap, &sink)
		if err != nil {
			return Value{}, err
		}
		return valueFromPayload(ty, payload)
	case tagInlineComp, tagExternalComp:
		// A string carrier takes an owned copy in valueFromPayload, so
		// neither temporary buffer has to escape the read. Keep larger
		// values and decoders that may share their input out of the pool.
		var buf *compressedScratch
		var raw []byte
		if stringPayload(ty) && u.RawLen <= decodePreallocCap && u.StoredLen <= decodePreallocCap {
			buf = compressedScratchPool.Get().(*compressedScratch)
			defer compressedScratchPool.Put(buf)
			raw = buf.raw
		}
		payload, err := u.decompressInto(raw, fetch, pcap, buf)
		if err != nil {
			return Value{}, err
		}
		if buf != nil {
			buf.raw = payload
		}
		return valueFromPayload(ty, payload)
	default:
		return Value{}, newError(DataCorrupted, "invalid unfetched value form")
	}
}

// No reference to a page, snapshot or caller survives returning this
// bounded scratch to the pool. A large chain can outgrow visited locally.
type compressedScratch struct {
	raw, chain []byte
	visited    [8]uint32
}

var compressedScratchPool = sync.Pool{New: func() any { return new(compressedScratch) }}

func (u *unfetchedValue) readChain(fetch func(pageRef) ([]byte, error), pcap pageCap, buf *compressedScratch) ([]byte, error) {
	var chain []byte
	var visited []uint32
	if buf != nil {
		chain, visited = buf.chain, buf.visited[:0]
	}
	payload, err := readOverflowChainInto(chain, u.first(), int(u.StoredLen), fetch, pcap, &visited)
	if buf != nil && err == nil {
		buf.chain = payload
	}
	return payload, err
}

// Only the compressed input uses buf. A retained column can own the
// decompressed output by supplying a nil destination.
func (u *unfetchedValue) decompressInto(dst []byte, fetch func(pageRef) ([]byte, error), pcap pageCap, buf *compressedScratch) ([]byte, error) {
	comp := u.Comp
	if u.Form == tagExternalComp {
		var err error
		comp, err = u.readChain(fetch, pcap, buf)
		if err != nil {
			return nil, err
		}
	}
	return lz4DecompressInto(dst, comp, int(u.RawLen))
}

// A typed text spool accepts the same large payloads as valueFromPayload.
// No reference into a page or the compressed-input scratch escapes.
func (u *unfetchedValue) ownedLargeText() ([]byte, error) {
	var payload []byte
	var err error
	var reader *overflowReader
	if u.Form == tagExternal || u.Form == tagExternalComp {
		reader = u.paging.overflowReader()
		defer reader.release()
	}
	switch u.Form {
	case tagExternal:
		var visited []uint32
		payload, err = readOverflowChain(u.first(), int(u.StoredLen), reader.fetch, u.paging.cap(), &visited)
	case tagInlineComp:
		payload, err = lz4Decompress(u.Comp, int(u.RawLen))
	case tagExternalComp:
		var buf *compressedScratch
		if u.StoredLen <= decodePreallocCap {
			buf = compressedScratchPool.Get().(*compressedScratch)
			defer compressedScratchPool.Put(buf)
		}
		payload, err = u.decompressInto(nil, reader.fetch, u.paging.cap(), buf)
	default:
		return nil, newError(DataCorrupted, "invalid unfetched value form")
	}
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(payload) {
		return nil, newError(DataCorrupted, "non-UTF-8 text value")
	}
	if payload == nil {
		return []byte{}, nil // present empty text
	}
	return payload, nil
}

// Inline values never need a page. Both external forms gather their
// bytes before the reader releases its private page.
func (s *sharedPaging) resolveStored(ty colType, u *unfetchedValue, pcap pageCap) (Value, error) {
	if u.Form != tagExternal && u.Form != tagExternalComp {
		return resolveUnfetched(ty, u, nil, pcap)
	}
	reader := s.overflowReader()
	defer reader.release()
	return resolveUnfetched(ty, u, reader.fetch, pcap)
}

// resolveUnfetchedSelf resolves a deferred value FROM ITS OWN CARRIED HANDLES — the B4
// demand-fault backstop (bplus-reshape.md §5/§6): the evaluator's column access calls this when
// the static touched set missed a value, so a prediction miss is a deterministic on-demand fetch —
// never a NULL-fold, never wrong rows. The fetch is deliberately UNMETERED (metering it would make
// cost depend on prediction quality rather than the spec'd static set — §6); the touched set stays
// the cost basis + prefetch hint. A spill-run-file reload carries the nil sentinel handles
// (spill.go — it rides the sort output unread by contract), so touching one stays the loud pre-B4
// poison.
func resolveUnfetchedSelf(u *unfetchedValue) (Value, error) {
	if u.types == nil {
		panic("BUG: unfetched large value escaped the storage layer (spill pass-through)")
	}
	ty := u.types[u.typeIdx]
	switch u.Form {
	case 0x00, tagInlineComp:
		// Inline forms own their bytes — no pager involved (resolveUnfetched never calls fetch).
		return resolveUnfetched(ty, u, nil, pageCap{})
	default:
		// A deferred external value is reachable only through a snapshot whose stores hold the
		// paging pointer, so a stamped handle is always live while the value is observable.
		if u.paging == nil {
			panic("BUG: deferred external value carries no pager handle")
		}
		return u.paging.resolveStored(ty, u, u.paging.cap())
	}
}

// chainPages returns the page indices of the overflow chain carrying length payload bytes from
// first, following next_page hops and reading HEADERS only — no payload assembly, no
// decompression (spec/design/large-values.md §14). The open-time reachability walk marks live
// chains with this, so opening a file never materializes its large values.
func chainPages(first pageRef, length int, fetch func(pageRef) ([]byte, error), pcap pageCap) ([]uint32, error) {
	var out []uint32
	seen := map[uint32]bool{}
	gathered := 0
	p := first
	for gathered < length {
		if p.page == 0 {
			return nil, newError(DataCorrupted, "overflow chain ended before the value length")
		}
		if seen[p.page] {
			return nil, newError(DataCorrupted, "overflow chain revisits a page")
		}
		seen[p.page] = true
		out = append(out, p.page)
		block, err := fetch(p)
		if err != nil {
			return nil, err
		}
		pg, err := parsePage(block)
		if err != nil {
			return nil, err
		}
		if pg.pageType != pageOverflow {
			return nil, newError(DataCorrupted, "expected an overflow page")
		}
		next, slab, err := chainContent(pg, pcap)
		if err != nil {
			return nil, err
		}
		n := int(pg.itemCount)
		if n == 0 || n > len(slab) || gathered+n > length {
			return nil, newError(DataCorrupted, "overflow page slab out of range")
		}
		gathered += n
		p = next
	}
	return out, nil
}

// markChains adds the overflow chain pages a lazily-decoded row references to reached (the
// free-list reachability walk), via the header-only chainPages hop.
func markChains(row storedRow, fetch func(pageRef) ([]byte, error), pcap pageCap, reached map[uint32]bool) error {
	for _, v := range row {
		if v.kind != valUnfetched {
			continue
		}
		switch v.unfetched().Form {
		case tagExternal, tagExternalComp:
			pages, err := chainPages(v.unfetched().first(), int(v.unfetched().StoredLen), fetch, pcap)
			if err != nil {
				return err
			}
			for _, p := range pages {
				reached[p] = true
			}
		}
	}
	return nil
}

// readValue reads one value via the value codec (inverse of encodeValue). The presence tag is read
// first: 0x00 an inline body, 0x01 NULL, 0x02 an external pointer (u32 first_page + u32 len) whose
// payload is gathered from the overflow chain via fetch and reconstructed by type (large-values.md
// §12). Pages visited while following a chain are appended to *ovfOut for the free-list walk.
func readValue(ty colType, buf []byte, pos *int, fetch func(uint32) ([]byte, error), ovfOut *[]uint32) (Value, error) {
	tag, err := readU8(buf, pos)
	if err != nil {
		return Value{}, err
	}
	switch tag {
	case 0x00:
		return readInlineBody(ty, buf, pos, decodeConstruct)
	case 0x01:
		return NullValue(), nil
	case tagExternal:
		first, err := readU32(buf, pos)
		if err != nil {
			return Value{}, err
		}
		length, err := readU32(buf, pos)
		if err != nil {
			return Value{}, err
		}
		if fetch == nil {
			return Value{}, newError(DataCorrupted, "external value with no overflow reader")
		}
		payload, err := readOverflowChain(plainRef(first), int(length), plainFetch(fetch), pageCap{}, ovfOut)
		if err != nil {
			return Value{}, err
		}
		return valueFromPayload(ty, payload)
	case tagInlineComp:
		rawLen, err := readU32(buf, pos)
		if err != nil {
			return Value{}, err
		}
		compLen, err := readU16(buf, pos)
		if err != nil {
			return Value{}, err
		}
		comp, err := take(buf, pos, int(compLen))
		if err != nil {
			return Value{}, err
		}
		payload, err := lz4Decompress(comp, int(rawLen))
		if err != nil {
			return Value{}, err
		}
		return valueFromPayload(ty, payload)
	case tagExternalComp:
		first, err := readU32(buf, pos)
		if err != nil {
			return Value{}, err
		}
		stored, err := readU32(buf, pos)
		if err != nil {
			return Value{}, err
		}
		rawLen, err := readU32(buf, pos)
		if err != nil {
			return Value{}, err
		}
		if fetch == nil {
			return Value{}, newError(DataCorrupted, "external value with no overflow reader")
		}
		comp, err := readOverflowChain(plainRef(first), int(stored), plainFetch(fetch), pageCap{}, ovfOut)
		if err != nil {
			return Value{}, err
		}
		payload, err := lz4Decompress(comp, int(rawLen))
		if err != nil {
			return Value{}, err
		}
		return valueFromPayload(ty, payload)
	default:
		return Value{}, newError(DataCorrupted, "invalid value presence tag")
	}
}

// decodeMode selects whether the value decoder CONSTRUCTS each leaf Value (decodeConstruct) or
// merely ADVANCES the cursor past its body (decodeSkip) — spec/design/lazy-record.md §6. Both modes
// run the identical cursor-advancing reads (the same length / tag / count reads and the same
// recursion), so a skip walk finds every column boundary identically to a construct decode by
// construction: the zero-drift property the lazy-record reshape rests on. Skip omits only the
// expensive leaf construction (the string copy + UTF-8 validation, the Decimal, the JSONNode /
// []Value tree) and the content validation bundled with it; fixed-width scalars are cheap and stay
// eager either way (§6). A skip-mode return is an unobserved placeholder — callers use only the
// advanced cursor (see inlineBodySpan).
type decodeMode int

const (
	decodeConstruct decodeMode = iota
	decodeSkip
)

// constructs reports whether the mode builds the Value (decodeConstruct) rather than only advancing
// past it (decodeSkip).
func (m decodeMode) constructs() bool { return m == decodeConstruct }

// readInlineBody reads the present-value body (after a 0x00 tag) for any ColType: a scalar via
// readInlineScalar, or a composite via readCompositeBody (spec/design/composite.md §4). mode selects
// construct vs. skip (decodeMode).
func readInlineBody(ty colType, buf []byte, pos *int, mode decodeMode) (Value, error) {
	if ty.Elem != nil {
		return readArrayBody(ty, buf, pos, mode)
	}
	if ty.RangeElem != nil {
		return readRangeBody(*ty.RangeElem, buf, pos, mode)
	}
	if ty.Composite {
		return readCompositeBody(ty, buf, pos, mode)
	}
	if ty.Enum != nil {
		return readEnumBody(ty.Enum, buf, pos, mode)
	}
	if ty.DecSlot != 0 {
		// A fixed-width decimal slot: the unscaled integer, read at the column's scale (format.md
		// v51; a decimal_io host column's from v89, wrapped in its type). Every bit pattern is a
		// value, as for an integer column.
		vb, err := take(buf, pos, int(ty.DecSlot))
		if err != nil {
			return Value{}, err
		}
		return slotDecimal(&ty, fixedDecimalValue(vb, ty.DecScale)), nil
	}
	if ty.Host != nil {
		return readHostUse(ty.Host, ty.Scalar, ty.hostWidth, buf, pos, mode)
	}
	return readInlineScalar(ty.Scalar, buf, pos, mode)
}

// readHostDefault reads a host column's constant default (host-types.md §8): its class's value
// codec, decoded to the class's built-in carrier value (an integer, a boolean, or the body as a bytea) until
// bindHostDefault tags it with the bound type. A bytes(n) body is n bytes, never compressed.
func readHostDefault(ref *hostTypeRef, buf []byte, pos *int) (Value, error) {
	c := hostClassOfCode[ref.ClassCode]
	if c != layoutBytes {
		st := hostClassCarrier(c)
		var sink []uint32
		return readValue(scalarColType(st), buf, pos, nil, &sink)
	}
	tag, err := readU8(buf, pos)
	if err != nil {
		return Value{}, err
	}
	switch tag {
	case 0x01:
		return NullValue(), nil
	case 0x00:
		b, err := take(buf, pos, int(ref.Width))
		if err != nil {
			return Value{}, err
		}
		return ByteaValue(b), nil
	}
	return Value{}, newError(DataCorrupted, "invalid host column default tag")
}

// bindHostDefault tags readHostDefault's carrier value with the column's bound host type.
func bindHostDefault(e *hostTypeEntry, v Value) Value {
	switch v.kind {
	case ValInt, ValBool:
		return hostIntValueOf(e, v.num)
	case ValFloat32, ValFloat64, ValDecimal, ValInterval, ValJSONB:
		// A float, decimal, interval or jsonb class's value, carrying a host type.
		if e.carriesClass() {
			return hostClassValueOf(e, v)
		}
	case ValHost:
		// The body as read (a bytea value), under the bound type.
		if body, ok := v.ref.(string); ok {
			return hostValueOf(e, body)
		}
	}
	return v
}

// readHostInline decodes a host value's present inline body by the class its use stores in
// (host-types.md §8; ty's carrier scalar and width, layout-classes.md §13.7 7i): an integer class's
// as the integer of its width, a bool class's as a boolean's byte, a bytes(n) class's as its n raw
// bytes, a varbytes class's as a bytea body; each carrying the type in its registered form.
func readHostInline(ty *colType, buf []byte, pos *int, mode decodeMode) (Value, error) {
	return readHostUse(ty.Host, ty.Scalar, ty.hostWidth, buf, pos, mode)
}

// readHostUse is readHostInline over the use's parts: e the type, carrier and width its use's class.
func readHostUse(e *hostTypeEntry, carrier scalarType, width uint8, buf []byte, pos *int, mode decodeMode) (Value, error) {
	if e == byteaHostType {
		// The preloaded bytea: its length-prefixed body under its constant id.
		return readByteaBody(buf, pos, mode)
	}
	if e == uuidHostType {
		// The preloaded uuid, the most-read host value: its 16 bytes under its constant id.
		b, err := take(buf, pos, 16)
		if err != nil || !mode.constructs() {
			return NullValue(), err
		}
		return Value{kind: ValHost, num: uuidHostID, ref: string(b)}, nil
	}
	c := carrierClass(carrier)
	if carriedClass(c) {
		// The jsonb class's tagged-node tree, the interval class's three fields, a float's bits or a
		// decimal's body: the built-in's inline value (ValJSONB, ValInterval, …), as the class's
		// carrier reads it (builtin-registration.md §3.6 item 5), a host type's carrying the type
		// (§7 step 6c item 6d).
		v, err := readInlineScalar(carrier, buf, pos, mode)
		if err != nil || !e.carriesClass() || !mode.constructs() {
			return v, err
		}
		return hostClassValueOf(e, v), nil
	}
	if c == layoutBytes {
		b, err := take(buf, pos, int(width))
		if err != nil || !mode.constructs() {
			return NullValue(), err
		}
		return hostValueOf(e, string(b)), nil
	}
	if layoutClasses[c].integer {
		v, err := readInlineScalar(carrier, buf, pos, mode)
		if err != nil || v.kind != ValInt {
			return v, err
		}
		return storedIntValueOf(e, v.num)
	}
	if c == layoutBool {
		// A bool class's one-byte body, as a boolean's (host-types.md §8).
		v, err := readInlineScalar(scalarBool, buf, pos, mode)
		if err != nil || v.kind != ValBool {
			return v, err
		}
		return hostIntValueOf(e, v.num), nil
	}
	// varbytes: a bytea body (readInlineScalar builds the preloaded bytea's value), under e.
	v, err := readInlineScalar(carrierVarbytes, buf, pos, mode)
	if err != nil || v.kind != ValHost || e == byteaHostType {
		return v, err
	}
	if e.inline {
		// A string-valued inline type's body (json's): its inline value, UTF-8 checked.
		return storedHostValue(e, v.str())
	}
	v.num = e.internID()
	return v, nil
}

// readByteaBody decodes a present bytea body (varint length, then the bytes) as a value of the preloaded
// bytea type; NULL when mode only skips.
func readByteaBody(buf []byte, pos *int, mode decodeMode) (Value, error) {
	bb, err := takeVarbytes(buf, pos)
	if err != nil {
		return Value{}, err
	}
	if !mode.constructs() {
		return NullValue(), nil // skip: no copy
	}
	// ByteaValue copies the bytes into a string, so the value owns its content.
	return ByteaValue(bb), nil
}

// decodeFixedDecimalSlot is the unscaled integer a fixed-width decimal slot holds — the i16/i32/i64
// body of len(vb) bytes (big-endian, sign bit flipped).
func decodeFixedDecimalSlot(vb []byte) int64 {
	switch len(vb) {
	case 2:
		return int64(int16(binary.BigEndian.Uint16(vb) ^ 0x8000))
	case 4:
		return int64(int32(binary.BigEndian.Uint32(vb) ^ 0x8000_0000))
	}
	return int64(binary.BigEndian.Uint64(vb) ^ 0x8000_0000_0000_0000)
}

// inlineBodySpan walks a present inline value body in decodeSkip and returns its byte span WITHOUT
// constructing the value (spec/design/lazy-record.md §6). The caller has already consumed the 0x00
// present tag; this advances *pos past the body exactly as readInlineBody in construct mode would —
// the same length reads, tag dispatch, and recursion — so the returned span equals the bytes a
// construct decode consumes, by construction (the zero-drift property). L2 will use this to defer an
// inline value as its compact on-disk bytes; at L1 it is the seam, exercised by the cross-check
// test inlineBodySpanMatchesDecode.
func inlineBodySpan(ty colType, buf []byte, pos *int) ([]byte, error) {
	start := *pos
	if _, err := readInlineBody(ty, buf, pos, decodeSkip); err != nil {
		return nil, err
	}
	return buf[start:*pos], nil
}

// readRangeBody reads a range value's present body (after the 0x00 tag): inverse of encodeRangeBody
// (spec/design/ranges.md §4). Reads the flags byte; an EMPTY range stops there. Otherwise the finite
// lower bound (!LB_INF) then the finite upper bound (!UB_INF) are each read as the element's
// value-codec body (no presence tag). A reserved flag bit set is XX001.
func readRangeBody(elem colType, buf []byte, pos *int, mode decodeMode) (Value, error) {
	flags, err := readU8(buf, pos)
	if err != nil {
		return Value{}, err
	}
	if flags&^0x1f != 0 {
		return Value{}, newError(DataCorrupted, "range flags has a reserved bit set")
	}
	if flags&0x01 != 0 {
		if !mode.constructs() {
			return NullValue(), nil // skip-mode placeholder (no bounds follow)
		}
		return RangeValue(emptyRangeVal()), nil
	}
	lbInf := flags&0x02 != 0
	ubInf := flags&0x04 != 0
	// Each present bound is advanced past in both modes (the recursion is the cursor advance); only
	// construct mode keeps it.
	var lower, upper *Value
	if !lbInf {
		v, err := readInlineBody(elem, buf, pos, mode)
		if err != nil {
			return Value{}, err
		}
		if mode.constructs() {
			lower = &v
		}
	}
	if !ubInf {
		v, err := readInlineBody(elem, buf, pos, mode)
		if err != nil {
			return Value{}, err
		}
		if mode.constructs() {
			upper = &v
		}
	}
	if !mode.constructs() {
		return NullValue(), nil
	}
	// A stored range is canonical and non-empty, so finite bounds are ordered; the range operators
	// assume it.
	if lower != nil && upper != nil {
		if c := rangeElemCmp(*lower, *upper); c > 0 || (c == 0 && (flags&0x18 != 0x18)) {
			return Value{}, newError(DataCorrupted, "range bounds are out of order")
		}
	}
	return RangeValue(&RangeVal{
		Empty:    false,
		Lower:    lower,
		Upper:    upper,
		LowerInc: flags&0x08 != 0,
		UpperInc: flags&0x10 != 0,
	}), nil
}

// readArrayBody reads an array value's present body (after the 0x00 tag): inverse of
// encodeArrayBody (spec/design/array.md §4). Reads ndim/flags/per-dim (len, lb), then the optional
// null bitmap and the present element bodies (row-major). Accepts ndim 0 (empty) through 6 (MAXDIM);
// a higher ndim or an element-count overflow is XX001.
func readArrayBody(ty colType, buf []byte, pos *int, mode decodeMode) (Value, error) {
	if ty.Elem == nil {
		return Value{}, newError(DataCorrupted, "readArrayBody on a non-array type")
	}
	ndim, err := readU8(buf, pos)
	if err != nil {
		return Value{}, err
	}
	flags, err := readU8(buf, pos)
	if err != nil {
		return Value{}, err
	}
	if flags&^0x01 != 0 {
		return Value{}, newError(DataCorrupted, "array flags has a reserved bit set")
	}
	if ndim == 0 {
		if !mode.constructs() {
			return NullValue(), nil // skip-mode placeholder
		}
		// An empty array (ndim 0) — all-empty slices.
		return arrayValueOf(emptyArray()), nil
	}
	if ndim > 6 {
		return Value{}, newError(DataCorrupted, "array ndim exceeds the maximum of 6")
	}
	// dims/lbounds/bitmap are small and structural (n drives the loop, bitmap drives null handling),
	// so they are read in both modes — not the expensive leaf construction §6 skips.
	dims := make([]int, ndim)
	lbounds := make([]int32, ndim)
	n := 1
	for d := 0; d < int(ndim); d++ {
		ln, err := readU32(buf, pos)
		if err != nil {
			return Value{}, err
		}
		lb, err := readU32(buf, pos) // lower bound (i32 two's-complement)
		if err != nil {
			return Value{}, err
		}
		if ub := int64(int32(lb)) + int64(ln) - 1; ub > math.MaxInt32 || ub < math.MinInt32 {
			return Value{}, newError(DataCorrupted, "array dimension bounds out of range")
		}
		dims[d] = int(ln)
		lbounds[d] = int32(lb)
		n *= int(ln)
		if n < 0 || n > (1<<31) {
			return Value{}, newError(DataCorrupted, "array element count overflow")
		}
	}
	hasNulls := flags&0x01 != 0
	var bitmap []byte
	if hasNulls {
		bitmap, err = take(buf, pos, (n+7)/8)
		if err != nil {
			return Value{}, err
		}
	}
	var elems []Value
	if mode.constructs() {
		elems = make([]Value, 0, min(n, decodePreallocCap))
	}
	for i := 0; i < n; i++ {
		if hasNulls && bitmap[i/8]&(0x80>>uint(i%8)) != 0 {
			if mode.constructs() {
				elems = append(elems, NullValue())
			}
		} else {
			v, err := readInlineBody(*ty.Elem, buf, pos, mode) // advance in both modes
			if err != nil {
				return Value{}, err
			}
			if mode.constructs() {
				elems = append(elems, v)
			}
		}
	}
	if !mode.constructs() {
		return NullValue(), nil
	}
	return arrayValueOf(&ArrayVal{Dims: dims, Lbounds: lbounds, Elements: elems}), nil
}

// readCompositeBody reads a composite value's present body (after the 0x00 tag): the null bitmap then
// each present field's body in declaration order (inverse of encodeCompositeBody,
// spec/design/composite.md §4). A field whose bitmap bit is set is NULL and consumes no body bytes;
// otherwise its body is read recursively (no per-field presence tag).
func readCompositeBody(ty colType, buf []byte, pos *int, mode decodeMode) (Value, error) {
	if !ty.Composite {
		return Value{}, newError(DataCorrupted, "readCompositeBody on a non-composite type")
	}
	nbytes := (len(ty.Fields) + 7) / 8
	bitmap, err := take(buf, pos, nbytes) // structural — drives null handling
	if err != nil {
		return Value{}, err
	}
	var vals []Value
	if mode.constructs() {
		vals = make([]Value, len(ty.Fields))
	}
	for i := range ty.Fields {
		if bitmap[i/8]&(0x80>>uint(i%8)) != 0 {
			if mode.constructs() {
				vals[i] = NullValue()
			}
		} else {
			v, err := readInlineBody(ty.Fields[i].Type, buf, pos, mode) // advance in both modes
			if err != nil {
				return Value{}, err
			}
			if mode.constructs() {
				vals[i] = v
			}
		}
	}
	if !mode.constructs() {
		return NullValue(), nil
	}
	return CompositeValue(vals), nil
}

// readEnumBody reads an enum value's present body (format.md v57): sort_key_len u8 ‖ sort key,
// mapped to the type's shared label entry. A key no label of the type has is XX001.
func readEnumBody(t *enumType, buf []byte, pos *int, mode decodeMode) (Value, error) {
	n, err := readU8(buf, pos)
	if err != nil {
		return Value{}, err
	}
	key, err := take(buf, pos, int(n))
	if err != nil {
		return Value{}, err
	}
	entry := t.byKey(key)
	if entry == nil {
		return Value{}, newError(DataCorrupted, "a stored value names no label of enum "+t.Name)
	}
	if !mode.constructs() {
		return NullValue(), nil
	}
	return enumValue(entry), nil
}

// readInlineScalar reads the present-value body of a SCALAR (after a 0x00 tag): a fixed-width integer,
// a varint length + UTF-8 bytes for text, a single bool-byte, the decimal body, etc. (format.md *Value
// codec*).
func readInlineScalar(ty scalarType, buf []byte, pos *int, mode decodeMode) (Value, error) {
	switch {
	case ty.IsTextLike():
		sb, err := takeVarbytes(buf, pos)
		if err != nil {
			return Value{}, err
		}
		if !mode.constructs() {
			return NullValue(), nil // skip: no copy, no UTF-8 validation (lazy-record.md §6)
		}
		if !utf8.Valid(sb) {
			return Value{}, newError(DataCorrupted, "non-UTF-8 text value")
		}
		if ty.IsBpchar() {
			return bpcharValue(string(sb)), nil
		}
		return TextValue(string(sb)), nil
	case ty.IsBool():
		// Fixed-width (1 byte) — decoded eagerly even on the lazy path (§6); the validity check is
		// cheap and harmless in either mode.
		b, err := readU8(buf, pos)
		if err != nil {
			return Value{}, err
		}
		switch b {
		case 0x00:
			return BoolValue(false), nil
		case 0x01:
			return BoolValue(true), nil
		default:
			return Value{}, newError(DataCorrupted, "invalid boolean value byte")
		}
	case ty.IsDecimal():
		return decodeDecimalBody(buf, pos, mode)
	case ty.isVarbytesCarrier():
		return readByteaBody(buf, pos, mode)
	case ty.isJsonbCarrier():
		// jsonb: the self-delimiting tagged-node tree (spec/design/json.md §2).
		node, err := decodeJsonbBody(buf, pos, mode)
		if err != nil {
			return Value{}, err
		}
		if !mode.constructs() {
			return NullValue(), nil // skip: tree walked, not built
		}
		return JSONBValue(node), nil
	case ty == carrierBytes:
		// A bytes(n) use decodes through readHostUse (its entry and width are the colType's). Must
		// branch before the integer path — DecodeInt would sign-flip.
		panic("BUG: a bytes(n) use decodes through readHostUse")
	case ty.IsFloat64():
		// Fixed 8 raw IEEE bytes big-endian, no length prefix. Branch before the integer path —
		// DecodeInt would sign-flip. Bits are reconstructed verbatim (spec/design/float.md §10).
		vb, err := take(buf, pos, 8)
		if err != nil {
			return Value{}, err
		}
		bits := uint64(vb[0])<<56 | uint64(vb[1])<<48 | uint64(vb[2])<<40 | uint64(vb[3])<<32 |
			uint64(vb[4])<<24 | uint64(vb[5])<<16 | uint64(vb[6])<<8 | uint64(vb[7])
		return Value{kind: ValFloat64, num: int64(bits)}, nil
	case ty.IsFloat32():
		vb, err := take(buf, pos, 4)
		if err != nil {
			return Value{}, err
		}
		bits := uint32(vb[0])<<24 | uint32(vb[1])<<16 | uint32(vb[2])<<8 | uint32(vb[3])
		return Value{kind: ValFloat32, num: int64(bits)}, nil
	case ty.IsInterval():
		// Fixed 16-byte body: i32 months + i32 days + i64 micros, big-endian (no sign-flip).
		mb, err := take(buf, pos, 4)
		if err != nil {
			return Value{}, err
		}
		db, err := take(buf, pos, 4)
		if err != nil {
			return Value{}, err
		}
		ub, err := take(buf, pos, 8)
		if err != nil {
			return Value{}, err
		}
		months := int32(uint32(mb[0])<<24 | uint32(mb[1])<<16 | uint32(mb[2])<<8 | uint32(mb[3]))
		days := int32(uint32(db[0])<<24 | uint32(db[1])<<16 | uint32(db[2])<<8 | uint32(db[3]))
		micros := int64(uint64(ub[0])<<56 | uint64(ub[1])<<48 | uint64(ub[2])<<40 | uint64(ub[3])<<32 |
			uint64(ub[4])<<24 | uint64(ub[5])<<16 | uint64(ub[6])<<8 | uint64(ub[7]))
		return IntervalValue(Interval{Months: months, Days: days, Micros: micros}), nil
	default:
		vb, err := take(buf, pos, ty.WidthBytes())
		if err != nil {
			return Value{}, err
		}
		return IntValue(decodeInt(ty, vb)), nil
	}
}

// decodeDecimalBody decodes a decimal value's body — flags (sign), u16 scale, u16 ndigits, then that
// many base-10^4 groups (format.md). Shared by the inline path and by external reconstruction (a
// spilled decimal's chain payload is exactly this body — large-values.md §12).
func decodeDecimalBody(buf []byte, pos *int, mode decodeMode) (Value, error) {
	flags, err := readU8(buf, pos)
	if err != nil {
		return Value{}, err
	}
	scale, err := readU16(buf, pos)
	if err != nil {
		return Value{}, err
	}
	ndigits, err := readU16(buf, pos)
	if err != nil {
		return Value{}, err
	}
	// At most four groups (below 10^16): fold them into one integer straight from the buffer. A
	// short buffer or a bad group falls through to the loop below, which reports it exactly as before.
	if n := int(ndigits); mode.constructs() && n <= 4 && *pos+2*n <= len(buf) {
		var v uint64
		ok := true
		for i := 0; i < n; i++ {
			g := binary.BigEndian.Uint16(buf[*pos+2*i:])
			if g > 9999 {
				ok = false
				break
			}
			v = v*10_000 + uint64(g)
		}
		if ok {
			*pos += 2 * n
			return decimalValueU64(flags&1 != 0, uint32(scale), v), nil
		}
	}
	var groups []uint16
	var small [smallNbase4Groups]uint16 // a coefficient this short never leaves the stack
	if mode.constructs() {
		if int(ndigits) <= len(small) {
			groups = small[:ndigits]
		} else {
			groups = make([]uint16, ndigits)
		}
	}
	for i := 0; i < int(ndigits); i++ {
		g, err := readU16(buf, pos) // advance in both modes
		if err != nil {
			return Value{}, err
		}
		if g > 9999 {
			return Value{}, newError(DataCorrupted, "decimal digit group out of range")
		}
		if mode.constructs() {
			groups[i] = g
		}
	}
	if !mode.constructs() {
		return NullValue(), nil // skip-mode placeholder (no Decimal built)
	}
	return DecimalValue(decimalFromCodec(flags&1 != 0, uint32(scale), groups)), nil
}

// readOverflowChain gathers length bytes of an external value's payload by following its overflow
// chain from first (large-values.md §12): each page is page_type 4, carries itemCount payload bytes,
// and chains via nextPage (0 terminates). Every visited page is appended to *visited (the free-list
// reachability walk). fetch returns a page's full block by index.
func readOverflowChain(first pageRef, length int, fetch func(pageRef) ([]byte, error), pcap pageCap, visited *[]uint32) ([]byte, error) {
	return readOverflowChainInto(nil, first, length, fetch, pcap, visited)
}

func readOverflowChainInto(out []byte, first pageRef, length int, fetch func(pageRef) ([]byte, error), pcap pageCap, visited *[]uint32) ([]byte, error) {
	if initial := min(length, decodePreallocCap); cap(out) < initial {
		out = make([]byte, 0, initial)
	}
	out = out[:0]
	if err := walkOverflowChain(first, length, fetch, pcap, visited, func(slab []byte) { out = append(out, slab...) }); err != nil {
		return nil, err
	}
	return out, nil
}

// walkOverflowChain follows the chain from first, handing each page's slab to emit in order until
// length bytes have been emitted (readOverflowChain's checks; emit must not retain the slab).
func walkOverflowChain(first pageRef, length int, fetch func(pageRef) ([]byte, error), pcap pageCap, visited *[]uint32, emit func([]byte)) error {
	got := 0
	seen := map[uint32]bool{}
	p := first
	for got < length {
		if p.page == 0 {
			return newError(DataCorrupted, "overflow chain ended before the value length")
		}
		if seen[p.page] {
			return newError(DataCorrupted, "overflow chain revisits a page")
		}
		seen[p.page] = true
		*visited = append(*visited, p.page)
		block, err := fetch(p)
		if err != nil {
			return err
		}
		pg, err := parsePage(block)
		if err != nil {
			return err
		}
		if pg.pageType != pageOverflow {
			return newError(DataCorrupted, "expected an overflow page")
		}
		next, slab, err := chainContent(pg, pcap)
		if err != nil {
			return err
		}
		n := int(pg.itemCount)
		if n == 0 || n > len(slab) || got+n > length {
			return newError(DataCorrupted, "overflow page slab out of range")
		}
		emit(slab[:n])
		got += n
		p = next
	}
	return nil
}

// plainFetch adapts a page-index reader to the bound-pointer reader the chain walks take, for a
// single-value context (a catalog constant, a test), which is plaintext: its pointers carry no tag.
func plainFetch(fetch func(uint32) ([]byte, error)) func(pageRef) ([]byte, error) {
	if fetch == nil {
		return nil
	}
	return func(r pageRef) ([]byte, error) { return fetch(r.page) }
}

// decodePreallocCap bounds a capacity hint taken from a stored length or count. The stored value is
// only validated as the bytes behind it are read, so trusting it up front would let one corrupt field
// size an allocation of gigabytes; past the cap, buffers grow as the data actually arrives.
const decodePreallocCap = 1 << 16

// maxTreeDepth bounds the recursive walks over a stored B-tree or GiST tree (root = depth 1). A real
// tree is far shallower, even with the occasional 0-key interior; the bound keeps a forged chain of
// interiors from exhausting a fixed native stack, and every core stops at the same depth.
const maxTreeDepth = 256

// --- bounds-checked big-endian readers over a payload cursor ---

func take(buf []byte, pos *int, n int) ([]byte, error) {
	// n comes from a stored length; a huge one converts negative, and *pos+n could wrap.
	if n < 0 || n > len(buf)-*pos {
		return nil, newError(DataCorrupted, "unexpected end of page data")
	}
	s := buf[*pos : *pos+n]
	*pos += n
	return s, nil
}

func readU8(buf []byte, pos *int) (byte, error) {
	s, err := take(buf, pos, 1)
	if err != nil {
		return 0, err
	}
	return s[0], nil
}

func readU16(buf []byte, pos *int) (uint16, error) {
	s, err := take(buf, pos, 2)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint16(s), nil
}

// readI64 reads an 8-byte big-endian two's-complement i64 (the sequence-entry field encoding).
func readI64(buf []byte, pos *int) (int64, error) {
	s, err := take(buf, pos, 8)
	if err != nil {
		return 0, err
	}
	return int64(binary.BigEndian.Uint64(s)), nil
}

func readU32(buf []byte, pos *int) (uint32, error) {
	s, err := take(buf, pos, 4)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(s), nil
}

func readString(buf []byte, pos *int) (string, error) {
	n, err := readU16(buf, pos)
	if err != nil {
		return "", err
	}
	s, err := take(buf, pos, int(n))
	if err != nil {
		return "", err
	}
	if !utf8.Valid(s) {
		return "", newError(DataCorrupted, "non-UTF-8 name")
	}
	return string(s), nil
}

// appendHostDeps writes the v31 host-function dependency list (spec/design/extensibility.md §8.1),
// shared by an index (v31) and a CHECK (v35, §7.1.3): u16 dep_count, then per dependency name ‖
// u16 arg_count ‖ arg type codes ‖ result type code ‖ component_id ‖ u32 semantic_version. The
// caller has already sorted deps by (name, arg-type codes).
func appendHostDeps(out []byte, w *typeDirWriter, deps []hostFuncDep) []byte {
	out = appendU16(out, uint16(len(deps)))
	for _, dep := range deps {
		out = appendString(out, dep.Name)
		out = appendU16(out, uint16(len(dep.ArgTypes)))
		for i, a := range dep.ArgTypes {
			if dep.ArgSpellings != nil && dep.ArgSpellings[i] != "" {
				out = appendSlotSpelling(out, dep.ArgSpellings[i])
				continue
			}
			out = w.sigRef(out, a)
		}
		if dep.ResultSpelling != "" {
			out = appendSlotSpelling(out, dep.ResultSpelling)
		} else {
			out = w.sigRef(out, dep.Result)
		}
		out = appendString(out, dep.ComponentID)
		out = appendU32(out, dep.SemanticVersion)
		if dep.File {
			out = append(out, 1)
		} else {
			out = append(out, 0)
		}
		out = appendU16(out, uint16(len(dep.Roles)))
		for _, role := range dep.Roles {
			out = appendString(out, role)
		}
	}
	return out
}

// readHostDeps reads a list appendHostDeps wrote. An empty list is XX001: a flag bit announces it,
// so a writer never emits a zero count.
func readHostDeps(buf []byte, pos *int, ld *typeDirLoad) ([]hostFuncDep, error) {
	dc, err := readU16(buf, pos)
	if err != nil {
		return nil, err
	}
	if dc == 0 {
		return nil, newError(DataCorrupted, "a host-function dependency flag with an empty dependency list")
	}
	deps := make([]hostFuncDep, 0, dc)
	for j := uint16(0); j < dc; j++ {
		dname, err := readString(buf, pos)
		if err != nil {
			return nil, err
		}
		ac, err := readU16(buf, pos)
		if err != nil {
			return nil, err
		}
		argTypes := make([]hostSigType, 0, minCap(uint64(ac)))
		var argSpellings []string
		for m := uint16(0); m < ac; m++ {
			st, spelling, err := readDepType(buf, pos, ld)
			if err != nil {
				return nil, err
			}
			if spelling != "" && argSpellings == nil {
				argSpellings = make([]string, ac)
			}
			if argSpellings != nil {
				argSpellings[m] = spelling
			}
			argTypes = append(argTypes, st)
		}
		result, resultSpelling, err := readDepType(buf, pos, ld)
		if err != nil {
			return nil, err
		}
		componentID, err := readString(buf, pos)
		if err != nil {
			return nil, err
		}
		sv, err := readU32(buf, pos)
		if err != nil {
			return nil, err
		}
		if *pos >= len(buf) || buf[*pos] > 1 {
			return nil, newError(DataCorrupted, "invalid function dependency origin")
		}
		file := buf[*pos] == 1
		*pos++
		if file && (resultSpelling == "" || slices.Contains(argSpellings, "") || len(argSpellings) != len(argTypes)) {
			return nil, newError(DataCorrupted, "invalid SQL function dependency signature")
		}
		count, err := readU16(buf, pos)
		if err != nil || count == 0 {
			return nil, newError(DataCorrupted, "missing function dependency roles")
		}
		var roles []string
		for i := 0; i < int(count); i++ {
			role, err := readString(buf, pos)
			if err != nil || (i > 0 && role <= roles[i-1]) || (role != "" && role != castRole && !isOperatorSymbol(role)) {
				return nil, newError(DataCorrupted, "invalid function dependency role")
			}
			roles = append(roles, role)
		}
		deps = append(deps, hostFuncDep{
			File:            file,
			Roles:           roles,
			Name:            dname,
			ArgTypes:        argTypes,
			ArgSpellings:    argSpellings,
			Result:          result,
			ResultSpelling:  resultSpelling,
			ComponentID:     componentID,
			SemanticVersion: sv,
		})
	}
	return deps, nil
}

// slotSpellingRef is the code of a dependency's argument or result written as a generic signature's
// slot spelling, u16 length ‖ UTF-8 (format v85, builtin-registration.md §7 step 7b), beside code 26's
// type reference.
const slotSpellingRef byte = 27

// appendSlotSpelling writes a code-27 slot spelling.
func appendSlotSpelling(out []byte, spelling string) []byte {
	out = append(out, slotSpellingRef)
	return appendString(out, spelling)
}

// readDepType reads one argument or result of a persisted dependency: a code-26 type reference
// (spelling "") or a code-27 slot spelling (the type noSig). An empty spelling is XX001.
func readDepType(buf []byte, pos *int, ld *typeDirLoad) (hostSigType, string, error) {
	if *pos < len(buf) && buf[*pos] == slotSpellingRef {
		*pos++
		spelling, err := readString(buf, pos)
		if err != nil {
			return hostSigType{}, "", err
		}
		if spelling == "" {
			return hostSigType{}, "", newError(DataCorrupted, "an empty slot spelling in a host-function dependency")
		}
		return noSig, spelling, nil
	}
	st, err := ld.readSig(buf, pos)
	return st, "", err
}

// exprTextSlot is the expression whose text fills a column entry's expr-text slot: the expression
// default, else the generation expression (v55, flags bit7 — the two never coexist).
func (c *catColumn) exprTextSlot() *defaultExprDef {
	if c.DefaultExpr != nil {
		return c.DefaultExpr
	}
	return c.Generated
}

// pushExprText appends a container column's expression text — its expression default (v92) or its
// generation expression (v55), exprTextSlot — as u16 length + UTF-8.
func pushExprText(out []byte, col *catColumn) []byte {
	de := col.exprTextSlot()
	if de == nil {
		return out
	}
	out = appendU16(out, uint16(len(de.ExprText)))
	return append(out, de.ExprText...)
}

// pushGeneratedFlags appends a generated column's generated_flags byte (v84, builtin-registration.md §7
// step 7a), after its expression text in every column layout: bit0 has_host_deps, then the v31
// dependency list; bits 1–7 reserved. Nothing for a column that is not generated.
func pushGeneratedFlags(out []byte, w *typeDirWriter, col *catColumn) []byte {
	if col.Generated == nil {
		return out
	}
	if len(col.Generated.HostDeps) == 0 {
		return append(out, 0)
	}
	out = append(out, 1)
	return appendHostDeps(out, w, col.Generated.HostDeps)
}

// readGeneratedFlags reads what pushGeneratedFlags wrote. A reserved bit, or bit0 on a virtual column
// (which calls no host function), is XX001.
func readGeneratedFlags(buf []byte, pos *int, ld *typeDirLoad, virtual bool) ([]hostFuncDep, error) {
	gflags, err := readU8(buf, pos)
	if err != nil {
		return nil, err
	}
	if gflags&^0b1 != 0 {
		return nil, newError(DataCorrupted, "reserved generated_flags bit set")
	}
	if gflags == 0 {
		return nil, nil
	}
	if virtual {
		return nil, newError(DataCorrupted, "a virtual generated column with host-function dependencies")
	}
	return readHostDeps(buf, pos, ld)
}

// containerGeneratedFlag applies the v55 is_generated flag rules for a container column
// (generated-columns.md §9): bit7 requires bit3, and bits 2, 4 and 5 are never set on such a
// column; it returns whether bit7 is set.
func containerGeneratedFlag(flags byte) (bool, error) {
	if flags&0b11_0100 != 0 {
		return false, newError(DataCorrupted, "invalid container column flags")
	}
	g := flags&0b1000_0000 != 0
	if g && flags&0b1000 == 0 {
		return false, newError(DataCorrupted, "is_generated set without default_is_expr")
	}
	return g, nil
}

// readStoredExpr reads a stored expression's text (u16 length + UTF-8) and parses it, keeping text
// this binary cannot parse (spec/design/unparsable-definitions.md).
func readStoredExpr(buf []byte, pos *int) (*defaultExprDef, error) {
	exprText, err := readString(buf, pos)
	if err != nil {
		return nil, err
	}
	expr, perr := parseExpression(exprText)
	if perr != nil {
		expr = exprNode{}
	}
	return &defaultExprDef{ExprText: exprText, Expr: expr, Unparsed: perr != nil}, nil
}
