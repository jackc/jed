import { ioSteps, runSync, type Steps } from "./execution.ts";
import { compareTextC } from "./value.ts";
import { isOperatorSymbol } from "./lexer.ts";
// On-disk single-file format: serialize / load (spec/fileformat/format.md).
//
// Whole-image model (step-5b): a commit serializes the entire database to one byte
// image; loading reconstructs it. The byte layout is the canonical contract and is
// verified byte-for-byte against shared goldens, so a file written by this core is
// byte-identical to one written by the Rust and Go cores (CLAUDE.md §8). All multi-byte
// integers are big-endian.
//
// JS hazards handled here: u64 txid via DataView.setBigUint64 (bigint); UTF-8 names via
// TextEncoder/TextDecoder (name_len is the UTF-8 byte length, not String#length);
// big-endian via DataView (never host order); CRC-32 backend results normalized unsigned.

import type { CheckOption, Expr, QueryExpr } from "./ast.ts";
import {
  type CheckConstraint,
  type ColField,
  type ColType,
  type Column,
  type CompositeField,
  type CompositeType,
  type DefaultExpr,
  type ExclusionConstraint,
  type FixedDec,
  singleValueColType,
  type ExclusionElement,
  type FkAction,
  type ForeignKey,
  type HostFuncDep,
  type HostOpclassDep,
  type TimeZoneDeps,
  type IdentityKind,
  type IndexDef,
  type IndexKey,
  type SeqOwner,
  type SequenceDef,
  type Table,
  type ViewDef,
  type ViewDepKind,
  type ViewDep,
  type DomainCheck,
  type DomainType,
  type DomainUse,
  colTypeKeyable,
  gistKeyType,
  indexColumnOrdinals,
  pkIndices,
  hostColType,
  scalarColType,
} from "./catalog.ts";
import { parseExpression, parseViewDefinition } from "./parser.ts";
import {
  boundSignature,
  type FuncDef,
  type FuncParam,
  funcDisplay,
  funcKey,
  funcType,
} from "./funcdef.ts";
import {
  type AggDef,
  aggDisplay,
  aggKey,
  type CastDef,
  castDisplay,
  castKey,
  type OperDef,
  operDisplay,
  operKey,
} from "./opdef.ts";
import { parseStoredExpression } from "./unparsed.ts";
import type { Collation } from "./collation.ts";
import { Environment } from "./environment.ts";
import { Decimal } from "./decimal.ts";
import { crc32Update } from "./crc32.ts";
import {
  type Cap,
  capChain,
  capEncrypted,
  capFirstBody,
  capOf,
  FIRST_BODY_ENCRYPTED,
  isNoTag,
  NO_TAG,
} from "./cap.ts";
import {
  type Credential,
  cryptoAvailable,
  ENCRYPTED_MIN_PAGE_SIZE,
  fileSuite,
  KEY_BLOCK_LEN,
  type PageCodec,
  sealPassesSteps,
  selectedKeyPage,
  unlockCodecSteps,
} from "./crypto.ts";
import { COMPACT_GROWTH, COMPACT_MIN_PAGES } from "./costs.ts";
import { type IncrPlan, mergeSorted, newIncrState } from "./incr_reclaim.ts";
import {
  type CommitManifest,
  type CommitMeta,
  manifestChainSteps,
  manifestInlineCapacity,
  manifestOverflowCapacity,
  metaChecksum,
  NO_STAMP_WINDOW,
  parseCommitMeta,
  stampOf,
  validateCommitMetaSteps,
  writeManifestMeta,
} from "./commit_manifest.ts";
import {
  adoptCatalogTree,
  CAT_COL_TYPES,
  CAT_GROUP_AGGREGATE,
  CAT_GROUP_CAST,
  CAT_GROUP_OPERATOR,
  type CatEntry,
  catAllEntries,
  catMigrateSteps,
  catMigrateTarget,
  catStateBody,
  catStore,
  catTouchSteps,
  loadCatalogTreeSteps,
  syncCatalogSteps,
} from "./catalog_tree.ts";
import { beginPass, type DeferPass, type DeferPlan, planCatalog, RemapState } from "./remap.ts";

// DeferInput is a commit's deferral, decided before allocation (remap.ts planDeferral): the plan and
// the committed catalog chain it may keep (deferred-interior.md §9).
export type DeferInput = { plan: DeferPlan };

// CatPlan is the catalog steps of an incremental commit's plan (format.md *Catalog*, *Commit* step 2;
// *Deferral* step 5). mustWrite: the plan must write at least one page (a relaxed commit,
// validated-cow.md §4, or a page client's, spec/pageservice/README.md §3.5), so one that would write
// none rewrites a catalog tree leaf. migrate: the page that blocks trailing truncation (migrateHint),
// which the plan moves when it is a node of the catalog tree (0: none).
export type CatPlan = { mustWrite: boolean; migrate: number };
const NO_CAT_PLAN: CatPlan = { mustWrite: false, migrate: 0 };
import {
  type KeyOrder,
  decodeInt,
  decodeIntAt,
  encodeIntInto,
  encodeNullable,
  keyOrderFromByte,
  keyOrderIsDefault,
  keyOrderToByte,
} from "./encoding.ts";
import { engineError } from "./errors.ts";
import {
  type EnumLabel,
  EnumType,
  MAX_LABEL_BYTES,
  compareSortKeys,
  validSortKey,
} from "./enum_type.ts";
import {
  encodeTypedKey,
  Engine,
  fkTypesComparable,
  gistIndexOps,
  isGistScalarType,
  sameSet,
  Snapshot,
  sortedUnique,
} from "./executor.ts";
import {
  type DiskGist,
  type GistOpclass,
  type GistPage,
  gistEmpty,
  walkDiskGistSteps,
  serializeGistTreeSteps,
} from "./gist.ts";
import { lz4Ascii, lz4CompressScratch, lz4Decompress } from "./lz4.ts";
import {
  type HostSig,
  HOST_CLASS_OF_CODE,
  type HostLayout,
  type HostTypeEntry,
  BYTEA_HOST,
  hostBoolValueOf,
  hostClassValueOf,
  isCarriedValue,
  hostCarrier,
  storedIntValueOf,
  hostValueOf,
  storedHostValue,
  layoutInClass,
  hostGistClass,
  sigEqual,
  sigIsRegistered,
  NO_TYPMOD_PARTS,
  type TypmodParts,
  type CastContext,
  type OperatorSelectivity,
} from "./host_type.ts";
import { TYPE_REF_SCALAR, TypeDirLoad, type TypeDirWriter } from "./type_directory.ts";
import { bindTypeHosts } from "./extension.ts";
import { NO_SIG } from "./host_signature.ts";
import { MemoryBlockStore } from "./memoryblockstore.ts";
import { codePointCount, utf8Length } from "./memsize.ts";
import { utf8CodePoints } from "./utf8_text.ts";
import { Pager } from "./pager.ts";
import {
  colAt,
  compareBytes,
  decodedRows,
  keyAt,
  keyViews,
  leafSizesCheckOn,
  nodeLen,
  onDiskRef,
  residentRef,
  rowAt,
  storedIndex,
  storedLeaf,
} from "./pmap.ts";
import { rangeElemCmp } from "./range.ts";
import type {
  ArrayOpKind,
  Child,
  LeafEdits,
  LeafShape,
  LeafSizer,
  PackedLeaf,
  PNode,
  Span,
} from "./pmap.ts";
import {
  ArrayBitWriter,
  arrElems,
  arrSaving,
  beUint,
  beUintN,
  bitLen,
  bitLenN,
  dictSaving,
  forSaving,
  forWidth,
  forWidthN,
  getBits,
  getBitsN,
  LEAF_FLAG_FIXED_KEY,
  LEAF_FLAG_PREFIX,
  leafPrefixLen,
  putBEUint,
  putBEUintN,
  REGION_ARR,
  REGION_DICT,
  REGION_FOR,
  TAG_INLINE_BARE,
} from "./leaf_compact.ts";
import { PFOR_MAX_K, PforAcc, type PforPlan, pforStats, REGION_PFOR } from "./leaf_pfor.ts";
import {
  BIT_BODIES,
  bitAt,
  bitsRegion,
  bitsRegionError,
  bitsSaving,
  REGION_BITS,
} from "./leaf_bits.ts";
import { SharedPaging } from "./paging.ts";
import { TableStore, type Row } from "./storage.ts";
import {
  type DecimalTypmod,
  type ScalarType,
  type TemporalTypmod,
  type Type,
  arrayT,
  compositeRefName,
  compositeT,
  enumRefName,
  enumT,
  isBool,
  isVarbytesCarrier,
  isTextLike,
  isBpchar,
  isInterval,
  isBytesCarrier,
  isJsonbCarrier,
  rangeT,
  scalarT,
  typePreloaded,
  typeScalar,
  widthBytes,
  isInteger,
  hostLayoutCarrier,
  typeHostEntry,
  typeIsJsonb,
} from "./types.ts";
import { typeCustomKeyUnavailable, typeIsCollatable } from "./types.ts";
import {
  classBodyWidth,
  classInteger,
  classKeyWidth,
  classString,
  classVariable,
  hasEquality,
  isClass,
  keyIsBodyFixed,
} from "./layout.ts";
import {
  type TypeRef,
  type Unfetched,
  type CarriedValue,
  type Value,
  boolValue,
  isSentinelTypeRef,
  byteaValue,
  emptyArray,
  compositeValue,
  decimalValue,
  emptyRangeValue,
  rangeValue,
  float32Value,
  float64Value,
  intValue,
  intervalValue,
  nullValue,
  textValue,
  bpcharValue,
  jsonbValue,
} from "./value.ts";
import { type JsonNode, MAX_JSON_DEPTH } from "./json.ts";
import { type ColumnStatistics, type StatisticsValue, termEligible } from "./statistics.ts";
import {
  STATISTICS_HISTOGRAM_BOUNDS,
  STATISTICS_MAX_VALUE_BYTES,
  STATISTICS_MCV_ENTRIES,
  STATISTICS_SAMPLE_ROWS,
  STATISTICS_TERM_ENTRIES,
} from "./estimator_constants.ts";

export const FORMAT_VERSION = 95; // 95 = a GiST node holds as many entries as fit its page, not four.
// 94 = a text / bytea / json / jsonpath body in the single-value codec is prefixed by a varint length, not a u16.
// 93 = GIN storage-key gaps and leaf routing prefixes.
// 92 = array and range column defaults: flags bit3 without bit7 on an array, array-of-domain or range column entry marks an expression default, its text after the element descriptor and before a collation name (spec/fileformat/format.md). 91 = pinned function origins and call roles. 90 = GiST expression result descriptors. 89 = a fixed-width slot for a decimal-class host column: a type directory entry's flags bit 7 marks a decimal-class host type naming decimal_io, whose typmod is numeric(p,s)'s packing, and a table column declared with one stores in numeric(p,s)'s 2/4/8/16-byte slot (spec/fileformat/format.md; builtin-registration.md §7 step 7f); 88 = host GIN opclasses: a GIN index may key a column of a host type that is not an array through the type's own GIN opclass, recorded as a v86 opclass dependency (index_flags bit6, now legal on GIN); its posting prefix is the column tag (multi-column only) ‖ the terminated escape of one term's first 128 bytes, with no category byte (spec/fileformat/format.md; builtin-registration.md §7 step 7e); 87 = EXCLUDE with a host operator: an exclusion element's excl_op takes 2, an operator of the column's host GiST opclass, followed by u16 symbol ‖ the right operand's type reference; the backing index records the operator's function in its v31 host-function list, which a GiST index without a predicate carries only when it backs such an exclusion (spec/fileformat/format.md; builtin-registration.md §7 step 7d); 86 = host GiST opclass dependencies: the per-index index_flags byte gains bit6 has_opclass_deps (GiST only), written last in the index entry: u16 count, then per host-opclass key column a type reference (typmod −1) ‖ u16 opclass name ‖ u16 component ‖ u32 version; the type directory's own_gist bit (flags bit 6) is valid on the integer and bool classes (spec/fileformat/format.md; builtin-registration.md §7 step 7c); 85 = generic host functions in persisted expressions: an argument or result of the v31 host-function dependency list may be code 27 ‖ u16 len ‖ spelling, a generic signature's family, polymorphic or container slot or result rule (family:integer, anyelement, i64[], same_as_input), sorted with the type names by spelling (spec/fileformat/format.md; builtin-registration.md §7 step 7b); 84 = host functions in stored generated columns and domain checks: a generated column (flags bit7), in every column layout, gains a u8 generated_flags after its expression text — bit0 has_host_deps followed by the v31 dependency list, bits 1–7 reserved, bit0 on a virtual column XX001 — and a domain check's check_flags gains bit1 has_host_deps, the list after the check text (spec/fileformat/format.md v84; builtin-registration.md §7 step 7a); 83 = host types of every layout class: a type directory entry (group 10) of a host type (a non-empty component id) may name class float32 (5), float64 (6), interval (8), decimal (9) or jsonb (10), whose values take every byte rule of the built-in type of that class (f32, f64, interval, decimal — the variable-width codec, never a fixed slot — jsonb); flags bit 6 (own GiST opclass) is invalid on any class but varbytes and bytes(n); no other byte changes (spec/fileformat/format.md *Type directory entry*; builtin-registration.md §7 step 6c item 6d); 82 = kernel aggregate definitions: an aggregate entry's (group 13) flags byte gains bit7 kernel (CREATE AGGREGATE … (KERNEL = 'k')): sfunc, stype and finalfunc empty, no other bit, and a u16 kernel name after the flags; no other byte changes (spec/fileformat/format.md *Aggregate entry*; builtin-registration.md §8 item 12 (a)); 81 = ordered-set aggregate definitions: an aggregate entry's (group 13) flags byte gains bit4 ordered_set (a u16 direct_count follows, after every other part), bit5 hypothetical (needs bit4) and bit6 finalfunc_extra; no other byte changes (spec/fileformat/format.md *Aggregate entry*; builtin-registration.md §3.4 item 4); 80 = window function definitions: a function entry's returns byte takes 3, RETURNS type WINDOW (CREATE FUNCTION … WINDOW, bound to a window kernel; the result field names the type); no other byte changes (spec/fileformat/format.md *Function entry*; builtin-registration.md §3.4 item 5); 79 = set-returning function definitions: a function entry (group 11) gains a u8 returns byte after its result field — 0 RETURNS type, 1 RETURNS SETOF type (the result field may be record), 2 RETURNS TABLE (the result field empty, then u16 column_count ‖ per column u16 name ‖ u16 type) — before its kernel; no other byte changes (spec/fileformat/format.md *Function entry*; builtin-registration.md §3.4 item 1); 78 = an aggregate entry may have no arguments (name(*)) and its flags byte gains bit1 has_moving (msfunc, minvfunc, mstype, mfinalfunc strings after the initial condition), bit2 has_minitcond (u32 text, needs bit1) and bit3 has_combinefunc (a string, last); 77 = operator, aggregate and cast definitions: catalog group 12 holds one entry per CREATE OPERATOR, keyed symbol(left,right) (left empty for a prefix operator), its body u16 symbol ‖ u16 left ‖ u16 right ‖ u16 function ‖ u16 commutator ‖ u16 negator ‖ u8 restrict (0 opaque, 1 match, 2 matching); group 13 one per CREATE AGGREGATE, keyed name(identity), its body u16 name ‖ u16 arg_count ‖ per argument u16 type ‖ u16 sfunc ‖ u16 stype ‖ u16 finalfunc (empty: none) ‖ u8 flags (bit0 has_initcond) ‖ [u32 initcond]; group 14 one per CREATE CAST, keyed source,target, its body u16 source ‖ u16 target ‖ u16 function ‖ u8 context (0 explicit, 1 assignment, 2 implicit); no other byte changes (spec/fileformat/format.md *Operator entry*, *Aggregate entry*, *Cast entry*; builtin-registration.md D12 item 7); 76 = function definitions: catalog group 11 holds one entry per CREATE FUNCTION … LANGUAGE internal definition, keyed by name(identity), its body u16 name ‖ u16 param_count ‖ per parameter u8 flags (bit0 variadic, bit1 named, bit2 has_default) ‖ [u16 name] ‖ u16 type ‖ [u16 default text] ‖ u16 result ‖ u16 kernel ‖ u32 kernel_version; no other byte changes (spec/fileformat/format.md *Function entry*; builtin-registration.md D12); 75 = storable jsonpath: a jsonpath column, a jsonpath[] column, a composite field and a domain base hold values, each the path's canonical text stored by class varbytes exactly as a json value (0x00 ‖ u16 len ‖ UTF-8, leaf tag 0x05 inline, overflow + LZ4); a non-UTF-8 text is XX001; no other byte changes (spec/fileformat/format.md v75; jsonpath.md §1); 74 = a per-file type directory: catalog group 10 holds one entry per scalar type the catalog names (preloaded or host), keyed by type name, its body u16 component_len ‖ component_id ‖ u32 version ‖ u8 class ‖ [u8 n] ‖ u8 flags ‖ [the class-by-typmod pairs]; every scalar type reference — a column, composite field, array element, range element, domain base and host-dependency argument or result — is code 26 ‖ u16 directory index ‖ i32 typmod (−1 = none); the scalar codes 1–13, 16, 18–20, 23 and the host descriptor code 25 are retired; values, leaves, keys and pages are unchanged (spec/fileformat/format.md *Type directory entry*, *Type reference*; layout-classes.md §13.8); 73 = a host type's class follows its typmod: a host type descriptor at a use with a typmod (flags bit 5) records the class its type's class rule names for that typmod — an integer class for an integer type, varbytes or bytes(n) for a bytes type — which may differ from the class of a use without one, and every byte rule of that use follows the recorded class; no byte layout change (spec/design/host-types.md §2.5, §8; layout-classes.md §13.7 7i); 72 = one bit per bool value — a stored column of class bool (boolean, a bool-class host type, a domain over either) of two or more records is region kind 7: the null bitmap, then a value bitmap of ceil(N/8) bytes, MSB-first, set = true, a NULL's bit and the padding bits zero — saving N − ceil(N/8) bytes (spec/fileformat/format.md "Leaf node"; layout-classes.md §13.7 7e); 71 = the bool class for host types — a host type descriptor may name class 1 (bool), whose values take every byte rule of boolean: the one-byte body, the fixed leaf slot, the body as an unframed key (a primary-key member elided), the scalar = GiST opclass; descriptor flags bit 6 on it is invalid (spec/design/host-types.md §2.1, §8; layout-classes.md §13.7 7d); 70 = host type modifiers — a host type descriptor's flags take bit 5 when that use of the type (a column, composite field, array element or domain base) carries a typmod, and the typmod follows the flags byte as a big-endian i32, never negative (spec/design/host-types.md §2.5, §8); 69 = custom keys and non-comparable host types — a host type descriptor's flags take bits 0–4, 0x07 (custom equality, order and key) or 0x18 (not equatable, not orderable), on class varbytes only; a custom-key column's key image is the host's key bytes under bytea-terminated-escape (spec/design/host-types.md §2.3, §8); 68 = host layout classes — a host type descriptor gains u8 class (layout_classes.toml code) ‖ u8 n (bytes only) ‖ u8 flags (bit 6: the type registers its own GiST opclass), and every other byte rule of a host value is the built-in type of its class (spec/design/host-types.md §8); 67 = host types — type code 25 + the type's descriptor (u16 name_len ‖ name ‖ u16 component_len ‖ component_id ‖ u32 version) wherever a type is persisted — a column (an enum column's layout), a composite field, an array element, a domain's base, and a host-function dependency's argument or result type; a host value is a bytea for every byte rule, and a host GiST bound is u16 len ‖ bytes (spec/design/host-types.md §8); 66 = time — type code 24 with a timestamp's body, typmod slot, leaf slot and key; a decoded time outside 0..=24:00:00 is corrupt (spec/design/time.md §5); 65 = GiST follow-ons — the v27 has_predicate bit is legal on any GiST index, not only one that backs a partial exclusion (a partial GiST index serves reads, spec/design/gist.md §5.1); 64 = GIN follow-ons — an array_ops GIN posting prefix leads with a category byte: 0x00 ‖ the element key, or 0x02 alone, the empty item an element-less array carries (spec/design/gin.md §4); 63 = materialized views — the view entry's view_flags byte gains bit2 materialized and bit3 populated (only with bit2); a materialized view entry pairs with a same-named table definition and table state, its table half (spec/design/materialized-views.md §5); 62 = virtual generated columns — column flags bit0 generated_virtual, only with bit7, on a scalar, array or range column entry (spec/design/generated-columns.md §9); 61 = wide and signed-scale numeric(p,s) — a decimal typmod scale is an i16 (-1000..1000, independent of the precision) wherever one is persisted, a numeric(p,s) column with 19 <= p <= 38 is a 16-byte fixed-width slot (always a plain kind 0 region), and a slot reads at display scale max(s, 0) (spec/design/decimal.md §2, §6a); 60 = bpchar — type code 23 wherever a type is persisted, with text's u32 typmod slot and every text byte rule (spec/design/bpchar.md §8); 59 = array element typmods — a scalar array element descriptor (an array column, an array-typed composite field, a domain's array base) is followed by that scalar's typmod slot (spec/design/array.md §13); 58 = domains — catalog group 9 (the domain entry) and type code 22 + the domain's name wherever a type is persisted (a column, a composite field, an array element, a domain's base); a domain adds no value bytes (spec/design/domain.md §7); 57 = enum types — catalog group 8 (the enum-type entry), type code 21 wherever a type is persisted, and the enum value body sort_key_len u8 ‖ sort key (spec/design/enum.md §4); 56 = the catalog is a copy-on-write B+tree of entries rooted at the meta's root_page (spec/fileformat/format.md *Catalog*; spec/design/catalog-tree.md): page_type 1 and the continued page flag are retired, a table's roots and row count move to a table state entry, and a set page_flags bit is corruption on every page type; 55 = stored generated columns — column flags bit7 is_generated, always with bit3, and the expression-text slot holds the generation expression (spec/design/generated-columns.md §6); 54 = a base-plus-offsets column region may store up to 16 values whole as exceptions (region kind 6: null bitmap, base, offset width, exception count E, E exception rows u16 ascending, E exception bodies, N offsets with the exceptions' zero), taking the layout of least size when it saves more than kind 1 (spec/fileformat/format.md "Leaf node"; spec/design/leaf-write-cost.md §8–§9); 53 = narrow commit manifests, the page stamp and deferred interior pages (spec/design/manifest-crc32.md, spec/design/deferred-interior.md §9): a manifest entry is page_index u32 ‖ crc32 u32 (a plaintext page's own header checksum, an encrypted page's CRC-32 of its ciphertext) and the chain digest at meta offset 48 is a CRC-32; page header offset 2 is the low 16 bits of the writing commit's txid, checked against the commit window during manifest validation; meta offset 60 counts a (parent, slot) remap list in the manifest area's last third, which lets a commit keep an interior whose only change is a child's page, and its catalog chain; 52 = the compact leaf (spec/design/leaf-structural.md; format.md "Leaf node" / "Fan-out"): a B+tree leaf payload leads with a leaf flags byte (bit0 fixed_key, bit1 key_prefix) and every leaf directory entry is a u16; a fixed-key table tree stores a u16 key length and no key directory; a leaf stores its keys' shared prefix once when that saves bytes; the leading run of key-derivable primary-key columns has no region and no weight (rebuilt from the keys); an inline text / bytea / json value in a leaf is tag 0x05 + its bytes, with no u16 length; and a column region may be base plus offsets (kind 1: integer-like fixed-width columns), a dictionary (kind 2: text / bytea / json) or bit-packed (kind 4: i16[] / i32[] / i64[]), each exactly when that is smaller — so a leaf's payload is Σ record_size + leafOverhead − savings, which the split and merge rules measure; interior, catalog, overflow, free-list, manifest and GiST pages, every key encoding and the single-value codec are unchanged; 51 = a numeric(p,s) table column with p <= 18 is a fixed-width leaf column — a null bitmap and 2/4/8-byte slots holding the value's unscaled integer — instead of the variable-width decimal codec (ColType.fixedDec; spec/design/decimal.md §6a); the catalog is unchanged. 50 = the per-index index_flags byte gains bit5 is_constraint: set on the unique index that backs a UNIQUE constraint, clear on a bare CREATE UNIQUE INDEX (legal only with bit0 unique; spec/design/constraints.md §5.5); 49 = batched durability (spec/design/validated-cow.md §4): a commit writes the meta slot that does not hold the newest durable meta (txid & 1 under synchronous = on, one slot for a whole relaxed batch), and a pending commit's manifest also lists every body page written since that floor; no byte layout change; 48 = view follow-ons (spec/design/views.md §6/§16, format.md *Catalog*): each view output column gains a flags byte (bit0 has_default) followed, when set, by the default's canonical text (u32 len + UTF-8); dep_kind gains 2 = sequence and 3 = type, the dependency list sorted by (name bytes, kind code); a trailing view flags byte (bit0 security_barrier, bit1 security_invoker); a catalog entry longer than a page starts a fresh catalog page and spans consecutive chain pages (the first item_count 1, the rest 0, header byte 1 bit0 continued on every page of the run but the last); 47 = multi-column GIN indexes: a GIN index may list several key columns, and every entry of a multi-column GIN index is column_tag (u8, the 0-based key position) ‖ term ‖ storage key (spec/design/gin.md §4.4); a single-column GIN's entries are unchanged and the catalog bytes do not change; 46 = ordered index keys: the per-index index_flags byte gains bit4 has_key_options, and — only when set — one option byte per key element (bit0 desc, bit1 nulls_first) after the optional timezone dependencies; a DESC / NULLS FIRST key's entry slots use the encoding.md §2.16 ordered slot; an index with only default (ASC NULLS LAST) keys is byte-identical to v45 (spec/design/indexes.md §11); 45 = exclusion-constraint follow-ons (spec/design/gist.md §7.1/§7.2) — no byte layout change; the v27 has_predicate bit (and the v31/v32 dependency lists after it) is now legal on a GiST index that backs an exclusion constraint (the partial EXCLUDE … WHERE (predicate)), and an exclusion constraint may name an ordered (btree, index_kind 0, non-unique) backing index whose every element operator is = (EXCLUDE USING btree); a version-44 reader rejected both shapes as corrupt, hence the version break; 44 = a composite column may carry an expression DEFAULT — column flags bit3 (default_is_expr), with the expr-text (u16 length + UTF-8) after the type name (spec/design/composite.md §12); any other composite column flag but not_null is corrupt; no other byte layout change; 43 = timestamp(p) / interval qualifier typmods: a timestamp / timestamptz column or composite field appends u8 precision (0xFF = none, else 0..6), an interval one u8 interval_fields ‖ u8 precision (fields 0 = no qualifier, else the datetime_units.toml qualifier code) in the typmod slot (spec/design/timestamp.md §8, interval.md §6.1); no other byte layout change; 42 = GIN term statistics: a statistics summary's flags byte gains bit2 term_eligible (set exactly for a jsonb column or an array of a GIN element type), followed — only when set — after histogram_count by term_occurrences i64 ‖ untracked_term_rows i64 ‖ term_count u16, and stats_kind 3 term items (ordinal u16 ‖ rows i64 ‖ term_len u16 ‖ term bytes) follow the histogram items (spec/design/statistics.md §4.5/§7); no other byte layout change; 41 = a composite-type entry admits a range-typed field — field_type_code 17 + the one-byte range element descriptor, before the field flags byte (spec/design/composite.md §3); no other byte layout change; 40 = a foreign key's actions byte gains bit 6 match_full (MATCH FULL; 0 = MATCH SIMPLE — spec/design/constraints.md §6.3/§6.9); bit 7 stays reserved 0; no other byte layout change; 39 = every view entry gains a trailing u8 check_option (0 none, 1 LOCAL, 2 CASCADED — spec/design/views.md §15.6); no other byte layout change; 38 = views: entry_kind 5 view catalog entries emitted last in view-name byte order (spec/design/views.md §3); no other byte layout change; 37 = exact (folded) identifier names: no byte layout change; catalog names are byte-exact and name-ordered groups sort by exact-name bytes; persisted expression text renders bare words folded and quoted identifiers as "…" (spec/design/grammar.md §3); 36 = an array column entry's flags byte gains bit6 has_collation (legal only for a text element), the collation name (u16 len + UTF-8) following the element descriptor; a collated text[] key encodes each present element as its UCA sort key (spec/design/collation.md §1, encoding.md §2.14); 35 = every CHECK catalog entry gains a trailing check_flags byte (bit0 has_host_deps; bits 1-7 reserved 0) followed, when bit0 is set, by the v31 host-function dependency list (spec/design/extensibility.md §7.1.3); 34 = meta offset 56 carries the exact live page count (spec/design/memory.md §8.7); 33 = validated COW commit descriptors; 32 = timezone index dependencies (index-dependencies.md); 31 = host-function index dependencies (spec/design/extensibility.md §8.1, delivery step 4): the per-index index_flags byte gains bit2 has_host_deps, and — only when set — after the v27 predicate a u16 dep_count + per dependency name (u16 len + UTF-8) ‖ arg_count u16 ‖ arg type codes (u8 each) ‖ result type code (u8) ‖ component_id (u16 len + UTF-8) ‖ semantic_version u32, in ascending (name, arg-type codes) order. An index with no host-function key is byte-identical to v30, so a file with no such index moves to v31 only by its version byte + meta CRC. 30 = three-bit FOREIGN KEY action codes for CASCADE / SET NULL / SET DEFAULT; 29 = deterministic per-column statistics (kind 4; spec/design/statistics.md); 28 = exact table row count: each table catalog entry appends a nonnegative i64 row_count after root_data_page, with (root_data_page == 0) == (row_count == 0); on-disk format version (27 = partial-index predicates — spec/design/indexes.md §9: the per-index index_flags byte gains bit1 has_predicate, and (only when set) a u16 length + the canonical predicate text (the *Check-expression text* form) follows index_root_page; on load a partial predicate re-parses that text (XX001 on failure, like a stored CHECK) and a non-btree index with bit1 set is data_corrupted. B-tree only. A non-partial index is byte-identical to v26, so a file with no partial index moves to v27 only by its version byte + meta CRC. 26 = expression index keys — spec/design/indexes.md §1/§6: a per-index key element is a u16 column ordinal OR the 0xFFFF sentinel (never a valid ordinal, col_count ≤ 65535) + a u16 length + the expression's canonical UTF-8 text (the *Check-expression text* form, re-parsed on load — XX001 on failure, like a stored CHECK; a GIN/GiST index with a non-column key is data_corrupted). Only the index-list changes; a plain column index is byte-identical to v6, so a file with no expression index moves to v26 only by its version byte + meta CRC. 25 = on-disk free-list persistence — spec/fileformat/format.md; storage.md §6: meta offset 28 becomes free_list_head (0 = empty), and a page_type 7 free-list page persists the unconsumed free-list so open reads it directly instead of reconstructing it by walking every leaf; paired with continuous within-session reclamation. A from-scratch image (create/goldens) has an EMPTY free-list, so free_list_head = 0 and no page_type 7 page: every golden's only v25 change is its version byte + meta CRC. 24 = the B+tree reshape — spec/design/bplus-reshape.md, spec/fileformat/format.md "The per-table data B+tree": records live ONLY in leaves; an INTERIOR page (page_type 3) is a record-free routing skeleton — N+1 child pointers (u32 BE) ‖ an N-entry END-OFFSET separator directory (u32 BE) ‖ the separator key blob. A separator is a COPY of a boundary key (a leaf split copies the right half's first key up; an interior split pushes its median separator up; leaf merges remove the parent separator, interior merges pull it down — the regenerated "Fan-out" byte contract). The LEAF column regions gain a leading flags byte (reserved 0 — the dictionary door) and split by column CLASS: a FIXED-WIDTH column region is a null bitmap (ceil(N/8), MSB-first, set = NULL) + N×width dense UNTAGGED slots (a NULL slot zero-filled); a VARIABLE-WIDTH region is an N-entry end-offset value directory + the v23 tagged codec bytes with NULL a ZERO-LENGTH SPAN — the presence tag 0x01 never appears inside a v24 leaf (the single-value codec elsewhere — catalog defaults, overflow content, composite/array element bodies — is byte-unchanged). Directories throughout drop the redundant leading zero (N end offsets, not N+1 prefix sums). record_size is restated as key_len + Σ value_size (fixed → width, NULL variable → 0; the v23 phantom 2+ is dropped); RECORD_MAX keeps its value (C − max(12, 12+16K))/2, re-derived leaf-only. 23 = PAX leaf layout — a B-tree LEAF page stored its records COLUMN-MAJOR (key directory ‖ key blob ‖ column directory ‖ per column a value directory + tagged bodies, NULL = a 0x01 byte); interior pages stayed row-major and carried full records. 22 = varchar(n) length limits — spec/design/types.md §15: a text column entry appends a u32 varchar_max_len in the typmod slot (type_code 4) — 0 = unbounded, 1…10485760 = the varchar(n)/string(n) limit; a composite text field carries the same u32. The value codec is unchanged (a value is checked/truncated before encoding). A file whose every text column is unbounded still moves to v22 by its version byte + a 0 on each text column/field. 21 = EXCLUDE constraints — spec/design/gist.md §7/§8, GX3: a per-table exclusion list after the foreign-key list, each entry the constraint name + its backing GiST index name + a (column ordinal u16, operator strategy u8) element vector (&& = 0, = 1). The backing GiST index is stored like any GiST index — the index list now admits MULTI-COLUMN GiST indexes whose leaf/interior bound is the per-column component bounds concatenated (single-column GX1/GX2 bytes unchanged). A table with no exclusion still moves to v21 by its version byte + the zero count. 20 = GiST indexes — spec/design/gist.md GX1: a per-index index_kind = 2 selects the GiST access method, and the index's on-disk form is a persisted R-tree of bounding-predicate nodes — two new page types 5 (GiST leaf) / 6 (GiST interior). A leaf entry is bound_len(u16) ‖ encodeRangeBody(bound) ‖ skey_len(u16) ‖ skey; an interior entry is bound_len(u16) ‖ encodeRangeBody(union) ‖ child_page(u32). The catalog index entry is unchanged (index_root_page points at the R-tree root, 0 for empty); a file with no GiST index moves to v20 only by its version byte. 19 = storable json/jsonb columns — spec/design/json.md, slice J1/J1b: a column type can be json (type_code 18) or jsonb (type_code 19), plain scalar catalog entries with no extra descriptor (the has_jsonb_dict door §3.2 stays clear, zero bytes). A json value's body is the verbatim text, length-prefixed like text (§4); a jsonb value's body is the self-delimiting tagged-node tree (§2 — node tags + unsigned LEB128 varint counts, numbers as the decimal body), riding the large-value overflow + LZ4 path. No catalog-shape change, so a file with no json/jsonb column moves to v19 only by its version byte. 18 = reference-only collations: the catalog entry_kind 3 collation entry is metadata ONLY — a flags byte bit0 is_default, then name + unicodeVersion + cldrVersion + description (each u16-len + UTF-8) — emitted after sequences and before tables; the compiled table is NOT in the file, it is vendored into the binary and resolved by name on open, spec/design/collation.md §2/§5/§9. This supersedes v17's baked snapshot (the LZ4-compressed .coll artifact is gone). The per-column collation is unchanged (column flags byte bit6 has_collation + a trailing name). 17 = baked collations (superseded). 16 = range columns: a column type can be a range — type_code 17 + an inline element-type descriptor, one scalar code, spec/design/ranges.md §3 — and a range value is a flags byte (EMPTY/LB_INF/UB_INF/LB_INC/UB_INC) followed by the present bound bodies, §4). 15 = IDENTITY columns: the column-entry flags byte gains bit4 is_identity + bit5 identity_always; an identity column desugars like serial plus those two bits, spec/design/sequences.md §13. 14 = the serial owned-sequence link: the sequence-entry flags byte gains a has_owner bit + a trailing owner table-name/column-ordinal, spec/design/sequences.md §12. 13 = GIN inverted indexes: each catalog index entry gains a one-byte index_kind (0 = ordered B-tree, 1 = GIN) between index_flags and index_root_page, spec/design/gin.md. 12 = sequences: a kind-2 catalog entry — name + six big-endian i64 fields + a flags byte — emitted after composite-type (kind 1) entries and before table (kind 0) entries, spec/design/sequences.md §3, plus the date scalar. 11 = FOREIGN KEY constraints: a per-table catalog foreign-key list after the index list, spec/design/constraints.md §6. 10 = array (T[]) columns: type_code 15 + an element-type descriptor in the catalog, spec/design/array.md §3, and the compact array value body, §4; 9 = composite (row) types; 8 = per-column expression-default flag; 7 = per-page crc32. Each bump is atomic across Rust/Go/TS + the Ruby golden reference (every .jed golden's version byte + CRC changed together).
export const PAGE_HEADER = 16; // bytes of the catalog/B-tree/overflow page header (v7: 12-byte v6 header + a 4-byte per-page crc32 at offset 12)
const RECORD_MAX_RESERVE = 12; // bytes reserved inside RECORD_MAX beyond the per-column term — independent of PAGE_HEADER (format.md "Why the record cap"). Historically the two-key interior node's 3 child pointers (4·3); since v24 the value is kept as the K=0 floor of the leaf-only re-derivation (a two-record index leaf is exactly 2·(C−12)/2 + 4·2 + 4 = C).
// page_type 1 was the catalog chain's page through v55; v56 retires it (the catalog is a tree).
const PAGE_LEAF = 2; // page_type for a B-tree leaf node
const PAGE_INTERIOR = 3; // page_type for a B-tree interior node
const PAGE_OVERFLOW = 4; // page_type for an out-of-line value slab (large-values.md §12)
export const PAGE_FREELIST = 7; // page_type for a persisted free-list page (v25 — item_count u32 free page indices, chained by next_page; spec/fileformat/format.md *Free-list page*)
// Value-codec presence tags beyond 0x00 present-inline-plain / 0x01 NULL (large-values.md
// §12/§13; format.md "Large values"): 0x02 external-plain (u32 first_page + u32 payload_len),
// 0x03 inline-compressed (u32 raw_len + u16 comp_len + LZ4 block — lz4.md), 0x04
// external-compressed (u32 first_page + u32 stored_len + u32 raw_len; the chain carries the
// COMPRESSED block). The *_LEN constants are each form's full in-record size (tag included).
const TAG_EXTERNAL = 0x02;
const TAG_INLINE_COMP = 0x03;
const TAG_EXTERNAL_COMP = 0x04;
const EXTERNAL_PTR_LEN = 1 + 4 + 4; // tag + first_page(u32) + payload_len(u32) in a record
const INLINE_COMP_OVERHEAD = 1 + 4 + 2; // tag + raw_len(u32) + comp_len(u16)
const EXTERNAL_COMP_PTR_LEN = 1 + 4 + 4 + 4; // tag + first_page + stored_len + raw_len
// Content payloads below this many bytes are never fed to the LZ4 encoder (header overhead
// dominates; PostgreSQL pglz's default min_input_size — large-values.md §13).
const S_COMPRESS = 32;
const MIN_PAGE_SIZE = 256; // smallest valid page size; chosen floor above the structural min PAGE_HEADER+36=52 (format.md *Page model*)
const MAX_PAGE_SIZE = 65536; // largest valid page size, 64 KiB (format.md *Page model*; CLAUDE.md §13)

// A legal page size is a power of two within [MIN_PAGE_SIZE, MAX_PAGE_SIZE] (format.md *Page model* —
// the nine values {256, 512, … 65536}). Power-of-two keeps every page boundary sector-aligned (the
// SSD target, CLAUDE.md §9) and shrinks the legal set; the ps !== 0 guard also keeps the pager's
// page_size divisor non-zero.
function pageSizeValid(ps: number): boolean {
  return ps !== 0 && (ps & (ps - 1)) === 0 && ps >= MIN_PAGE_SIZE && ps <= MAX_PAGE_SIZE;
}

// checkPageSize is the 0A000 check on a page size an image is built at: a power of two in
// [MIN_PAGE_SIZE, MAX_PAGE_SIZE] (format.md *Page model*), and at least ENCRYPTED_MIN_PAGE_SIZE when
// the image is encrypted. createDatabase and createMemoryDatabase run it before building anything, so an
// in-memory database refuses the same sizes a file does (api.md §2.1). A non-integer is not a power of two (Go and Rust
// take an unsigned integer, so only TS can be handed one).
export function checkPageSize(ps: number, encrypted: boolean): void {
  if (ps < MIN_PAGE_SIZE || (encrypted && ps < ENCRYPTED_MIN_PAGE_SIZE)) {
    throw engineError("feature_not_supported", "page size too small for the format");
  }
  if (ps > MAX_PAGE_SIZE) {
    throw engineError("feature_not_supported", "page size too large for the format");
  }
  if (!Number.isInteger(ps) || (ps & (ps - 1)) !== 0) {
    throw engineError("feature_not_supported", "page size must be a power of two");
  }
}

const UTF8 = new TextEncoder();
// ignoreBOM keeps a leading U+FEFF: in a stored value it is an ordinary code point, never a byte-order
// mark (the TextDecoder default would silently drop it).
const UTF8_DECODE = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });

// pushArrayElementType writes an array's element type reference (spec/design/array.md §3, format.md
// *Type reference*): a composite's (14) or enum's (21) name, else the element's scalar reference (26)
// with its typmod — tm for a preloaded element (array.md §13), a host element's own (its Type's). A
// nested array element is rejected.
function pushArrayElementType(
  w: ByteWriter,
  dir: TypeDirWriter,
  elem: Type,
  tm: TypmodParts,
): void {
  if (elem.kind === "array") {
    throw new Error("nested array element (array-of-array) is not a jed type — array.md §2");
  }
  if (elem.kind === "composite") {
    pushNamedType(w, 14, elem.name);
    return;
  }
  // An enum element (v57): type code 21 + the enum type's name (enum.md §4).
  if (elem.kind === "enum") {
    pushNamedType(w, 21, elem.name);
    return;
  }
  if (elem.kind === "range") {
    throw new Error("array-of-range is not storable yet (range columns land in R2)");
  }
  if (elem.kind === "record") {
    throw new Error("an anonymous record is never stored (composite.md §1)");
  }
  dir.typeRef(w, elem, tm);
}

// pushNamedType writes `code ‖ u16 name_len ‖ name` — a by-name type reference (composite 14, enum
// 21, domain 22).
function pushNamedType(w: ByteWriter, code: number, name: string): void {
  w.u8(code);
  const tn = UTF8.encode(name);
  w.u16(tn.length);
  w.bytes(tn);
}

// readArrayElementDecl decodes an array element reference that may name a DOMAIN (code 22, v58 —
// domain.md §7): the domain's name with a placeholder type (and no typmod), which the loader erases.
function readArrayElementDecl(
  buf: Uint8Array,
  cur: Cursor,
  ld: TypeDirLoad,
): { elem: Type; domain: string | null; tm: TypmodParts } {
  if (buf[cur.pos] === 22) {
    cur.pos++;
    return { elem: scalarT("i32"), domain: readString(buf, cur), tm: NO_TYPMOD_PARTS };
  }
  const { elem, tm } = readArrayElementType(buf, cur, ld);
  return { elem, domain: null, tm };
}

// readArrayElementType decodes an array's element type reference and its element typmod (inverse of
// pushArrayElementType).
function readArrayElementType(
  buf: Uint8Array,
  cur: Cursor,
  ld: TypeDirLoad,
): { elem: Type; tm: TypmodParts } {
  const code = readU8(buf, cur);
  if (code === 14) return { elem: compositeT(readString(buf, cur)), tm: NO_TYPMOD_PARTS };
  if (code === 21) return { elem: enumT(readString(buf, cur)), tm: NO_TYPMOD_PARTS };
  if (code === TYPE_REF_SCALAR) {
    const { type, tm } = ld.readType(buf, cur);
    return { elem: type, tm };
  }
  throw engineError("data_corrupted", "invalid array element type reference");
}

// pushRangeElementType writes a range's element type reference (spec/design/ranges.md §3): the scalar
// reference of one of the six range subtypes (i32/i64/decimal/timestamp/timestamptz/date), with no
// typmod — numrange's element is the unconstrained decimal. The reference identifies which of the six
// ranges the column is.
function pushRangeElementType(w: ByteWriter, dir: TypeDirWriter, elem: Type): void {
  if (elem.kind !== "scalar" && elem.kind !== "host") {
    throw new Error("a range element is always a scalar subtype (ranges.md §2)");
  }
  dir.typeRef(w, elem, NO_TYPMOD_PARTS);
}

// readRangeElementType decodes a range's element type reference (inverse of pushRangeElementType): one
// of the six range subtypes with no typmod (else XX001).
function readRangeElementType(buf: Uint8Array, cur: Cursor, ld: TypeDirLoad): Type {
  if (readU8(buf, cur) !== TYPE_REF_SCALAR) {
    throw engineError("data_corrupted", "invalid range element type reference");
  }
  return ld.readRangeElement(buf, cur);
}

// Keep this re-export for the collation/time-zone artifact codecs and white-box format tests. The
// backend itself lives in crc32.ts so the Node host can select zlib without entering the OPFS graph.
export { crc32Ieee } from "./crc32.ts";

// pageCrc is the per-page checksum (v7, format.md *Page header*): CRC-32/IEEE over a body page's
// bytes EXCLUDING its own 4-byte crc32 field at [12,16) — i.e. [0,12) then [16,pageSize), covering
// the header, payload, and zero-fill tail. makePage writes it; parsePage/readPage re-verify it
// (mismatch → XX001). page is one full page (pageSize bytes).
export function pageCrc(page: Uint8Array): number {
  const checksum = crc32Update(0, page.subarray(0, 12));
  return crc32Update(checksum, page.subarray(PAGE_HEADER));
}

// encodeValue is the value codec (format.md): a 1-byte presence tag (0x01 = NULL), then the type's
// present-value body. A scalar dispatches to encodeScalar; a COMPOSITE value (spec/design/composite.md
// §4) is the shared presence tag then a body of `null-bitmap ‖ each present field's value-codec body`
// (no per-field tag — the bitmap carries presence): see encodeCompositeBody. Recurses for nested
// composites.
export function encodeValue(ty: ColType, v: Value): Uint8Array {
  if (ty.kind === "scalar") {
    if (ty.fixedDec !== undefined) return encodeFixedDecimal(ty.fixedDec, v);
    return encodeScalar(ty.scalar, v);
  }
  if (ty.kind === "array") {
    // An array column (spec/design/array.md §4): the shared presence tag then the array body.
    if (v.kind === "null") return Uint8Array.of(0x01);
    if (v.kind !== "array") throw new Error("BUG: a non-array value in an array column");
    const body = encodeArrayBody(ty.elem, v);
    const out = new Uint8Array(1 + body.length);
    out[0] = 0x00; // present
    out.set(body, 1);
    return out;
  }
  if (ty.kind === "range") {
    // A range column (spec/design/ranges.md §4): the shared presence tag then the range body.
    if (v.kind === "null") return Uint8Array.of(0x01);
    if (v.kind !== "range") throw new Error("BUG: a non-range value in a range column");
    const body = encodeRangeBody(ty.elem, v);
    const out = new Uint8Array(1 + body.length);
    out[0] = 0x00; // present
    out.set(body, 1);
    return out;
  }
  if (ty.kind === "enum") {
    // An enum value (format.md v57): sort_key_len u8 ‖ sort key behind the presence tag.
    if (v.kind === "null") return Uint8Array.of(0x01);
    if (v.kind !== "enum") throw new Error("BUG: a non-enum value in an enum column");
    const k = v.e.sortKey;
    const out = new Uint8Array(2 + k.length);
    out[0] = 0x00; // present
    out[1] = k.length;
    out.set(k, 2);
    return out;
  }
  // ty is a composite column type.
  if (v.kind === "null") return Uint8Array.of(0x01);
  if (v.kind !== "composite") throw new Error("BUG: a non-composite value in a composite column");
  const body = encodeCompositeBody(ty.fields, v.fields);
  const out = new Uint8Array(1 + body.length);
  out[0] = 0x00; // present
  out.set(body, 1);
  return out;
}

// encodeArrayBody builds an array value's BODY (after the 0x00 present tag, spec/design/array.md
// §4): ndim u8, flags u8, per-dim (len u32 BE, lb i32 BE), then the optional null bitmap (present
// iff HAS_NULLS) and the present element bodies (row-major). An empty array is ndim 0; otherwise
// ndim is the dimension count and each dimension records its length and lower bound (multidim +
// custom lower bounds — spec/design/array.md §12). The bitmap (MSB-first, like composite) is present
// iff any element is NULL; a NULL element contributes zero body bytes.
function encodeArrayBody(
  elem: ColType,
  a: { dims: number[]; lbounds: number[]; elements: Value[] },
): Uint8Array {
  const elems = a.elements;
  if (elems.length === 0) return Uint8Array.of(0, 0); // ndim 0, flags 0 (empty array)
  let hasNulls = false;
  for (const e of elems) {
    if (e.kind === "null") {
      hasNulls = true;
      break;
    }
  }
  const ndim = a.dims.length;
  const header = new Uint8Array(2 + 8 * ndim);
  const dv = new DataView(header.buffer);
  header[0] = ndim;
  header[1] = hasNulls ? 0x01 : 0x00; // flags: bit 0 = HAS_NULLS
  for (let d = 0; d < ndim; d++) {
    dv.setUint32(2 + 8 * d, a.dims[d]! >>> 0, false); // dim length (u32 BE)
    dv.setInt32(2 + 8 * d + 4, a.lbounds[d]! | 0, false); // lower bound (i32 BE)
  }
  const parts: Uint8Array[] = [header];
  if (hasNulls) {
    const bitmap = new Uint8Array(Math.ceil(elems.length / 8));
    for (let i = 0; i < elems.length; i++) {
      if (elems[i]!.kind === "null") bitmap[i >> 3]! |= 0x80 >> (i % 8);
    }
    parts.push(bitmap);
  }
  for (const e of elems) {
    if (e.kind !== "null") parts.push(encodeValue(elem, e).subarray(1)); // body only (no presence tag)
  }
  return concat(parts);
}

// encodeRangeBody builds a range value's BODY (after the 0x00 present tag, spec/design/ranges.md
// §4): a single flags u8 then the present bound bodies. Flags bits: EMPTY (0), LB_INF (1), UB_INF
// (2), LB_INC (3), UB_INC (4); bits 5–7 reserved 0. An empty range is the lone flags byte 0x01 (no
// bounds follow). Otherwise a finite lower bound (!LB_INF) then a finite upper bound (!UB_INF) each
// contribute the element's value-codec body MINUS the presence tag (the same tag-byte+body split
// array/composite use). The stored value is canonical (§4) — canonicalization happens at parse/cast.
export function encodeRangeBody(elem: ColType, rv: Value & { kind: "range" }): Uint8Array {
  if (rv.empty) return Uint8Array.of(0x01); // RANGE_EMPTY
  let flags = 0;
  if (rv.lower === null) flags |= 0x02; // LB_INF
  if (rv.upper === null) flags |= 0x04; // UB_INF
  if (rv.lowerInc) flags |= 0x08; // LB_INC
  if (rv.upperInc) flags |= 0x10; // UB_INC
  const parts: Uint8Array[] = [Uint8Array.of(flags)];
  if (rv.lower !== null) parts.push(encodeValue(elem, rv.lower).subarray(1)); // body only (no presence tag)
  if (rv.upper !== null) parts.push(encodeValue(elem, rv.upper).subarray(1));
  return concat(parts);
}

// encodeCompositeBody builds a composite value's BODY (after the 0x00 present tag,
// spec/design/composite.md §4): a null bitmap of ceil(field_count/8) bytes (MSB-first — field i is
// bit 0x80 >> (i%8) of byte i/8; a set bit = NULL) followed by each PRESENT field's value-codec body
// in declaration order. A NULL field contributes zero body bytes; a present field's body is its
// encodeValue minus the leading presence tag (a nested composite recurses).
function encodeCompositeBody(fields: ColField[], vals: Value[]): Uint8Array {
  const nbytes = Math.ceil(fields.length / 8);
  const bitmap = new Uint8Array(nbytes);
  const bodies: Uint8Array[] = [];
  for (let i = 0; i < fields.length; i++) {
    const val = vals[i]!;
    if (val.kind === "null") {
      bitmap[i >> 3]! |= 0x80 >> (i % 8);
    } else {
      bodies.push(encodeValue(fields[i]!.type, val).subarray(1)); // strip the leading presence tag
    }
  }
  return concat([bitmap, ...bodies]);
}

// --- jsonb value codec (the tagged-node tree, spec/design/json.md §2) -------------------------
//
// A `jsonb` value's BODY (after the 0x00 present tag) is a self-delimiting depth-first
// serialization of the canonical node tree: every node leads with a one-byte tag (low nibble =
// kind, high nibble = flags, reserved 0). Like array/range, there is NO outer length prefix — the
// tree walks itself, so a large `jsonb` body rides the large-value overflow + LZ4 path opaquely
// (§2). The node tags are NTAG_* below; counts/string lengths are an unsigned LEB128 varint
// (§2.2). A `json` value's body is the text VERBATIM, length-prefixed exactly like `text` (§4).
//
// TS hazards (CLAUDE.md §2): string lengths in the varint are UTF-8 BYTE lengths (a JS string is
// UTF-16), so a string node measures + writes its TextEncoder bytes and reads UTF-8 back; JSON
// numbers are the exact Decimal (the decimal body), never a JS number.

const NTAG_NULL = 0x0;
const NTAG_FALSE = 0x1;
const NTAG_TRUE = 0x2;
const NTAG_NUMBER = 0x3;
const NTAG_STRING = 0x4;
const NTAG_STRING_DICT = 0x5; // reserved — the dictionary door (§3); a reader rejects it XX001
const NTAG_ARRAY = 0x6;
const NTAG_OBJECT = 0x7;

// writeUvarint appends an unsigned LEB128 varint (7 bits/byte, high bit = continuation) — the
// count/length codec for the jsonb node bodies (spec/design/json.md §2.1). `v` is a non-negative
// safe integer (a byte count within a page-bounded record); the loop shifts by /128 (not >>>, which
// is 32-bit in JS) so it stays exact for the whole safe-integer range.
function writeUvarint(out: number[], v: number): void {
  for (;;) {
    const byte = v % 0x80;
    v = Math.floor(v / 0x80);
    if (v === 0) {
      out.push(byte);
      return;
    }
    out.push(byte | 0x80);
  }
}

// encodeVarbytes is the present encoding of a varbytes value — text, bpchar, bytea, json, jsonpath, or
// a varbytes host value: the tag, its byte length as a varint, then the bytes (format.md "Value
// codec", v94).
function encodeVarbytes(body: Uint8Array): Uint8Array {
  const head = [0x00]; // present
  writeUvarint(head, body.length);
  const out = new Uint8Array(head.length + body.length);
  out.set(head);
  out.set(body, head.length);
  return out;
}

// varbytesStart is the offset of the payload of the varbytes body at buf[pos, limit): -1 for a
// truncated body, or a length that is over a u32 or not the shortest encoding: equal values have equal
// bodies, which the encoded-span filters rely on. It leaves the payload's end in varbytesEnd rather
// than allocating a pair, as it runs per array element.
export let varbytesEnd = 0;
export function varbytesStart(buf: Uint8Array, pos: number, limit: number): number {
  let n = 0;
  let mul = 1; // 128^i: a shift would overflow 32 bits on the fifth byte
  for (let i = 0; i < 5 && pos + i < limit; i++) {
    const b = buf[pos + i]!;
    n += (b & 0x7f) * mul;
    mul *= 0x80;
    if ((b & 0x80) !== 0) continue;
    const start = pos + i + 1;
    if ((b === 0 && i > 0) || n > limit - start || n > 0xffff_ffff) return -1;
    varbytesEnd = start + n;
    return start;
  }
  return -1;
}

// takeVarbytes reads the varbytes body at the cursor: a view of its payload. XX001 when it is
// malformed.
function takeVarbytes(buf: Uint8Array, cur: Cursor): Uint8Array {
  const start = varbytesStart(buf, cur.pos, buf.length);
  if (start < 0) throw engineError("data_corrupted", "malformed or truncated value length");
  cur.pos = varbytesEnd;
  return buf.subarray(start, varbytesEnd);
}

// readUvarint reads an unsigned LEB128 varint (inverse of writeUvarint). XX001 on a truncated or
// over-53-bit value (a jsonb count this large cannot fit a page-bounded record). Accumulates with
// `+ byte*mul` (mul = 128^shift) so it stays exact past 32 bits.
function readUvarint(buf: Uint8Array, cur: Cursor): number {
  let result = 0;
  let mul = 1;
  for (;;) {
    const byte = readU8(buf, cur);
    result += (byte & 0x7f) * mul;
    if (!Number.isSafeInteger(result)) {
      throw engineError("data_corrupted", "jsonb varint overflows a safe integer");
    }
    if ((byte & 0x80) === 0) return result;
    mul *= 0x80;
  }
}

// encodeDecimalBody appends a decimal value's BODY (no presence tag): flags(sign) ‖ u16 scale ‖ u16
// ndigits ‖ groups (base-10⁴, MS-first) — the NTAG_NUMBER payload and the inverse of
// decodeDecimalBody. Byte-identical to encodeScalar's decimal arm minus the leading present tag.
function encodeDecimalBody(d: Decimal, out: number[]): void {
  const [neg, scale, groups] = d.toCodec();
  out.push(neg ? 1 : 0);
  out.push((scale >>> 8) & 0xff, scale & 0xff);
  out.push((groups.length >>> 8) & 0xff, groups.length & 0xff);
  for (const g of groups) out.push((g >>> 8) & 0xff, g & 0xff);
}

// encodeJsonbBody serializes a jsonb node tree into `out` (the body bytes — spec/design/json.md
// §2.1). Object members are already in canonical key order (the canonicalizer's invariant); each
// member's key is itself a string node (NTAG_STRING), so the dictionary door covers keys and values
// uniformly. String lengths are UTF-8 byte lengths (the TS hazard).
function encodeJsonbBody(node: JsonNode, out: number[]): void {
  switch (node.kind) {
    case "null":
      out.push(NTAG_NULL);
      return;
    case "bool":
      out.push(node.value ? NTAG_TRUE : NTAG_FALSE);
      return;
    case "number":
      out.push(NTAG_NUMBER);
      encodeDecimalBody(node.dec, out);
      return;
    case "string": {
      out.push(NTAG_STRING);
      const bytes = UTF8.encode(node.value);
      writeUvarint(out, bytes.length);
      for (const b of bytes) out.push(b);
      return;
    }
    case "array":
      out.push(NTAG_ARRAY);
      writeUvarint(out, node.elements.length);
      for (const e of node.elements) encodeJsonbBody(e, out);
      return;
    case "object":
      out.push(NTAG_OBJECT);
      writeUvarint(out, node.members.length);
      for (const m of node.members) {
        out.push(NTAG_STRING);
        const kbytes = UTF8.encode(m.key);
        writeUvarint(out, kbytes.length);
        for (const b of kbytes) out.push(b);
        encodeJsonbBody(m.value, out);
      }
      return;
  }
}

// jsonbBodyBytes returns the encoded body of a jsonb node as a Uint8Array (encodeJsonbBody over a
// fresh accumulator).
function jsonbBodyBytes(node: JsonNode): Uint8Array {
  const out: number[] = [];
  encodeJsonbBody(node, out);
  return Uint8Array.from(out);
}

// decodeJsonbBody deserializes a jsonb node from `buf` at `cur` (inverse of encodeJsonbBody). A
// nonzero flag nibble, the reserved NTAG_STRING_DICT (no dictionary slice yet), or an unknown kind
// is XX001 data_corrupted (spec/design/json.md §3.1/§6.3).
function decodeJsonbBody(buf: Uint8Array, cur: Cursor, mode: DecodeMode): JsonNode {
  return decodeJsonbNode(buf, cur, mode, 0);
}

// decodeJsonbNode is decodeJsonbBody at container nesting `depth`. A conformant engine never writes a
// body deeper than MAX_JSON_DEPTH, so entering a deeper container is XX001 — checked BEFORE
// recursing, which bounds this decoder's own native recursion (spec/design/json.md §6.4).
function decodeJsonbNode(buf: Uint8Array, cur: Cursor, mode: DecodeMode, depth: number): JsonNode {
  const tag = readU8(buf, cur);
  if ((tag & 0xf0) !== 0) {
    throw engineError("data_corrupted", "jsonb node tag has a reserved flag bit set");
  }
  switch (tag & 0x0f) {
    case NTAG_NULL:
      return { kind: "null" };
    case NTAG_FALSE:
      return { kind: "bool", value: false };
    case NTAG_TRUE:
      return { kind: "bool", value: true };
    case NTAG_NUMBER: {
      const v = decodeDecimalBody(buf, cur, mode);
      if (mode === "skip") return { kind: "null" }; // placeholder (decimal body advanced, not built)
      if (v.kind !== "decimal")
        throw engineError("data_corrupted", "jsonb number is not a decimal");
      return { kind: "number", dec: v.dec };
    }
    case NTAG_STRING: {
      const s = decodeJsonbString(buf, cur, mode);
      if (mode === "skip") return { kind: "null" }; // placeholder
      return { kind: "string", value: s };
    }
    case NTAG_STRING_DICT:
      throw engineError(
        "data_corrupted",
        "jsonb string-dictionary reference before the dictionary slice",
      );
    case NTAG_ARRAY: {
      const inner = jsonbDescend(depth);
      const count = readUvarint(buf, cur);
      const elements: JsonNode[] = [];
      for (let i = 0; i < count; i++) {
        const e = decodeJsonbNode(buf, cur, mode, inner);
        if (mode === "construct") elements.push(e);
      }
      return { kind: "array", elements };
    }
    case NTAG_OBJECT: {
      const inner = jsonbDescend(depth);
      const count = readUvarint(buf, cur);
      const members: { key: string; value: JsonNode }[] = [];
      for (let i = 0; i < count; i++) {
        // Each member's key is a string node (NTAG_STRING / reserved NTAG_STRING_DICT).
        const ktag = readU8(buf, cur);
        if ((ktag & 0xf0) !== 0) {
          throw engineError("data_corrupted", "jsonb object key tag has a reserved flag bit set");
        }
        const k = ktag & 0x0f;
        if (k === NTAG_STRING_DICT) {
          throw engineError(
            "data_corrupted",
            "jsonb string-dictionary reference before the dictionary slice",
          );
        }
        if (k !== NTAG_STRING) {
          throw engineError("data_corrupted", "jsonb object key is not a string node");
        }
        const key = decodeJsonbString(buf, cur, mode);
        const value = decodeJsonbNode(buf, cur, mode, inner);
        if (mode === "construct") members.push({ key, value });
      }
      return { kind: "object", members };
    }
    default:
      throw engineError("data_corrupted", "unknown jsonb node tag");
  }
}

// jsonbDescend enters one jsonb container level while decoding: the new depth, or XX001 past
// MAX_JSON_DEPTH (spec/design/json.md §6.4 gate 3).
function jsonbDescend(depth: number): number {
  if (depth >= MAX_JSON_DEPTH) {
    throw engineError(
      "data_corrupted",
      `jsonb nesting depth exceeds the maximum of ${MAX_JSON_DEPTH}`,
    );
  }
  return depth + 1;
}

// decodeJsonbString reads a NTAG_STRING payload (varint len ‖ UTF-8 bytes) after its tag has been
// consumed. Decodes UTF-8 BYTES (not UTF-16 units) back to a JS string; non-UTF-8 is XX001. In "skip"
// mode it advances past the bytes and returns "" (no decode / no validation — lazy-record.md §6).
function decodeJsonbString(buf: Uint8Array, cur: Cursor, mode: DecodeMode): string {
  const len = readUvarint(buf, cur);
  const bytes = take(buf, cur, len);
  if (mode === "skip") return "";
  try {
    return UTF8_DECODE.decode(bytes);
  } catch {
    throw engineError("data_corrupted", "non-UTF-8 jsonb string");
  }
}

// encodeFixedDecimal is a fixed-width numeric(p,s) column's value (format.md "Fixed-width column
// slot"): the presence tag, then the slot. The leaf writes the slot alone (writeFixedBody); the tag
// keeps the encodeValue shape.
function encodeFixedDecimal(fd: FixedDec, v: Value): Uint8Array {
  if (v.kind === "null") return Uint8Array.of(0x01);
  const out = new Uint8Array(1 + fd.width); // out[0] = 0x00: present
  writeFixedDecimal(out, 1, fd, v);
  return out;
}

const UNSCALED = { hi: 0, lo: 0 };

// writeFixedDecimal writes a present fixed-width decimal's slot at out[off..]: the value's unscaled
// integer at the column's scale in the integer body of the slot's width (big-endian, sign bit
// flipped — the i16/i32/i64 bytes). Store-coercion has already rounded the value to the scale and
// checked it against the precision, so it always fits; a value that does not reached the codec
// uncoerced, and is refused rather than cut.
//
// A decimal-class host column naming decimal_io (v89) holds host values carrying the decimal; the slot
// is the carried decimal's.
function writeFixedDecimal(out: Uint8Array, off: number, fd: FixedDec, v: Value): void {
  if (v.kind === "host" && v.carried !== undefined) v = v.carried;
  if (v.kind !== "decimal") {
    throw new Error(`BUG: a ${v.kind} value stored in a fixed-width decimal column`);
  }
  const d = v.dec;
  if (fd.width === 16) {
    writeWideDecimal(out, off, fd.scale, d);
    return;
  }
  const w = UNSCALED;
  if (!d.unscaledWords(fd.scale, w)) throw fixedDecimalBug();
  const hi = w.hi;
  const lo = w.lo;
  if (fd.width === 8) {
    // The magnitude must fit i64: at most 2^63 - 1, or exactly 2^63 when negative.
    if (hi > 0x80000000 || (hi === 0x80000000 && (lo !== 0 || !d.neg))) throw fixedDecimalBug();
    let h = hi;
    let l = lo;
    if (d.neg) {
      // Two's complement of the 64-bit magnitude.
      l = -lo >>> 0;
      h = (~hi + (lo === 0 ? 1 : 0)) >>> 0;
    }
    h = (h ^ 0x80000000) >>> 0; // the sign-bit flip
    out[off] = h >>> 24;
    out[off + 1] = (h >>> 16) & 0xff;
    out[off + 2] = (h >>> 8) & 0xff;
    out[off + 3] = h & 0xff;
    out[off + 4] = l >>> 24;
    out[off + 5] = (l >>> 16) & 0xff;
    out[off + 6] = (l >>> 8) & 0xff;
    out[off + 7] = l & 0xff;
    return;
  }
  const bias = fd.width === 4 ? 0x80000000 : 0x8000;
  if (hi !== 0 || lo > bias || (lo === bias && !d.neg)) throw fixedDecimalBug();
  const u = (d.neg ? -lo : lo) + bias; // in [0, 2·bias)
  if (fd.width === 4) {
    out[off] = u >>> 24;
    out[off + 1] = (u >>> 16) & 0xff;
    out[off + 2] = (u >>> 8) & 0xff;
    out[off + 3] = u & 0xff;
  } else {
    out[off] = u >>> 8;
    out[off + 1] = u & 0xff;
  }
}

const UNSCALED4 = [0, 0, 0, 0];

// writeWideDecimal writes a 16-byte slot (format v61): the unscaled integer as a 128-bit two's
// complement, big-endian with the sign bit flipped, from its four 32-bit magnitude words — no bigint.
function writeWideDecimal(out: Uint8Array, off: number, scale: number, d: Decimal): void {
  const w = UNSCALED4;
  if (!d.unscaledWords4(scale, w)) throw fixedDecimalBug();
  // The magnitude must fit i128: below 2^127, or exactly 2^127 when negative.
  const top = w[3]!;
  if (top > 0x80000000 || (top === 0x80000000 && ((w[2]! | w[1]! | w[0]!) !== 0 || !d.neg))) {
    throw fixedDecimalBug();
  }
  if (d.neg) {
    // Two's complement over four words: invert, then add one with the carry.
    let carry = 1;
    for (let k = 0; k < 4; k++) {
      const t = (~w[k]! >>> 0) + carry;
      carry = t > 0xffffffff ? 1 : 0;
      w[k] = t >>> 0;
    }
  }
  w[3] = (w[3]! ^ 0x80000000) >>> 0; // the sign-bit flip
  for (let k = 0; k < 4; k++) {
    const x = w[3 - k]!;
    const at = off + 4 * k;
    out[at] = x >>> 24;
    out[at + 1] = (x >>> 16) & 0xff;
    out[at + 2] = (x >>> 8) & 0xff;
    out[at + 3] = x & 0xff;
  }
}

// readWideDecimal reads a 16-byte slot at off (format v61), the inverse of writeWideDecimal. Every bit
// pattern is a value.
function readWideDecimal(buf: Uint8Array, off: number, scale: number): Decimal {
  const w = [0, 0, 0, 0];
  for (let k = 0; k < 4; k++) {
    const at = off + 4 * k;
    w[3 - k] = ((buf[at]! << 24) | (buf[at + 1]! << 16) | (buf[at + 2]! << 8) | buf[at + 3]!) >>> 0;
  }
  w[3] = (w[3]! ^ 0x80000000) >>> 0; // undo the flip: w is the two's complement
  const neg = w[3]! >= 0x80000000;
  if (neg) {
    // The magnitude is the two's complement of the 128-bit value.
    let carry = 1;
    for (let k = 0; k < 4; k++) {
      const t = (~w[k]! >>> 0) + carry;
      carry = t > 0xffffffff ? 1 : 0;
      w[k] = t >>> 0;
    }
  }
  return Decimal.fromUnscaledWords4(neg, w, scale);
}

// slotDecimal is a fixed-width decimal slot's decoded decimal as a value of a decimal_io host column
// (v89, builtin-registration.md §7 step 7f): a host value of e carrying it (a NULL, or a skipped
// read's placeholder, unchanged).
function slotDecimal(e: HostTypeEntry, v: Value): Value {
  return v.kind === "decimal" ? hostClassValueOf(e, v) : v;
}

function fixedDecimalBug(): Error {
  return new Error("BUG: a decimal outside its column's typmod reached the leaf codec");
}

// readFixedDecimal reads a fixed-width decimal slot at cur: the unscaled integer, at the column's
// scale (format.md v51). Every bit pattern is a value, as for an integer column. No bigint: a 2- or
// 4-byte slot and an 8-byte slot inside the safe integers build the decimal from one number; a wider
// 8-byte value divides its two 32-bit words.
function readFixedDecimal(fd: FixedDec, buf: Uint8Array, cur: Cursor, mode: DecodeMode): Value {
  const off = cur.pos;
  const width = fd.width;
  if (width > buf.length - off) {
    throw engineError("data_corrupted", "unexpected end of page data");
  }
  cur.pos = off + width;
  if (mode === "skip") return nullValue();
  if (width === 16) return decimalValue(readWideDecimal(buf, off, fd.scale));
  if (width === 2) {
    return decimalValue(
      Decimal.fromUnscaledNumber(((buf[off]! << 8) | buf[off + 1]!) - 0x8000, fd.scale),
    );
  }
  const first =
    ((buf[off]! << 24) | (buf[off + 1]! << 16) | (buf[off + 2]! << 8) | buf[off + 3]!) >>> 0;
  if (width === 4) {
    return decimalValue(Decimal.fromUnscaledNumber(first - 0x80000000, fd.scale));
  }
  const lo =
    ((buf[off + 4]! << 24) | (buf[off + 5]! << 16) | (buf[off + 6]! << 8) | buf[off + 7]!) >>> 0;
  // The sign-flipped high word as a signed 32-bit value: within ±2^21 the whole value is below 2^53
  // in magnitude, exact in a JS number.
  const top = first - 0x80000000;
  if (top >= -0x200000 && top < 0x200000) {
    return decimalValue(Decimal.fromUnscaledNumber(top * 4294967296 + lo, fd.scale));
  }
  if (top >= 0) return decimalValue(Decimal.fromUnscaledWords(false, top, lo, fd.scale));
  // Negative: the magnitude is the two's complement of the 64-bit value.
  const mlo = -lo >>> 0;
  const mhi = (~top + (lo === 0 ? 1 : 0)) >>> 0;
  return decimalValue(Decimal.fromUnscaledWords(true, mhi, mlo, fd.scale));
}

// encodeScalar is the scalar value codec (the body of encodeValue for a scalar ColType). A 1-byte
// presence tag (0x01 = NULL), then the type's present-value body. Integers reuse the order-preserving
// key encoding; text is where the seam diverges — a stored text value needs no ordering, so it is a
// varint byte-length + UTF-8 bytes (collation C, verbatim; encodeVarbytes). boolean is a single
// bool-byte body — 0x00 false, 0x01 true (types.md §9).
function encodeScalar(ty: ScalarType, v: Value): Uint8Array {
  if (v.kind === "null") return encodeNullable(ty, null);
  // A host value is encoded as the value of its class (host-types.md §8); ty is the column's
  // carrier scalar. bytes(n): a fixed n-byte body, NO length prefix (format.md; uuid's). varbytes
  // (bytea's, the preloaded type, among them): the compact length-prefixed body text shares, the raw
  // bytes verbatim (no UTF-8).
  if (v.kind === "host") {
    const body = v.body;
    if (body !== undefined) {
      if (ty === "bytes") {
        const out = new Uint8Array(1 + body.length);
        out[0] = 0x00; // present
        out.set(body, 1);
        return out;
      }
      return encodeVarbytes(body);
    }
    v = hostCarrier(v);
  }
  if (v.kind === "unfetched") {
    // An unfetched reference is resolved before any encode/plan (the scan layer for reads,
    // the commit encoder writes a deferred value from its stored bytes — large-values.md §15).
    throw new Error("BUG: encoding an unfetched large value");
  }
  if (v.kind === "text" || v.kind === "bpchar") {
    return encodeVarbytes(UTF8.encode(v.text));
  }
  if (v.kind === "bool") {
    return new Uint8Array([0x00, v.value ? 0x01 : 0x00]); // present tag + bool-byte
  }
  if (v.kind === "decimal") {
    // Decimal value codec (spec/fileformat/format.md): tag, flags (sign), u16 scale, u16
    // ndigits, then that many big-endian base-10^4 coefficient groups (MS-first).
    const [neg, scale, groups] = v.dec.toCodec();
    const out = new Uint8Array(6 + groups.length * 2);
    out[0] = 0x00; // present
    out[1] = neg ? 1 : 0; // flags: bit0 = sign
    out[2] = (scale >>> 8) & 0xff;
    out[3] = scale & 0xff;
    out[4] = (groups.length >>> 8) & 0xff;
    out[5] = groups.length & 0xff;
    for (let i = 0; i < groups.length; i++) {
      out[6 + i * 2] = (groups[i]! >>> 8) & 0xff;
      out[7 + i * 2] = groups[i]! & 0xff;
    }
    return out;
  }
  if (v.kind === "timestamp" || v.kind === "timestamptz") {
    // Timestamps store their i64 microsecond instant via the same fixed-width codec as
    // i64 (spec/design/timestamp.md §6).
    return encodeNullable(ty, v.micros);
  }
  if (v.kind === "date") {
    // A date stores its i32 day count via the same fixed-width (4-byte) order-preserving codec
    // as i32 (spec/design/date.md).
    return encodeNullable(ty, v.days);
  }
  if (v.kind === "time") {
    // A time stores its i64 µs since midnight as a timestamp does (spec/design/time.md §5).
    return encodeNullable(ty, v.micros);
  }
  if (v.kind === "interval") {
    // Fixed 16-byte body: i32 months, i32 days, i64 micros — big-endian two's-complement, no
    // sign-flip (a value codec, not an order-preserving key) — spec/fileformat/format.md.
    const out = new Uint8Array(1 + 16);
    out[0] = 0x00; // present
    const dv = new DataView(out.buffer);
    dv.setInt32(1, v.iv.months, false);
    dv.setInt32(5, v.iv.days, false);
    dv.setBigInt64(9, v.iv.micros, false);
    return out;
  }
  if (v.kind === "f64") {
    // 8 IEEE bytes, big-endian, no length prefix (fixed-width like uuid/timestamp). Stored VERBATIM
    // for every value EXCEPT NaN: a -0.0 keeps its sign bit and ±Inf/finite keep theirs, but a NaN
    // is canonicalized to the single quiet pattern 0x7FF8000000000000. A NaN's payload is
    // core-specific (Go's math.NaN() is …001, hardware Inf-Inf is the negative 0xFFF8…), so the
    // codec pins it cross-core (spec/design/float.md §10, determinism.md §4); the -0→+0 collapse is
    // a compare/key concern only, NOT applied here. (V8 already materializes a canonical NaN, so the
    // branch is belt-and-suspenders parity with the Rust/Go codecs.)
    const out = new Uint8Array(1 + 8);
    out[0] = 0x00; // present
    const dv = new DataView(out.buffer);
    if (Number.isNaN(v.value)) dv.setBigUint64(1, 0x7ff8000000000000n, false);
    else dv.setFloat64(1, v.value, false); // big-endian
    return out;
  }
  if (v.kind === "f32") {
    // 4 IEEE bytes, big-endian. v.value is already Math.fround'd (binary32), so setFloat32 stores it
    // without further rounding loss. NaN is canonicalized to 0x7FC00000 (see f64 above).
    const out = new Uint8Array(1 + 4);
    out[0] = 0x00; // present
    const dv = new DataView(out.buffer);
    if (Number.isNaN(v.value)) dv.setUint32(1, 0x7fc00000, false);
    else dv.setFloat32(1, v.value, false); // big-endian
    return out;
  }
  if (v.kind === "json" || v.kind === "jsonpath") {
    // json: the verbatim text body, length-prefixed exactly like text (spec/design/json.md §4);
    // jsonpath: its canonical text, stored exactly as json's (jsonpath.md §1, format v75).
    return encodeVarbytes(UTF8.encode(v.text));
  }
  if (v.kind === "jsonb") {
    // jsonb: present tag, then the self-delimiting tagged-node tree (spec/design/json.md §2).
    const body = jsonbBodyBytes(v.node);
    const out = new Uint8Array(1 + body.length);
    out[0] = 0x00; // present
    out.set(body, 1);
    return out;
  }
  if (v.kind !== "int") throw engineError("data_corrupted", "cannot store a non-integer value");
  return encodeNullable(ty, v.int);
}

// ByteWriter accumulates big-endian bytes for a variable-length item, in a byte buffer that doubles
// as it fills.
class ByteWriter {
  private buf = new Uint8Array(64);
  private len = 0;
  private room(n: number): void {
    if (this.len + n <= this.buf.length) return;
    let cap = this.buf.length * 2;
    while (cap < this.len + n) cap *= 2;
    const nb = new Uint8Array(cap);
    nb.set(this.buf.subarray(0, this.len));
    this.buf = nb;
  }
  u8(v: number): void {
    this.room(1);
    this.buf[this.len++] = v & 0xff;
  }
  u16(v: number): void {
    this.room(2);
    this.buf[this.len++] = (v >>> 8) & 0xff;
    this.buf[this.len++] = v & 0xff;
  }
  u32(v: number): void {
    this.room(4);
    this.buf[this.len++] = (v >>> 24) & 0xff;
    this.buf[this.len++] = (v >>> 16) & 0xff;
    this.buf[this.len++] = (v >>> 8) & 0xff;
    this.buf[this.len++] = v & 0xff;
  }
  // i64 writes an 8-byte big-endian two's-complement i64 (a value-codec context, not a key —
  // the interval-micros / sequence-field encoding).
  i64(v: bigint): void {
    const u = BigInt.asUintN(64, v);
    this.u32(Number(u >> 32n));
    this.u32(Number(u & 0xffffffffn));
  }
  bytes(b: Uint8Array): void {
    this.room(b.length);
    this.buf.set(b, this.len);
    this.len += b.length;
  }
  toBytes(): Uint8Array {
    return this.buf.slice(0, this.len);
  }
}

function concat(parts: Uint8Array[]): Uint8Array {
  let total = 0;
  for (const p of parts) total += p.length;
  const out = new Uint8Array(total);
  let off = 0;
  for (const p of parts) {
    out.set(p, off);
    off += p.length;
  }
  return out;
}

// isSpillable reports whether a value of this type can be stored out-of-line (a variable-length
// type). Fixed-width scalars are tiny and always stay inline (spec/design/large-values.md §12). A
// COMPOSITE is treated as spillable — its opaque inline body spills via the same overflow + LZ4 path
// when a record exceeds RECORD_MAX (spec/design/composite.md §4); a small composite is never actually
// chosen by the plan.
function isSpillable(ty: ColType): boolean {
  if (ty.kind === "composite") return true;
  // An enum body is at most 256 bytes: it always stays inline (enum.md §4).
  if (ty.kind === "enum") return false;
  // An array's opaque inline body spills via the same overflow + LZ4 path (array.md §4).
  if (ty.kind === "array") return true;
  // A range's body is its flags byte + bound bodies; a numrange over huge decimals could exceed
  // RECORD_MAX, so it rides the same overflow + LZ4 path. A discrete range (tiny, fixed-width
  // bounds) is never actually chosen by the plan (spec/design/ranges.md §4).
  if (ty.kind === "range") return true;
  // A fixed-width decimal slot never leaves its leaf (format.md v51).
  if (ty.fixedDec !== undefined) return false;
  // A variable-width layout class (layout-classes.md §3): varbytes (text, bpchar, bytea, json — a
  // host body is a bytea's), jsonb, and decimal unless the column has a fixed slot. json/jsonb are
  // variable-length document bodies that ride the same overflow + LZ4 path as text/bytea when a
  // record exceeds RECORD_MAX (spec/design/json.md §2/§4).
  return classVariable(ty.scalar);
}

// pagePayload is the page payload capacity C = pageSize − PAGE_HEADER — the bytes a single page has
// for body content (the B-tree split threshold and the overflow-chain slab size). The in-memory
// store, the whole-image serializer, and the cost meter must all use this one value, or the split
// decision diverges from the serialized layout (the `−12` drift that PAGE_HEADER's v7 growth to 16
// silently introduced — format.md §7).
export function pagePayload(pageSize: number): number {
  return pageSize - PAGE_HEADER;
}

// Sealer builds a body page's stored bytes — the one place they are made (format.md *Page header*;
// encrypted.md §4). A plaintext page is the header + payload with its CRC; an encrypted page is the
// same plaintext over capacity C, with a zero CRC field and, on a chain page, its successor's tag
// leading the payload, sealed under the database's page key. page returns the bytes and the tag a
// pointer to the page binds (NO_TAG in a plaintext file).
export class Sealer {
  readonly ps: number;
  readonly cap: Cap;
  readonly codec: PageCodec | null;
  // stamp is the txid16 every page this sealer builds carries at header offset 2 (manifest-crc32.md
  // §2.1; 0 when unstamped).
  readonly stamp: number;

  constructor(ps: number, codec: PageCodec | null, stamp = 0) {
    this.ps = ps;
    this.cap = capOf(ps, codec !== null);
    this.codec = codec;
    this.stamp = stamp;
  }

  // stamped is this sealer for a commit at txid: every page it builds carries that commit's stamp.
  stamped(txid: bigint): Sealer {
    return new Sealer(this.ps, this.codec, stampOf(txid));
  }

  static plain(ps: number): Sealer {
    return new Sealer(ps, null);
  }

  // of is the sealer for a database whose paging context is paging (null: an in-memory or temp
  // store's bare engine, always plaintext).
  static of(ps: number, paging: SharedPaging | null): Sealer {
    return new Sealer(ps, paging?.codec() ?? null);
  }

  // page builds body page index. next/nextTag name the successor of a chain page (catalog, overflow,
  // free-list), else 0/NO_TAG.
  page(
    index: number,
    pageType: number,
    flags: number,
    itemCount: number,
    next: number,
    nextTag: Uint8Array,
    payload: Uint8Array,
  ): { bytes: Uint8Array; tag: Uint8Array } {
    const codec = this.codec;
    if (codec === null) {
      const p = makePage(this.ps, pageType, itemCount, next, payload, this.stamp);
      if (flags !== 0) {
        p[1] = flags;
        new DataView(p.buffer, p.byteOffset, p.byteLength).setUint32(12, pageCrc(p), false);
      }
      return { bytes: p, tag: NO_TAG };
    }
    const chain = pageType === PAGE_OVERFLOW || pageType === PAGE_FREELIST;
    const lead = chain ? this.cap.tag : 0;
    if (lead + payload.length > this.cap.c) {
      throw engineError("data_corrupted", "page payload overflows its page");
    }
    const p = new Uint8Array(this.ps);
    const dv = new DataView(p.buffer);
    p[0] = pageType;
    p[1] = flags;
    dv.setUint16(2, this.stamp, false); // sealed with the page
    dv.setUint32(4, itemCount, false);
    dv.setUint32(8, next, false);
    if (chain) p.set(nextTag, PAGE_HEADER);
    p.set(payload, PAGE_HEADER + lead);
    const tag = codec.sealBody(index, p);
    return { bytes: p, tag };
  }
}

// chainContent is the content of a parsed chain page (catalog, overflow, free-list) in tagLen's
// layout: its successor pointer and tag, and the bytes after the successor's tag (encrypted.md §2).
// metaAuthenticates reports whether paging's key authenticates the meta in slot 0 under either slot
// index — a page client's test that a rekey has not left its held key stale (encrypted.md §14). True in
// plaintext, and for a meta that does not parse (the load reports that).
export function metaAuthenticates(paging: SharedPaging): boolean {
  const codec = paging.codec();
  if (codec === null) return true;
  const block = paging.readBlock(0);
  const meta = parseCommitMeta(block, paging.pageSize(), 0xffff_ffff);
  if (meta === null) return true;
  const chain = runSync(manifestChainSteps(meta, (p) => paging.readPageSteps(p)));
  for (const slot of [0, 1]) {
    try {
      codec.verifyMeta(slot, block, chain);
      return true;
    } catch {
      // Try the other slot index.
    }
  }
  return false;
}

// chainStep is one step along a chain (catalog, overflow, free list) of a page read through its pointer:
// the page's type and its bound successor pointer (encrypted.md §2; the tag is NO_TAG in plaintext).
export function chainStep(
  block: Uint8Array,
  cap: Cap,
): { pageType: number; next: number; nextTag: Uint8Array } {
  const pg = parsePage(block);
  const { next, nextTag } = chainContent(pg, cap.tag);
  return { pageType: pg.pageType, next, nextTag };
}

function chainContent(
  pg: Page,
  tagLen: number,
): { next: number; nextTag: Uint8Array; content: Uint8Array } {
  if (tagLen === 0) return { next: pg.nextPage, nextTag: NO_TAG, content: pg.payload };
  if (pg.payload.length < tagLen) throw engineError("data_corrupted", "chain page too short");
  const nextTag = pg.payload.slice(0, tagLen);
  if (pg.nextPage === 0 && !isNoTag(nextTag)) {
    throw engineError("data_corrupted", "the last chain page carries a successor tag");
  }
  return { next: pg.nextPage, nextTag, content: pg.payload.subarray(tagLen) };
}

// readPointer reads a pointer in tagLen's layout at cur: the u32 index, then the tag when bound. A
// pointer to no page carries a zero tag.
export function readPointer(
  buf: Uint8Array,
  cur: Cursor,
  tagLen: number,
): { page: number; tag: Uint8Array } {
  const page = readU32(buf, cur);
  if (tagLen === 0) return { page, tag: NO_TAG };
  const tag = take(buf, cur, tagLen).slice();
  if (page === 0 && !isNoTag(tag)) {
    throw engineError("data_corrupted", "a pointer to no page carries a tag");
  }
  return { page, tag };
}

// writePointer appends a pointer in cap's layout: the u32 index, then the tag when bound.
function writePointer(w: ByteWriter, page: number, tag: Uint8Array | undefined, cap: Cap): void {
  w.u32(page);
  if (cap.tag !== 0) w.bytes(tag ?? NO_TAG);
}

// recordMaxFor is the largest a single LEAF record may serialize to and still satisfy the B+tree
// split contract — RECORD_MAX(K) = (C − max(12, 12+16·K))/2 where C = capacity is the page payload
// and K the value-column count (format.md "Why the record cap"). The value is deliberately KEPT
// from v23 (bplus-reshape.md §4.2), re-derived leaf-only: the worst-case (all-variable) two-record
// leaf overhead is 12 + 13·K ≤ 12 + 16·K, so a two-record leaf never overflows. The spill planner
// reduces a record to ≤ this by externalizing values.
function recordMaxFor(capacity: number, k: number): number {
  return Math.max(0, Math.floor((capacity - (RECORD_MAX_RESERVE + 16 * k)) / 2));
}

// fixedValueWidth is the storage width of a FIXED-WIDTH column's value body (the dense leaf slot
// stride — format.md v24 "Leaf node"), or null for a VARIABLE-WIDTH column (text / bytea / json /
// jsonb / composite / array / range, and a decimal column that is not numeric(p,s) with p <= 18 —
// exactly the spillable set). The class decides the
// column's leaf region shape: fixed-width regions are bitmap + dense untagged slots; variable
// regions are a value directory + tagged codec bytes (NULL = a zero-length span).
export function fixedValueWidth(ty: ColType): number | null {
  if (ty.kind !== "scalar") return null; // composite / array / range are variable-width
  if (ty.fixedDec !== undefined) return ty.fixedDec.width;
  // A bytes(n) host column's body is its n bytes (host-types.md §8): n of its use's class
  // (layout-classes.md §13.7 7i), never the entry's.
  if (ty.host !== undefined && ty.scalar === "bytes") return ty.hostWidth!;
  // Every type whose layout class has a constant body width (layout-classes.md §3); a varbytes,
  // decimal (without a slot) or jsonb body is variable. A host column takes its class's carrier.
  const w = classBodyWidth(ty.scalar);
  return w > 0 ? w : null;
}

// stringPayload reports whether a column's content payload P(v) is a resident value's string body
// verbatim — a string layout class (varbytes: text, bpchar, bytea, json; a host body is a bytea's —
// layout-classes.md §3). A leaf stores such a column's inline values bare (tag 0x05 and the bytes,
// format.md "Leaf node") and may store the column as a dictionary; its resolved value size is its
// stored payload length (large-values.md §16).
export function stringPayload(ty: ColType): boolean {
  return ty.kind === "scalar" && classString(ty.scalar);
}

// isElided reports whether a table column has no leaf region: a leading primary-key member whose value
// its key reproduces (markKeyColumns).
function isElided(ty: ColType): boolean {
  return ty.kind === "scalar" && ty.keyAt !== undefined && ty.keyAt !== 0;
}

// keyDerivable reports whether a column of type ty, as a primary-key member, has a fixed-width key
// encoding that is byte for byte its value body: a class whose key IS its body at a constant width —
// bool, int*, bytes(n) (layout-classes.md §3). Floats and interval are excluded: their keys
// canonicalize (−0, NaN payloads, interval normalization).
function keyDerivable(ty: ColType): boolean {
  if (ty.kind !== "scalar" || ty.fixedDec !== undefined) return false;
  return keyIsBodyFixed(ty.scalar);
}

// markKeyColumns returns colTypes with keyAt set on the leading run of key-derivable primary-key
// columns (pk is the member ordinals in key order; format.md "Elided key columns"). The run stops at
// the first member that is not key-derivable, since key offsets after it are not fixed. A copy: the
// caller's array and its ColType objects may be shared.
export function markKeyColumns(colTypes: ColType[], pk: number[]): ColType[] {
  // A column type may arrive already marked for another primary key (a rebuilt table's store types).
  const out = colTypes.map((ty) =>
    ty.kind === "scalar" && ty.keyAt !== undefined ? { ...ty, keyAt: undefined } : ty,
  );
  let at = 0;
  for (const c of pk) {
    const ty = out[c];
    if (ty === undefined || !keyDerivable(ty) || ty.kind !== "scalar") break;
    out[c] = { ...ty, keyAt: at + 1 };
    at += fixedValueWidth(ty)!;
  }
  return out;
}

// tableKeyLen is the length of every storage key of a table with these column types and primary key
// (member ordinals in key order), or 0 when keys vary in length (format.md "Leaf node", fixed_key). A
// table without a primary key is keyed by its 8-byte synthetic rowid; a primary key is fixed-length
// when every member is a scalar with a fixed-width key encoding.
export function tableKeyLen(colTypes: ColType[], pk: number[]): number {
  if (pk.length === 0) return 8;
  let total = 0;
  for (const c of pk) {
    const ty = colTypes[c];
    // The class's constant KEY width (layout-classes.md §3) — interval's 16-byte span included; a
    // numeric(p,s) column's key is the variable-width decimal key, whatever its leaf slot.
    if (ty === undefined || ty.kind !== "scalar") return 0;
    // A bytes(n) host column's key is its n bytes, unframed (host-types.md §8).
    const w =
      ty.host !== undefined && ty.scalar === "bytes" ? ty.hostWidth! : classKeyWidth(ty.scalar);
    if (w === 0) return 0;
    total += w;
  }
  return total > 0xffff ? 0 : total;
}

// forEligible reports whether a stored column's value body is the sign-flipped big-endian integer body
// (the integers, the date/time instants, and a fixed-width numeric(p,s) slot), so a leaf may write it
// as base plus offsets (format.md "Leaf node", kind 1).
function forEligible(ty: ColType): boolean {
  if (ty.kind !== "scalar" || isElided(ty)) return false;
  // The 16-byte slot (format v61) is always a plain region.
  if (ty.fixedDec !== undefined) return ty.fixedDec.width !== 16;
  // A bytes(2|4|8) host type, read as the integer its body would encode (host-types.md §8).
  if (ty.host !== undefined && ty.scalar === "bytes") {
    const w = ty.hostWidth!;
    return w === 2 || w === 4 || w === 8;
  }
  // An integer class (layout-classes.md §3).
  return classInteger(ty.scalar);
}

// bitEligible reports a stored column of class bool (format.md "Leaf node", kind 7; leaf_bits.ts): a
// boolean (a domain over one included) or a bool-class host column, whose ColType carries the boolean
// carrier scalar. An elided key column is not stored and so not eligible; a composite, array or range
// is never a scalar column.
function bitEligible(ty: ColType): boolean {
  return (
    ty.kind === "scalar" && !isElided(ty) && ty.fixedDec === undefined && isClass(ty.scalar, "bool")
  );
}

// arrElemWidth is the element width of a column a leaf may write as packed integer arrays (format.md
// "Leaf node", kind 4) — an array of an integer layout class (i16[] / i32[] / i64[], date[], time[],
// timestamp[], timestamptz[]) — or 0.
function arrElemWidth(ty: ColType): number {
  if (ty.kind !== "array" || ty.elem.kind !== "scalar" || ty.elem.fixedDec !== undefined) return 0;
  return packedArrayElemWidth(ty.elem.scalar);
}

// packedArrayElemWidth is the element width of an array the packed element region (kind 4) serves, 0
// for none: an integer class's body width (layout-classes.md §3) — the integers, date, time and the
// two timestamps, whose bodies are all the int-be-signflip codec.
function packedArrayElemWidth(s: ScalarType): number {
  return classInteger(s) ? classBodyWidth(s) : 0;
}

// forSlotValue is a base-plus-offsets column's present value as the signed integer its slot holds.
// The slot's unsigned image is this plus 2^(8w−1) (the sign-bit flip), so differences and order are
// the same in either domain.
function forSlotValue(ty: ColType, v: Value): bigint {
  // A decimal_io host column's value is its carried decimal's slot (v89).
  if (v.kind === "host" && v.carried !== undefined) v = v.carried;
  switch (v.kind) {
    case "int":
      return v.int;
    case "host": {
      // An integer-class host value is its integer; a bytes(2|4|8) body is the big-endian integer
      // its bytes are, less the sign-flip bias (host-types.md §8).
      if (v.body === undefined) {
        // A bool-class value is never in a base-plus-offsets column.
        if (v.int === undefined) break;
        return v.int;
      }
      let u = 0n;
      for (const b of v.body) u = (u << 8n) | BigInt(b);
      return u - (1n << BigInt(8 * v.body.length - 1));
    }
    case "date":
      return v.days;
    case "timestamp":
    case "timestamptz":
    case "time":
      return v.micros;
    case "decimal": {
      const fd = ty.kind === "scalar" ? ty.fixedDec : undefined;
      if (fd === undefined) break;
      const w = UNSCALED;
      if (!v.dec.unscaledWords(fd.scale, w)) throw fixedDecimalBug();
      const mag = (BigInt(w.hi) << 32n) | BigInt(w.lo);
      return v.dec.neg ? -mag : mag;
    }
  }
  throw new Error(`BUG: a ${v.kind} value in a base-plus-offsets leaf column`);
}

// forSlotNum is forSlotValue as a number, for a column of width 4 or less.
function forSlotNum(ty: ColType, v: Value): number {
  if (v.kind === "host" && v.carried !== undefined) v = v.carried;
  switch (v.kind) {
    case "int":
      return Number(v.int);
    case "host": {
      if (v.body === undefined) {
        if (v.int === undefined) break;
        return Number(v.int);
      }
      let u = 0;
      for (const b of v.body) u = u * 256 + b;
      return u - 2 ** (8 * v.body.length - 1);
    }
    case "date":
      return Number(v.days);
    case "decimal": {
      const fd = ty.kind === "scalar" ? ty.fixedDec : undefined;
      if (fd === undefined) break;
      const w = UNSCALED;
      if (!v.dec.unscaledWords(fd.scale, w) || w.hi !== 0) throw fixedDecimalBug();
      return v.dec.neg ? -w.lo : w.lo;
    }
  }
  throw new Error(`BUG: a ${v.kind} value in a narrow base-plus-offsets leaf column`);
}

// binaryString maps bytes to a string, one code unit per byte — a Map / Set key that is equal exactly
// when the bytes are. An ASCII string is its own UTF-8 bytes' binary string.
function binaryString(b: Uint8Array): string {
  if (b.length <= 4096) return String.fromCharCode.apply(null, b as unknown as number[]);
  let out = "";
  for (let at = 0; at < b.length; at += 4096) {
    out += String.fromCharCode.apply(null, b.subarray(at, at + 4096) as unknown as number[]);
  }
  return out;
}

// ASCII_ONLY matches a string whose UTF-8 encoding is its code units.
// biome-ignore lint/suspicious/noControlCharactersInRegex: the ASCII range is the point
const ASCII_ONLY = /^[\x00-\x7f]*$/;

// One item column of a leaf shape: a variable-width column whose content decides a leaf's size — a
// dictionary column (text / bytea / json; arrW 0) or a packed-array column (arrW its element width).
type ItemCol = { col: number; arrW: number };

// One base-plus-offsets column: its ordinal and slot width.
type ForCol = { col: number; w: number };

// A row's value in an item column, as the leaf's sizing sees it (leaf-structural.md §7): a NULL, an
// inline-plain value with its content (key: a string that is equal exactly when the content bytes are;
// len: the content's byte length; body: a packed-array column's array body), or any other stored form.
type LeafItem = { kind: 0 | 1 | 2; key: string; len: number; body: Uint8Array | null };
const ITEM_NULL = 0;
const ITEM_SHARED = 1;
const ITEM_OWN = 2;

// The value span of one base-plus-offsets column over a set of rows.
// Values of a column of width 4 or less are held as numbers (nlo / nhi), wider ones as bigints (lo /
// hi): a 64-bit span does not fit a number, and bigint arithmetic is too slow for the narrow columns.
// pf is a base-plus-offsets column's kind 6 size facts (leaf_pfor.ts), null for a packed-array
// column's element span.
export type ForRange = {
  lo: bigint;
  hi: bigint;
  nlo: number;
  nhi: number;
  any: boolean;
  pf: PforAcc | null;
};

function newForRange(): ForRange {
  return { lo: 0n, hi: 0n, nlo: 0, nhi: 0, any: false, pf: null };
}

// newForColRange is an empty range of a base-plus-offsets column of width w, with its kind 6 facts.
// deep keeps more of them at each end (PforAcc), for a column measured again because a removal used
// up its extremes.
export function newForColRange(w: number, deep = false): ForRange {
  return { lo: 0n, hi: 0n, nlo: 0, nhi: 0, any: false, pf: new PforAcc(w > 4, deep) };
}

// cloneForRange copies a range and its kind 6 facts.
function cloneForRange(r: ForRange): ForRange {
  return { ...r, pf: r.pf === null ? null : r.pf.clone() };
}

// One item column's accumulated facts: a dictionary's entry count and repeated bytes, or a packed
// array's value counts and element span.
type ItemAcc = {
  // seen counts the rows holding each shared payload.
  seen: Map<string, number> | null;
  d: number;
  dup: number;
  nulls: number;
  // addOnly says no value is ever removed. More than 256 entries then rule the dictionary out for
  // good (dictSaving), so the rest are not counted.
  addOnly: boolean;
  // distinct says every shared payload counted occurs once and seen is not kept (a leaf measured by
  // scanFacts). Removing a value then needs no lookup; a shared value cannot be added (the writer
  // drops the facts first).
  distinct: boolean;
  empties: number;
  arrays: number;
  elems: number;
  r: ForRange;
  bad: boolean;
};

// LeafFacts is the content-dependent size facts of a set of leaf rows (the Go core's leafSizes): each
// base-plus-offsets column's value span and each item column's dictionary or array facts. A dirty
// leaf keeps them: addRow and removeRow keep them equal to a fresh measurement of the leaf's rows.
// forCnt is each base-plus-offsets column's present values. forStale marks a column whose range lost
// a value at one of its ends: fors then only contains the true range, until refresh rescans the
// column. stale says any column may be.
//
// A lazy leaf's facts (measureLazy) may hold frozen columns: forFrozen[j] / itemFrozen[j] says the
// column's saving is the one its page shows (forSave[j] / itemSave[j]) and its other facts are unset.
// frozen counts them; the flag arrays are null when none ever was. redoFor / redoItem are the columns
// replaceCols leaves for remeasure.
// distinct says some column's dictionary is kept as distinct (ItemAcc.distinct): the facts are
// dropped before a row is added.
// group, when set, says no dictionary payload repeats among the rows of the leaves that share it:
// the halves of one split, or a merge of those. Rows only leave such a leaf (facts with a distinct
// dictionary are dropped before one is added), so the claim holds while the facts do.
type LeafFacts = {
  fors: ForRange[];
  forCnt: number[];
  forStale: boolean[];
  stale: boolean;
  items: ItemAcc[];
  forFrozen: boolean[] | null;
  forSave: number[];
  itemFrozen: boolean[] | null;
  itemSave: number[];
  frozen: number;
  redoFor: number[];
  redoItem: number[];
  distinct: boolean;
  group: object | null;
};

// LeafScan is one pass over a leaf's rows (TableLeafSizer.scan; the Go core's allRowItems and
// scanDicts): every row's items, and for each dictionary column whether each shared value is the
// first, and the last, of its payload in the leaf (first[j] / last[j], one byte per row; null for a
// packed-array column). dups[j] says some payload of column j repeats.
//
// A scan of rows known to repeat no payload (scanDistinct) has no flags: first[j] and last[j] are
// null for every column. Its items are null when the tree has no packed-array column: a dictionary
// value is then NULL or its own entry, which the row's value says.
//
// It also holds the running facts of one half of a candidate split (scanReset / scanAdd /
// scanSaving): each base-plus-offsets column's span, each dictionary's entry count and repeated bytes
// (runD / runDup; runNull says a NULL is counted), and each packed-array column's facts.
type LeafScan = {
  items: LeafItem[][] | null;
  first: (Uint8Array | null)[];
  last: (Uint8Array | null)[];
  dups: boolean[];
  anyDups: boolean;
  runFors: ForRange[];
  runD: number[];
  runDup: number[];
  runNull: boolean[];
  runArr: ItemAcc[];
};

function newItemAcc(addOnly: boolean): ItemAcc {
  return {
    seen: null,
    d: 0,
    dup: 0,
    nulls: 0,
    addOnly,
    distinct: false,
    empties: 0,
    arrays: 0,
    elems: 0,
    r: newForRange(),
    bad: false,
  };
}

function newLeafItem(): LeafItem {
  return { kind: ITEM_NULL, key: "", len: 0, body: null };
}

// sameItem reports whether two items of one column are the same for the size facts.
function sameItem(a: LeafItem, b: LeafItem): boolean {
  if (a.kind !== b.kind || a.key !== b.key || a.len !== b.len) return false;
  const x = a.body;
  const y = b.body;
  if (x === null || y === null) return x === y;
  if (x.length !== y.length) return false;
  for (let i = 0; i < x.length; i++) if (x[i] !== y[i]) return false;
  return true;
}

// spanItem classifies a stored span buf[start, end) of an item column (arrW its packed-array element
// width, 0 for a text / bytea / json column) as classify does the value it decodes to: empty is
// NULL, the inline-plain form is shared with its content, any other form is its own.
function spanItem(it: LeafItem, arrW: number, buf: Uint8Array, start: number, end: number): void {
  it.key = "";
  it.len = 0;
  it.body = null;
  if (end <= start) {
    it.kind = ITEM_NULL;
    return;
  }
  if (buf[start] !== (arrW !== 0 ? 0x00 : TAG_INLINE_BARE)) {
    it.kind = ITEM_OWN;
    return;
  }
  it.kind = ITEM_SHARED;
  const content = buf.subarray(start + 1, end);
  if (arrW !== 0) {
    it.body = content;
  } else {
    it.key = binaryString(content);
    it.len = content.length;
  }
}

export function forRangeAdd(r: ForRange, v: bigint): void {
  if (r.pf !== null) r.pf.add(v);
  if (!r.any) {
    r.lo = v;
    r.hi = v;
    r.any = true;
    return;
  }
  if (v < r.lo) r.lo = v;
  else if (v > r.hi) r.hi = v;
}

// ForPage gathers a wider-than-4-byte base-plus-offsets column's slots read from a page, each as a
// (high, low 32 bits) number pair, so a row builds no bigint. A slot is the value plus the sign-bit
// flip. The kind 6 facts (PforAcc) of fresh measurement keep the depth smallest and depth largest
// values whatever order they arrive in, so the page's rows need only their own depth smallest and
// largest, kept here as pairs; flush adds those to the facts as bigints (all of the rows when
// there are at most twice the depth), counts the rest, and folds the least and greatest into the
// range. The range and the facts come out exactly as adding every row's value would leave them.
export class ForPage {
  private readonly d: number;
  private readonly bias: bigint;
  // n is the rows added; the first 2·d are kept in raw order.
  private n: number;
  private readonly rawH: Uint32Array;
  private readonly rawL: Uint32Array;
  // lo is the loN smallest slots, at [ls, ls + loN) of its buffers, and hi the hiN largest, at
  // [hs, hs + hiN), each ascending. Each buffer holds 4·d, so the window slides instead of shifting
  // when a new least (lo) or greatest (hi) slot arrives, as every row of a column that falls or
  // rises with the key does; it moves back to its buffer's far end only when it reaches this end.
  private loN: number;
  private ls: number;
  private readonly loH: Uint32Array;
  private readonly loL: Uint32Array;
  private hiN: number;
  private hs: number;
  private readonly hiH: Uint32Array;
  private readonly hiL: Uint32Array;

  constructor(w: number, depth: number) {
    this.d = depth;
    this.bias = 1n << BigInt(8 * w - 1);
    this.n = 0;
    this.rawH = new Uint32Array(2 * depth);
    this.rawL = new Uint32Array(2 * depth);
    this.loN = 0;
    this.ls = 3 * depth;
    this.loH = new Uint32Array(4 * depth);
    this.loL = new Uint32Array(4 * depth);
    this.hiN = 0;
    this.hs = 0;
    this.hiH = new Uint32Array(4 * depth);
    this.hiL = new Uint32Array(4 * depth);
  }

  // add adds the slot (h << 32) | l (h below 2^32).
  add(h: number, l: number): void {
    const d = this.d;
    if (this.n < 2 * d) {
      this.rawH[this.n] = h;
      this.rawL[this.n] = l;
    }
    this.n++;
    this.addLo(h, l);
    this.addHi(h, l);
  }

  private addLo(h: number, l: number): void {
    const d = this.d;
    const loH = this.loH;
    const loL = this.loL;
    let i: number;
    if (this.loN < d) {
      i = this.ls + this.loN++;
    } else {
      const last = this.ls + d - 1;
      if (!(h < loH[last]! || (h === loH[last]! && l < loL[last]!))) return;
      const first = this.ls;
      if (h < loH[first]! || (h === loH[first]! && l <= loL[first]!)) {
        // A new least: the window slides down, dropping its largest.
        if (first === 0) {
          loH.copyWithin(3 * d, 0, d);
          loL.copyWithin(3 * d, 0, d);
          this.ls = 3 * d;
        }
        this.ls--;
        loH[this.ls] = h;
        loL[this.ls] = l;
        return;
      }
      i = last; // the largest kept slot drops out
    }
    const ls = this.ls;
    while (i > ls && (loH[i - 1]! > h || (loH[i - 1]! === h && loL[i - 1]! > l))) {
      loH[i] = loH[i - 1]!;
      loL[i] = loL[i - 1]!;
      i--;
    }
    loH[i] = h;
    loL[i] = l;
  }

  private addHi(h: number, l: number): void {
    const d = this.d;
    const hiH = this.hiH;
    const hiL = this.hiL;
    if (this.hiN < d) {
      const hs = this.hs;
      let j = hs + this.hiN++;
      while (j > hs && (hiH[j - 1]! > h || (hiH[j - 1]! === h && hiL[j - 1]! > l))) {
        hiH[j] = hiH[j - 1]!;
        hiL[j] = hiL[j - 1]!;
        j--;
      }
      hiH[j] = h;
      hiL[j] = l;
      return;
    }
    const first = this.hs;
    if (!(h > hiH[first]! || (h === hiH[first]! && l > hiL[first]!))) return;
    const last = first + d - 1;
    if (h > hiH[last]! || (h === hiH[last]! && l >= hiL[last]!)) {
      // A new greatest: the window slides up, dropping its smallest.
      if (last === 4 * d - 1) {
        hiH.copyWithin(0, 3 * d, 4 * d);
        hiL.copyWithin(0, 3 * d, 4 * d);
        this.hs = 0;
      }
      this.hs++;
      hiH[this.hs + d - 1] = h;
      hiL[this.hs + d - 1] = l;
      return;
    }
    let j = first; // the smallest kept slot drops out
    while (j < last && (hiH[j + 1]! < h || (hiH[j + 1]! === h && hiL[j + 1]! < l))) {
      hiH[j] = hiH[j + 1]!;
      hiL[j] = hiL[j + 1]!;
      j++;
    }
    hiH[j] = h;
    hiL[j] = l;
  }

  private value(h: number, l: number): bigint {
    return ((BigInt(h) << 32n) | BigInt(l)) - this.bias;
  }

  // flush adds the gathered rows to range r and its kind 6 facts (of depth d, measured fresh).
  flush(r: ForRange): void {
    const n = this.n;
    if (n === 0) return;
    const d = this.d;
    const ls = this.ls;
    const hs = this.hs;
    const pf = r.pf;
    if (pf !== null) {
      if (n <= 2 * d) {
        for (let i = 0; i < n; i++) pf.add(this.value(this.rawH[i]!, this.rawL[i]!));
      } else {
        for (let i = ls; i < ls + d; i++) pf.add(this.value(this.loH[i]!, this.loL[i]!));
        for (let i = hs; i < hs + d; i++) pf.add(this.value(this.hiH[i]!, this.hiL[i]!));
        pf.countInside(n - 2 * d);
      }
    }
    const lo = this.value(this.loH[ls]!, this.loL[ls]!);
    const top = hs + this.hiN - 1;
    const hi = this.value(this.hiH[top]!, this.hiL[top]!);
    if (!r.any) {
      r.lo = lo;
      r.hi = hi;
      r.any = true;
      return;
    }
    if (lo < r.lo) r.lo = lo;
    if (hi > r.hi) r.hi = hi;
  }
}

function forRangeAddN(r: ForRange, v: number): void {
  if (r.pf !== null) r.pf.add(v);
  if (!r.any) {
    r.nlo = v;
    r.nhi = v;
    r.any = true;
    return;
  }
  if (v < r.nlo) r.nlo = v;
  else if (v > r.nhi) r.nhi = v;
}

// forRangeSaving is the bytes a base-plus-offsets column of width w over this range saves in a leaf of
// n records: kind 1's saving, or the region with exceptions' (kind 6) when that is larger.
function forRangeSaving(r: ForRange, w: number, n: number): number {
  const k1 = forSaving(n, w, forRangeBw(r, w));
  const x = r.pf === null ? 0 : r.pf.saving(n, w);
  return x > k1 ? x : k1;
}

// forRangeAddValue adds a present value of a base-plus-offsets column of width w.
function forRangeAddValue(r: ForRange, ty: ColType, w: number, v: Value): void {
  if (w <= 4) forRangeAddN(r, forSlotNum(ty, v));
  else forRangeAdd(r, forSlotValue(ty, v));
}

// forRangeAddElems adds the elements (unsigned big-endian bodies of width w) in body[at, end).
function forRangeAddElems(r: ForRange, body: Uint8Array, at: number, end: number, w: number): void {
  if (w <= 4) {
    for (let p = at; p < end; p += w) forRangeAddN(r, beUintN(body, p, w));
    return;
  }
  if (at >= end) return;
  // The least and greatest elements are found as (high, low 32 bits) number pairs.
  const hw = w - 4;
  let loH = beUintN(body, at, hw);
  let loL = beUintN(body, at + hw, 4);
  let hiH = loH;
  let hiL = loL;
  for (let p = at + w; p < end; p += w) {
    const h = beUintN(body, p, hw);
    const l = beUintN(body, p + hw, 4);
    if (h < loH || (h === loH && l < loL)) {
      loH = h;
      loL = l;
    } else if (h > hiH || (h === hiH && l > hiL)) {
      hiH = h;
      hiL = l;
    }
  }
  forRangeAdd(r, (BigInt(loH) << 32n) | BigInt(loL));
  if (hiH !== loH || hiL !== loL) forRangeAdd(r, (BigInt(hiH) << 32n) | BigInt(hiL));
}

// A contiguous run of original rows ends at logical slot end (exclusive).
type ArrayRun = { end: number; bit: number; elems: number };

// Sizing needs both exact extremes. During encoding the private range is
// already in a, so we can stop reading offsets once we know the base and
// width. Save run boundaries to copy counts and offsets without rescanning.
function arrAccPacked(
  a: ItemAcc,
  payload: Uint8Array,
  r: ArrRegion,
  n: number,
  lazy: number[],
  runs?: ArrayRun[],
): boolean {
  const bits = r.bits;
  const mask = (1n << BigInt(bits)) - 1n;
  const w = r.w;
  const base = beUint(payload, r.counts + n, w);
  const limit = 1n << BigInt(w * 8);
  // With a lower private minimum even an offset below the old maximum
  // can change the new width. In that case scan the entire original range.
  const canStop =
    runs !== undefined &&
    base + mask < limit &&
    (!a.r.any || (w <= 4 ? BigInt(a.r.nlo) : a.r.lo) >= base);
  const top = 2 ** (bits - 1);
  let proven = bits === 0;
  let empties = 0;
  let arrays = 0;
  let elems = 0;
  let lo = bits === 0 ? 0 : 0xffff_ffff;
  let hi = 0;
  let wideLo = mask;
  let wideHi = 0n;
  let next = 0; // the page row the cursor is at
  let bit = r.data * 8; // and where its elements start
  for (let i = 0; i < lazy.length; ) {
    const at = lazy[i]!;
    if (at < 0) {
      i++;
      continue;
    }
    if (at < next || at >= n) return false;
    for (; next < at; next++) {
      const skip = payload[r.counts + next]!;
      if (skip !== 255) bit += skip * bits;
    }
    const first = elems;
    do {
      const count = payload[r.counts + next++]!;
      if (count === 0) empties++;
      else if (count !== 255) {
        arrays++;
        elems += count;
      }
      i++;
    } while (i < lazy.length && lazy[i] === next && next < n);
    runs?.push({ end: i, bit, elems: elems - first });
    const end = bit + (elems - first) * bits;
    if (bits <= 32) {
      for (; !proven && bit < end; bit += bits) {
        const v = getBitsN(payload, bit, bits);
        if (v < lo) lo = v;
        if (v > hi) hi = v;
        proven = canStop && lo === 0 && hi >= top;
      }
    } else {
      for (; !proven && bit < end; bit += bits) {
        const v = getBits(payload, bit, bits);
        if (v < wideLo) wideLo = v;
        if (v > wideHi) wideHi = v;
        proven = canStop && wideLo === 0n && wideHi > mask >> 1n;
      }
    }
    bit = end;
  }
  const min = base + (bits <= 32 ? BigInt(lo) : wideLo);
  const max = base + (bits <= 32 ? BigInt(hi) : wideHi);
  if (max >= limit) return false;
  a.empties += empties;
  a.arrays += arrays;
  a.elems += elems;
  if (arrays === 0) return true;
  if (w <= 4) {
    forRangeAddN(a.r, Number(min));
    forRangeAddN(a.r, Number(max));
  } else {
    forRangeAdd(a.r, min);
    forRangeAdd(a.r, max);
  }
  return true;
}

// The range witnessed by up to eight surviving original arrays bounds
// the new offset width from below (leaf-write-cost.md §10). If the
// plain span bytes are known, inspect only the first 16 slots. Otherwise
// count every survivor and require every slot to be original.
function packedArraySavingBound(
  payload: Uint8Array,
  r: ArrRegion,
  lazy: number[],
  spanBytes?: number,
): number | undefined {
  if (r.bits > 24) return undefined;
  let empties = 0;
  let arrays = 0;
  let elems = 0;
  let lo = Infinity;
  let hi = 0;
  const n = lazy.length;
  const slots = spanBytes === undefined ? n : Math.min(16, n);
  for (let i = 0; i < slots; i++) {
    const at = lazy[i]!;
    if (at < 0) {
      if (spanBytes === undefined) return undefined;
      continue;
    }
    const count = payload[r.counts + at]!;
    if (count === 255) continue;
    if (!count) {
      empties++;
      continue;
    }
    arrays++;
    elems += count;
    if (arrays <= 8 && r.bits > 0) {
      let bit = paxArrBit(payload, r, at);
      for (let j = 0; j < count; j++, bit += r.bits) {
        const offset = getBitsN(payload, bit, r.bits);
        lo = Math.min(lo, offset);
        hi = Math.max(hi, offset);
      }
    }
    if (spanBytes !== undefined && arrays === 8) break;
  }
  const bits = hi > lo ? bitLenN(hi - lo) : 0;
  if (spanBytes === undefined) return arrSaving(n, r.w, empties, arrays, elems, bits);
  // In an encodable region each span has at most 11 non-element
  // bytes. If the region is ineligible the plain layout saves nothing.
  const minElems = Math.max(0, Math.ceil((spanBytes - 11 * n) / r.w));
  const packed = n + r.w + 1 + Math.ceil((minElems * bits) / 8);
  return Math.max(0, 2 * n + spanBytes - packed);
}

// forRangeBw is the offset width of a base-plus-offsets column of width w over this range.
function forRangeBw(r: ForRange, w: number): number {
  if (!r.any) return forWidthN(w, 0);
  return w <= 4 ? forWidthN(w, r.nhi - r.nlo) : forWidth(w, r.hi - r.lo);
}

// forRangeBits is the bit width of a packed-array region of element width w over this range.
function forRangeBits(r: ForRange, w: number): number {
  if (!r.any) return 0;
  return w <= 4 ? bitLenN(r.nhi - r.nlo) : bitLen(r.hi - r.lo);
}

// TableLeafSizer measures the content-dependent savings of a table's leaves from decoded rows
// (format.md "Fan-out", saving(leaf) less the key prefix, which pmap measures from the keys). The
// measure must equal what encodeLeafPax writes: a value's contribution depends only on its stored
// form and content.
class TableLeafSizer implements LeafSizer {
  private readonly colTypes: ColType[];
  private readonly forCols: ForCol[];
  private readonly itemCols: ItemCol[];
  private readonly arrayFixedBytes: number;
  private readonly scratch: LeafItem[];
  private readonly scratch2: LeafItem[];

  constructor(
    colTypes: ColType[],
    forCols: ForCol[],
    itemCols: ItemCol[],
    arrayFixedBytes: number,
  ) {
    this.colTypes = colTypes;
    this.forCols = forCols;
    this.itemCols = itemCols;
    this.arrayFixedBytes = arrayFixedBytes;
    this.scratch = itemCols.map(newLeafItem);
    this.scratch2 = itemCols.map(newLeafItem);
  }

  newFacts(addOnly = false): LeafFacts {
    return {
      fors: this.forCols.map((fc) => newForColRange(fc.w)),
      forCnt: this.forCols.map(() => 0),
      forStale: this.forCols.map(() => false),
      stale: false,
      items: this.itemCols.map(() => newItemAcc(addOnly)),
      forFrozen: null,
      forSave: [],
      itemFrozen: null,
      itemSave: [],
      frozen: 0,
      redoFor: [],
      redoItem: [],
      distinct: false,
      group: null,
    };
  }

  // neverInline reports whether the disposition plan is certain to move column c's value v out of
  // its inline-plain form, decided without running the plan: a spillable value whose inline-plain
  // size alone exceeds floor, the larger of RECORD_MAX and the external pointer. While such a value
  // stays inline-plain the record exceeds RECORD_MAX, so neither pass stops early: pass 1 adopts its
  // compressed form, or pass 2, where it is a candidate, reaches and externalizes it.
  private neverInline(c: number, v: Value, floor: number): boolean {
    const ty = this.colTypes[c]!;
    if (!isSpillable(ty)) return false;
    // The common small value is ruled out from an upper bound of its size, without measuring it.
    const header = inlineHeaderLen(ty);
    if (v.kind === "text" || v.kind === "bpchar" || v.kind === "json" || v.kind === "jsonpath") {
      if (header + 3 * v.text.length <= floor) return false;
    } else if (v.kind === "host" && v.body !== undefined) {
      // A spillable host column is a varbytes one (bytea's among them, host-types.md §8).
      return header + v.body.length > floor;
    } else if (v.kind === "array" && ty.kind === "array") {
      const w = fixedValueWidth(ty.elem);
      const count = v.elements.length;
      if (
        w !== null &&
        header + 2 + 8 * v.dims.length + Math.ceil(count / 8) + count * w <= floor
      ) {
        return false;
      }
    }
    return valueFacts(ty, v)[0] > floor;
  }

  // itemsNeverInline reports whether every item column of row is NULL or neverInline. The record of
  // such a row with a non-NULL item value does not fit all-inline, and one whose item values are all
  // NULL classifies the same under any plan.
  private itemsNeverInline(row: Row, cap: Cap): boolean {
    const max = recordMaxFor(cap.c, this.colTypes.length);
    const ptr = EXTERNAL_PTR_LEN + cap.tag;
    const floor = max > ptr ? max : ptr;
    for (const ic of this.itemCols) {
      const v = row[ic.col]!;
      if (v.kind !== "null" && !this.neverInline(ic.col, v, floor)) return false;
    }
    return true;
  }

  // classify fills out (one item per item column) for a decoded row. A value is inline-plain when the
  // record's disposition plan leaves it so.
  private classify(
    key: Uint8Array,
    row: Row,
    cap: Cap,
    out: LeafItem[],
    memo: CompressMemo | null,
  ): void {
    if (this.itemsNeverInline(row, cap)) {
      // Every item value is NULL or too large to stay inline-plain under any plan: the
      // classification is known without planning.
      if (leafSizesCheckOn()) {
        const plan = planDispositions(this.colTypes, key, row, cap, memo);
        for (const ic of this.itemCols) {
          if (row[ic.col]!.kind !== "null" && plan.disp[ic.col] === "inline") {
            throw new Error("BUG: a never-inline value the plan leaves inline");
          }
        }
      }
      for (let j = 0; j < this.itemCols.length; j++) {
        const it = out[j]!;
        it.key = "";
        it.len = 0;
        it.body = null;
        it.kind = row[this.itemCols[j]!.col]!.kind === "null" ? ITEM_NULL : ITEM_OWN;
      }
      return;
    }
    const plan = planDispositions(this.colTypes, key, row, cap, memo);
    for (let j = 0; j < this.itemCols.length; j++) {
      const ic = this.itemCols[j]!;
      const c = ic.col;
      const v = row[c]!;
      const it = out[j]!;
      it.key = "";
      it.len = 0;
      it.body = null;
      if (v.kind === "null") {
        it.kind = ITEM_NULL;
        continue;
      }
      if (plan.disp[c] !== "inline") {
        it.kind = ITEM_OWN;
        continue;
      }
      // A stored row's deferred values equal its own plan's output (large-values.md §15.2), so a
      // value planned inline holds no large form.
      if (v.kind === "unfetched" && v.ref.form !== 0x00) {
        throw new Error("BUG: a stored large form in a value whose plan is inline");
      }
      it.kind = ITEM_SHARED;
      if (ic.arrW !== 0) {
        it.body = planningPayload(this.colTypes[c]!, v);
        continue;
      }
      // The key is the binary string of the content bytes, whichever form holds them.
      if (v.kind === "text" || v.kind === "bpchar" || v.kind === "json" || v.kind === "jsonpath") {
        if (ASCII_ONLY.test(v.text)) {
          it.key = v.text;
          it.len = v.text.length;
        } else {
          const bytes = UTF8.encode(v.text);
          it.key = binaryString(bytes);
          it.len = bytes.length;
        }
      } else if (v.kind === "host" && v.body !== undefined) {
        it.key = binaryString(v.body);
        it.len = v.body.length;
      } else if (v.kind === "unfetched") {
        const body = v.ref.comp!;
        it.len = body.length;
        it.key = binaryString(body);
      } else {
        throw new Error(`BUG: a ${v.kind} value in a text / bytea / json leaf column`);
      }
    }
  }

  private addItems(f: LeafFacts, items: LeafItem[]): void {
    for (let j = 0; j < this.itemCols.length; j++) {
      this.addItem(f.items[j]!, this.itemCols[j]!.arrW, items[j]!);
    }
  }

  // addItem adds one value of an item column (w its packed-array element width, or 0).
  private addItem(a: ItemAcc, w: number, it: LeafItem): void {
    if (w !== 0) {
      if (it.kind === ITEM_NULL) return;
      if (it.kind === ITEM_OWN) {
        a.bad = true;
        return;
      }
      const body = it.body!;
      const at = arrElems(body, 0, body.length, w);
      if (at < 0) a.bad = true;
      else if (at === 0) a.empties++;
      else {
        a.arrays++;
        a.elems += (body.length - at) / w;
        forRangeAddElems(a.r, body, at, body.length, w);
      }
      return;
    }
    if (a.addOnly && a.d > 256) return;
    if (it.kind === ITEM_NULL) {
      if (a.nulls === 0) a.d++;
      a.nulls++;
    } else if (it.kind === ITEM_OWN) {
      a.d++;
    } else {
      if (a.distinct) throw new Error("BUG: a value added to a dictionary kept as distinct");
      if (a.seen === null) a.seen = new Map();
      const k = a.seen.get(it.key);
      if (k !== undefined) {
        a.seen.set(it.key, k + 1);
        a.dup += 1 + it.len;
      } else {
        a.seen.set(it.key, 1);
        a.d++;
      }
    }
  }

  // addDictItems is addItem for k values of a dictionary column with the same item.
  private addDictItems(a: ItemAcc, it: LeafItem, k: number): void {
    if (it.kind === ITEM_NULL) {
      if (a.nulls === 0) a.d++;
      a.nulls += k;
    } else if (it.kind === ITEM_OWN) {
      a.d += k;
    } else {
      if (a.seen === null) a.seen = new Map();
      const have = a.seen.get(it.key);
      if (have !== undefined) {
        a.seen.set(it.key, have + k);
        a.dup += k * (1 + it.len);
      } else {
        a.seen.set(it.key, k);
        a.d++;
        a.dup += (k - 1) * (1 + it.len);
      }
    }
  }

  // removeItems takes out one row's values addItems was given. The facts are those of the remaining
  // values in any order: a dictionary entry is counted once however many rows share it. False when
  // they cannot be kept exact: a packed-array value that made the region untypable, or one holding an
  // end of the element range.
  private removeItems(f: LeafFacts, items: LeafItem[]): boolean {
    for (let j = 0; j < this.itemCols.length; j++) {
      if (!this.removeItem(f.items[j]!, this.itemCols[j]!.arrW, items[j]!)) return false;
    }
    return true;
  }

  // removeItem takes out one value of an item column; on false the column's facts are untouched.
  private removeItem(a: ItemAcc, w: number, it: LeafItem): boolean {
    if (w !== 0) {
      if (it.kind === ITEM_NULL) return true;
      if (it.kind === ITEM_OWN) return false;
      const body = it.body!;
      const at = arrElems(body, 0, body.length, w);
      if (at < 0) return false;
      if (at === 0) {
        a.empties--;
        return true;
      }
      if (w <= 4) {
        for (let p = at; p < body.length; p += w) {
          const v = beUintN(body, p, w);
          if (v === a.r.nlo || v === a.r.nhi) return false;
        }
      } else {
        for (let p = at; p < body.length; p += w) {
          const v = beUint(body, p, w);
          if (v === a.r.lo || v === a.r.hi) return false;
        }
      }
      a.arrays--;
      a.elems -= (body.length - at) / w;
      return true;
    }
    if (it.kind === ITEM_NULL) {
      a.nulls--;
      if (a.nulls === 0) a.d--;
    } else if (it.kind === ITEM_OWN) {
      a.d--;
    } else if (a.distinct) {
      a.d--;
    } else {
      const k = a.seen?.get(it.key);
      if (k === undefined) throw new Error("BUG: a leaf's size facts lack a removed value");
      if (k > 1) {
        a.seen!.set(it.key, k - 1);
        a.dup -= 1 + it.len;
      } else {
        a.seen!.delete(it.key);
        a.d--;
      }
    }
    return true;
  }

  private addFors(f: LeafFacts, row: Row): void {
    for (let j = 0; j < this.forCols.length; j++) {
      const fc = this.forCols[j]!;
      const v = row[fc.col]!;
      if (v.kind !== "null") {
        forRangeAddValue(f.fors[j]!, this.colTypes[fc.col]!, fc.w, v);
        f.forCnt[j]!++;
      }
    }
  }

  addRow(
    facts: unknown,
    key: Uint8Array,
    row: Row,
    cap: Cap,
    memo: CompressMemo | null = null,
  ): void {
    const f = facts as LeafFacts;
    this.addFors(f, row);
    if (this.itemCols.length === 0) return;
    this.classify(key, row, cap, this.scratch, memo);
    this.addItems(f, this.scratch);
  }

  removeRow(
    facts: unknown,
    key: Uint8Array,
    row: Row,
    cap: Cap,
    memo: CompressMemo | null = null,
  ): boolean {
    const f = facts as LeafFacts;
    if (this.itemCols.length !== 0) {
      this.classify(key, row, cap, this.scratch, memo);
      if (!this.removeItems(f, this.scratch)) return false;
    }
    for (let j = 0; j < this.forCols.length; j++) this.removeFor(f, j, row[this.forCols[j]!.col]!);
    return true;
  }

  // removeFor takes one value out of base-plus-offsets column j. The kind 6 facts follow the removal
  // while they stay exact (PforAcc.remove), and the range's ends are theirs; otherwise the range is
  // left stale.
  private removeFor(f: LeafFacts, j: number, v: Value): void {
    if (v.kind === "null") return;
    const fc = this.forCols[j]!;
    const r = f.fors[j]!;
    if (--f.forCnt[j]! === 0) {
      f.fors[j] = newForColRange(fc.w);
      f.forStale[j] = false;
      return;
    }
    if (f.forStale[j]) return; // measured again before its facts are read
    const ty = this.colTypes[fc.col]!;
    const pf = r.pf!;
    const s = fc.w <= 4 ? forSlotNum(ty, v) : forSlotValue(ty, v);
    const end = pf.remove(s);
    if (!end && pf.np > 0) {
      if (fc.w <= 4) {
        r.nlo = pf.min() as number;
        r.nhi = pf.max() as number;
      } else {
        r.lo = pf.min() as bigint;
        r.hi = pf.max() as bigint;
      }
    }
    if (end) {
      f.forStale[j] = true;
      f.stale = true;
    }
  }

  stale(facts: unknown): boolean {
    return (facts as LeafFacts).stale;
  }

  refresh(facts: unknown, rows: Row[]): void {
    const f = facts as LeafFacts;
    if (!f.stale) return;
    for (let j = 0; j < this.forCols.length; j++) {
      if (!f.forStale[j]) continue;
      const fc = this.forCols[j]!;
      const ty = this.colTypes[fc.col]!;
      const r = newForColRange(fc.w, true); // a removal used up the column's extremes
      for (const row of rows) {
        const v = row[fc.col]!;
        if (v.kind !== "null") forRangeAddValue(r, ty, fc.w, v);
      }
      f.fors[j] = r;
      f.forStale[j] = false;
    }
    f.stale = false;
  }

  saving(facts: unknown, n: number): number {
    const f = facts as LeafFacts;
    let total = 0;
    for (let j = 0; j < this.forCols.length; j++) {
      if (f.forFrozen?.[j]) {
        total += f.forSave[j]!;
        continue;
      }
      const w = this.forCols[j]!.w;
      // A stale range is taken at its narrowest offsets: an upper bound.
      total += f.forStale[j] ? forSaving(n, w, forWidthN(w, 0)) : forRangeSaving(f.fors[j]!, w, n);
    }
    for (let j = 0; j < this.itemCols.length; j++) {
      if (f.itemFrozen?.[j]) {
        total += f.itemSave[j]!;
        continue;
      }
      const a = f.items[j]!;
      const w = this.itemCols[j]!.arrW;
      if (w !== 0) {
        if (!a.bad) {
          total += arrSaving(n, w, a.empties, a.arrays, a.elems, forRangeBits(a.r, w));
        }
      } else {
        total += dictSaving(n, a.d, a.dup);
      }
    }
    return total;
  }

  // --- a lazy leaf's size facts, from its page ---
  //
  // While a lazy leaf's rows are its page's (sameRows), a column no replacement changed is frozen: its
  // saving is taken to be what the page shows (regionSaving). That rests on one assumption: a jed
  // writer stores a region in a compact form exactly when the size rule says that form is smaller,
  // and the form's stored size is the plain size less the rule's saving (fixedRegion and varRegion
  // choose and size their forms that way). A page that breaks it — only a hand-corrupted, re-sealed
  // page — would be measured differently here than from its decoded rows, and may be copied as it is.

  // forRangeOf measures base-plus-offsets column j over a lazy leaf's rows: dense slots for the rows
  // still on the page, values for the others. deep keeps more kind 6 facts at each end, for a column
  // measured again because a removal used up its extremes.
  private forRangeOf(f: LeafFacts, j: number, n: PNode, deep = false): void {
    const fc = this.forCols[j]!;
    const ty = this.colTypes[fc.col]!;
    const w = fc.w;
    const base = n.lazyBase!;
    const payload = base.payload;
    const d = base.dirs as PaxDirs;
    const reg = d.regions[fc.col] as FixedRegion;
    const lazy = n.lazy!;
    const r = newForColRange(w, deep);
    let count = 0;
    // A slot is the value plus the sign-bit flip.
    const nbias = w <= 4 ? 2 ** (8 * w - 1) : 0;
    // An 8-byte slot is read as a (high, low 32 bits) number pair (ForPage), so a row builds no bigint.
    const hw = w > 4 ? w - 4 : 0;
    const hmod = 2 ** (8 * hw);
    const pg = new ForPage(w, r.pf!.depth);
    const sp: Span = { buf: payload, start: 0, end: 0 };
    for (let i = 0; i < lazy.length; i++) {
      const at = lazy[i]!;
      if (at < 0) {
        const v = n.vals[i]![fc.col]!;
        if (v.kind !== "null") {
          forRangeAddValue(r, ty, w, v);
          count++;
        }
        continue;
      }
      if ((payload[reg.bitmap + (at >> 3)]! & (0x80 >> (at % 8))) !== 0) continue;
      count++;
      if (hw !== 0 && reg.lazy === 2 && (reg.pf === null || pfBody(payload, w, reg.pf, at) < 0)) {
        // The base plus the offset, carried into the high half as paxFixedSpan does.
        const off = reg.bw === 0 ? 0 : beUintN(payload, reg.offs + at * reg.bw, reg.bw);
        const l = reg.baseLo + off;
        if (l < 0x1_0000_0000) pg.add(reg.baseHi, l);
        else pg.add((reg.baseHi + 1) % hmod, l - 0x1_0000_0000);
        continue;
      }
      paxFixedSpan(payload, d, reg, at, sp, FIXED_SPAN_SCRATCH);
      if (hw === 0) {
        forRangeAddN(r, beUintN(sp.buf, sp.start, w) - nbias);
      } else {
        pg.add(beUintN(sp.buf, sp.start, hw), beUintN(sp.buf, sp.start + hw, 4));
      }
    }
    pg.flush(r);
    f.fors[j] = r;
    f.forCnt[j] = count;
    f.forStale[j] = false;
  }

  // itemAccOf measures item column j over a lazy leaf's rows. A row still on the page is classified
  // from its stored span, with no value decoded; where the page stores the column as a dictionary,
  // the rows are counted by code and each entry is added once.
  private itemAccOf(n: PNode, j: number, cap: Cap, memo: CompressMemo | null): ItemAcc {
    const ic = this.itemCols[j]!;
    const c = ic.col;
    const base = n.lazyBase!;
    const payload = base.payload;
    const d = base.dirs as PaxDirs;
    const reg = d.regions[c]!;
    const lazy = n.lazy!;
    const acc = newItemAcc(false);
    const it = this.scratch2[j]!;
    const byCode = reg.kind === "var" && reg.codes >= 0 && ic.arrW === 0;
    const counts = byCode ? new Array<number>(256).fill(0) : null;
    const sp: Span = { buf: payload, start: 0, end: 0 };
    const packed =
      reg.kind === "arr" && reg.w === ic.arrW && arrAccPacked(acc, payload, reg, d.n, lazy);
    for (let i = 0; i < lazy.length; i++) {
      const at = lazy[i]!;
      if (at < 0) {
        this.classify(n.keys[i]!, n.vals[i]!, cap, this.scratch, memo);
        this.addItem(acc, ic.arrW, this.scratch[j]!);
      } else if (packed) {
        // arrAccPacked added the row.
      } else if (counts !== null) {
        counts[payload[(reg as VarRegion).codes + at]!]!++;
      } else {
        paxSpan(payload, d, c, at, sp);
        // A span the directories place outside its buffer is no inline value.
        if (sp.end > sp.buf.length) {
          it.kind = ITEM_OWN;
          it.key = "";
          it.len = 0;
          it.body = null;
        } else {
          spanItem(it, ic.arrW, sp.buf, sp.start, sp.end);
        }
        this.addItem(acc, ic.arrW, it);
      }
    }
    if (counts !== null) {
      const vr = reg as VarRegion;
      const entries = (vr.body - vr.ends) / 2;
      let lo = 0;
      for (let e = 0; e < entries; e++) {
        const hi = paxDirEnd(payload, vr.ends, e);
        const k = counts[e]!;
        if (k > 0) {
          spanItem(it, 0, payload, vr.body + lo, vr.body + hi);
          this.addDictItems(acc, it, k);
        }
        lo = hi;
      }
    }
    return acc;
  }

  // Keep an exact element count while each replacement would still fit
  // the page's original offset width (leaf-write-cost.md §10). The old
  // interval may contain values no longer present, so it only proves fit.
  arrayCountAfter(n: PNode, i: number, row: Row, changed: boolean[]): number | null {
    if (!this.arrayFixedBytes) return null;
    const c = this.itemCols[0]!.col;
    const base = n.lazyBase!;
    const r = (base.dirs as PaxDirs).regions[c]!;
    if (r.kind !== "arr") return null;
    // changed[] compares with the original page. On a private slot,
    // restoring the original value can still change the element count.
    if (!changed[c] && n.lazy![i]! >= 0) return n.arrayElements ?? r.total;
    const lo = beUint(base.payload, r.counts + base.n, r.w);
    const end = lo + (1n << BigInt(r.bits));
    if (end > 1n << BigInt(8 * r.w)) return null;
    const v = row[c]!;
    let count = 0;
    if (v.kind !== "null") {
      if (v.kind === "unfetched" && v.ref.form !== 0x00) return null;
      const body = planningPayload(this.colTypes[c]!, v);
      const at = arrElems(body, 0, body.length, r.w);
      if (at < 0) return null;
      if (at > 0) {
        for (let p = at; p < body.length; p += r.w) {
          const elem = beUint(body, p, r.w);
          if (elem < lo || elem >= end) return null;
        }
        count = (body.length - at) / r.w;
      }
    }
    // For a previously replaced slot the private record weight names
    // the current span. A nonempty eligible span has an 11-byte header.
    const span = n.weights[i]! - this.arrayFixedBytes;
    const old = span <= 3 ? 0 : (span - 11) / r.w;
    return (n.arrayElements ?? r.total) - old + count;
  }

  // Bound the saving without rebuilding the column facts (leaf-write-cost.md §10).
  lazyThreshold(n: PNode, bytes: number, limit: number): boolean | undefined {
    const base = n.lazyBase!;
    const count = nodeLen(n);
    if (n.sameRows) {
      for (const fc of this.forCols) {
        if (!n.colDirty![fc.col]) bytes -= regionSaving(base, fc.col);
      }
      if (bytes > limit && n.arrayElements != null && n.wsum !== undefined) {
        const r = (base.dirs as PaxDirs).regions[this.itemCols[0]!.col] as ArrRegion;
        const plain = 2 * count + n.wsum - count * this.arrayFixedBytes;
        const packed = count + r.w + 1 + Math.ceil((n.arrayElements * r.bits) / 8);
        bytes -= Math.max(0, plain - packed);
      }
      return bytes <= limit ? true : undefined;
    }
    if (count >= base.n) return undefined;
    for (const fc of this.forCols) bytes -= count * fc.w;
    if (bytes <= limit) return undefined;
    if (this.itemCols.length === 0) return false;
    let original = false;
    for (const ic of this.itemCols) {
      if (ic.arrW !== 0) {
        const reg = (base.dirs as PaxDirs).regions[ic.col]!;
        if (reg.kind !== "arr" || reg.w !== ic.arrW) return undefined;
        if (this.arrayFixedBytes && n.wsum !== undefined) {
          const spans = n.wsum - count * this.arrayFixedBytes;
          const quick = packedArraySavingBound(base.payload, reg, n.lazy!, spans);
          if (quick !== undefined && bytes - quick > limit) return false;
        }
        const bound = packedArraySavingBound(base.payload, reg, n.lazy!);
        if (bound === undefined) return undefined;
        bytes -= bound;
        original = true;
        continue;
      }
      // A deletion increases dictionary savings by at most one byte.
      if (base.n > 256) return undefined;
      if (!original) {
        for (const at of n.lazy!) if (at < 0) return undefined;
        original = true;
      }
      bytes -= regionSaving(base, ic.col) + (base.n - count);
    }
    return bytes > limit ? false : undefined;
  }

  measureLazy(n: PNode, cap: Cap, memo: CompressMemo | null = null): LeafFacts {
    const f = this.newFacts();
    const base = n.lazyBase!;
    const same = n.sameRows === true;
    const dirty = n.colDirty;
    if (same) {
      f.forFrozen = this.forCols.map(() => false);
      f.forSave = this.forCols.map(() => 0);
      f.itemFrozen = this.itemCols.map(() => false);
      f.itemSave = this.itemCols.map(() => 0);
    }
    for (let j = 0; j < this.forCols.length; j++) {
      const c = this.forCols[j]!.col;
      if (same && !dirty![c]) {
        f.forFrozen![j] = true;
        f.forSave[j] = regionSaving(base, c);
        f.frozen++;
      } else {
        this.forRangeOf(f, j, n);
      }
    }
    for (let j = 0; j < this.itemCols.length; j++) {
      const c = this.itemCols[j]!.col;
      if (same && !dirty![c]) {
        f.itemFrozen![j] = true;
        f.itemSave[j] = regionSaving(base, c);
        f.frozen++;
      } else {
        f.items[j] = this.itemAccOf(n, j, cap, memo);
      }
    }
    return f;
  }

  refreshLazy(facts: unknown, n: PNode): void {
    const f = facts as LeafFacts;
    if (!f.stale) return;
    for (let j = 0; j < this.forCols.length; j++) {
      if (f.forStale[j]) this.forRangeOf(f, j, n, true);
    }
    f.stale = false;
  }

  frozen(facts: unknown): number {
    return (facts as LeafFacts).frozen;
  }

  // replaceCols follows the replacement of row i (not yet applied to n) in a leaf whose rows are its
  // page's. A measured column is untouched only when the old row is the page's and the new one
  // stores the same bytes there; otherwise it takes the old value out and the new one in. A frozen
  // column the replacement changes is thawed. Columns to measure again are left in redoFor /
  // redoItem for remeasure, which runs once the row is in place.
  replaceCols(
    facts: unknown,
    n: PNode,
    i: number,
    key: Uint8Array,
    row: Row,
    cap: Cap,
    changed: boolean[],
    wasLazy: boolean,
    memo: CompressMemo | null = null,
  ): void {
    const f = facts as LeafFacts;
    const forFrozen = f.forFrozen!;
    const itemFrozen = f.itemFrozen!;
    f.redoFor.length = 0;
    f.redoItem.length = 0;
    const touched = (c: number): boolean => changed[c]! || !wasLazy;
    let needFors = false;
    for (let j = 0; j < this.forCols.length; j++) {
      needFors = needFors || (!forFrozen[j] && touched(this.forCols[j]!.col));
    }
    let needItems = false;
    for (let j = 0; j < this.itemCols.length; j++) {
      needItems = needItems || (!itemFrozen[j] && touched(this.itemCols[j]!.col));
    }
    if (needFors || needItems) {
      // The whole old row is decoded only for the items, whose classification needs its plan.
      const old = needItems ? rowAt(n, i) : null;
      for (let j = 0; j < this.forCols.length; j++) {
        const fc = this.forCols[j]!;
        if (forFrozen[j] || !touched(fc.col)) continue;
        this.removeFor(f, j, old !== null ? old[fc.col]! : colAt(n, i, fc.col));
        const nv = row[fc.col]!;
        if (nv.kind !== "null") {
          forRangeAddValue(f.fors[j]!, this.colTypes[fc.col]!, fc.w, nv);
          f.forCnt[j]!++;
        }
      }
      if (old !== null) {
        this.classify(key, old, cap, this.scratch, memo);
        this.classify(key, row, cap, this.scratch2, memo);
        for (let j = 0; j < this.itemCols.length; j++) {
          const ic = this.itemCols[j]!;
          if (itemFrozen[j] || !touched(ic.col)) continue;
          const a = this.scratch[j]!;
          const b = this.scratch2[j]!;
          if (sameItem(a, b)) continue;
          if (this.removeItem(f.items[j]!, ic.arrW, a)) this.addItem(f.items[j]!, ic.arrW, b);
          else f.redoItem.push(j);
        }
      }
    }
    for (let j = 0; j < this.forCols.length; j++) {
      if (forFrozen[j] && changed[this.forCols[j]!.col]) {
        forFrozen[j] = false;
        f.frozen--;
        f.redoFor.push(j);
      }
    }
    for (let j = 0; j < this.itemCols.length; j++) {
      if (itemFrozen[j] && changed[this.itemCols[j]!.col]) {
        itemFrozen[j] = false;
        f.frozen--;
        f.redoItem.push(j);
      }
    }
  }

  // remeasure measures the columns replaceCols left for it, over the leaf's rows as they now are.
  remeasure(facts: unknown, n: PNode, cap: Cap, memo: CompressMemo | null = null): void {
    const f = facts as LeafFacts;
    for (const j of f.redoFor) this.forRangeOf(f, j, n);
    for (const j of f.redoItem) f.items[j] = this.itemAccOf(n, j, cap, memo);
    f.redoFor.length = 0;
    f.redoItem.length = 0;
  }

  cloneFacts(facts: unknown): LeafFacts {
    const f = facts as LeafFacts;
    return {
      fors: f.fors.map(cloneForRange),
      forCnt: f.forCnt.slice(),
      forStale: f.forStale.slice(),
      stale: f.stale,
      items: f.items.map((a) => ({
        ...a,
        seen: a.seen === null ? null : new Map(a.seen),
        r: { ...a.r },
      })),
      forFrozen: f.forFrozen === null ? null : f.forFrozen.slice(),
      forSave: f.forSave.slice(),
      itemFrozen: f.itemFrozen === null ? null : f.itemFrozen.slice(),
      itemSave: f.itemSave.slice(),
      frozen: f.frozen,
      redoFor: [],
      redoItem: [],
      distinct: f.distinct,
      group: f.group,
    };
  }

  // --- one pass over a leaf that does not fit as plain regions: its facts and its split point ---

  // classifyAll classifies every row (items[i][j] is row i's item for item column j); empty when
  // the tree has no item column.
  private classifyAll(
    keys: Uint8Array[],
    rows: Row[],
    cap: Cap,
    memo: CompressMemo | null,
  ): LeafItem[][] {
    const k = this.itemCols.length;
    const items: LeafItem[][] = new Array(k === 0 ? 0 : rows.length);
    for (let i = 0; i < items.length; i++) {
      const out: LeafItem[] = new Array(k);
      for (let j = 0; j < k; j++) out[j] = newLeafItem();
      this.classify(keys[i]!, rows[i]!, cap, out, memo);
      items[i] = out;
    }
    return items;
  }

  // scan classifies every row and scans each dictionary column once: the only pass that hashes the
  // column's values.
  scan(keys: Uint8Array[], rows: Row[], cap: Cap, memo: CompressMemo | null = null): LeafScan {
    const n = rows.length;
    const k = this.itemCols.length;
    const items = this.classifyAll(keys, rows, cap, memo);
    const first = new Array<Uint8Array | null>(k).fill(null);
    const last = new Array<Uint8Array | null>(k).fill(null);
    const dups = new Array<boolean>(k).fill(false);
    let anyDups = false;
    for (let j = 0; j < k; j++) {
      if (this.itemCols[j]!.arrW !== 0) continue;
      const fst = new Uint8Array(n);
      const lst = new Uint8Array(n);
      const at = new Map<string, number>(); // payload -> its latest row
      for (let i = 0; i < n; i++) {
        const it = items[i]![j]!;
        if (it.kind !== ITEM_SHARED) continue;
        const prev = at.get(it.key);
        if (prev !== undefined) {
          lst[prev] = 0;
          dups[j] = true;
          anyDups = true;
        } else {
          fst[i] = 1;
        }
        lst[i] = 1;
        at.set(it.key, i);
      }
      first[j] = fst;
      last[j] = lst;
    }
    return {
      items,
      first,
      last,
      dups,
      anyDups,
      runFors: this.forCols.map((fc) => newForColRange(fc.w)),
      runD: new Array<number>(k).fill(0),
      runDup: new Array<number>(k).fill(0),
      runNull: new Array<boolean>(k).fill(false),
      runArr: this.itemCols.map(() => newItemAcc(false)),
    };
  }

  // scanDistinct is the scan of rows known to repeat no dictionary payload (the rows of leaves of
  // one distinct group): nothing is hashed, and with no packed-array column no row is classified.
  scanDistinct(
    keys: Uint8Array[],
    rows: Row[],
    cap: Cap,
    memo: CompressMemo | null = null,
  ): LeafScan {
    if (leafSizesCheckOn() && this.scan(keys, rows, cap, memo).anyDups) {
      throw new Error("BUG: a repeated payload in a distinct group");
    }
    const k = this.itemCols.length;
    return {
      items: this.itemCols.some((ic) => ic.arrW !== 0)
        ? this.classifyAll(keys, rows, cap, memo)
        : null,
      first: new Array<Uint8Array | null>(k).fill(null),
      last: new Array<Uint8Array | null>(k).fill(null),
      dups: new Array<boolean>(k).fill(false),
      anyDups: false,
      runFors: this.forCols.map((fc) => newForColRange(fc.w)),
      runD: new Array<number>(k).fill(0),
      runDup: new Array<number>(k).fill(0),
      runNull: new Array<boolean>(k).fill(false),
      runArr: this.itemCols.map(() => newItemAcc(false)),
    };
  }

  scanDups(scan: unknown): boolean {
    return (scan as LeafScan).anyDups;
  }

  // scanFacts is the size facts of rows [lo, hi) of a scanned leaf. A dictionary column with no
  // repeated payload is kept as distinct, with no map; one with repeats is counted into a map.
  // group is the facts' distinct group, or null.
  scanFacts(
    scan: unknown,
    rows: Row[],
    lo: number,
    hi: number,
    group: object | null = null,
  ): LeafFacts {
    const sc = scan as LeafScan;
    const f = this.newFacts();
    f.group = group;
    const items = sc.items;
    // A short tail first seeds both extremes for columns ordered with the key.
    const tail = hi - lo > 2 * (PFOR_MAX_K + 2) ? hi - (PFOR_MAX_K + 2) : hi;
    for (let i = tail; i < hi; i++) this.addFors(f, rows[i]!);
    for (let i = lo; i < tail; i++) this.addFors(f, rows[i]!);
    for (let j = 0; j < this.itemCols.length; j++) {
      const a = f.items[j]!;
      const w = this.itemCols[j]!.arrW;
      if (items !== null && (w !== 0 || sc.dups[j])) {
        for (let i = lo; i < hi; i++) this.addItem(a, w, items[i]![j]!);
        continue;
      }
      if (items !== null) {
        for (let i = lo; i < hi; i++) {
          if (items[i]![j]!.kind === ITEM_NULL) a.nulls++;
          else a.d++;
        }
      } else {
        const c = this.itemCols[j]!.col;
        for (let i = lo; i < hi; i++) {
          if (rows[i]![c]!.kind === "null") a.nulls++;
          else a.d++;
        }
      }
      if (a.nulls > 0) a.d++;
      a.distinct = true;
      f.distinct = true;
    }
    return f;
  }

  // scanReset empties the scan's running half.
  scanReset(scan: unknown): void {
    const sc = scan as LeafScan;
    for (let j = 0; j < this.forCols.length; j++)
      sc.runFors[j] = newForColRange(this.forCols[j]!.w);
    for (let j = 0; j < this.itemCols.length; j++) {
      sc.runD[j] = 0;
      sc.runDup[j] = 0;
      sc.runNull[j] = false;
      if (this.itemCols[j]!.arrW !== 0) sc.runArr[j] = newItemAcc(false);
    }
  }

  // scanAdd takes row i into the running half; up says the half grows from the first row. Nothing
  // is hashed: a shared value repeats one already in the half exactly when it is not the first of
  // its payload (growing up) or not the last (growing down). A scan of distinct rows has no flags:
  // nothing repeats.
  scanAdd(scan: unknown, rows: Row[], i: number, up: boolean): void {
    const sc = scan as LeafScan;
    const row = rows[i]!;
    for (let j = 0; j < this.forCols.length; j++) {
      const fc = this.forCols[j]!;
      const v = row[fc.col]!;
      if (v.kind !== "null") forRangeAddValue(sc.runFors[j]!, this.colTypes[fc.col]!, fc.w, v);
    }
    if (this.itemCols.length === 0) return;
    if (sc.items === null) {
      // Distinct rows with no array column: a value is NULL or its own entry.
      for (let j = 0; j < this.itemCols.length; j++) {
        if (row[this.itemCols[j]!.col]!.kind !== "null") {
          sc.runD[j]!++;
        } else if (!sc.runNull[j]) {
          sc.runNull[j] = true;
          sc.runD[j]!++;
        }
      }
      return;
    }
    const items = sc.items[i]!;
    const flags = up ? sc.first : sc.last;
    for (let j = 0; j < this.itemCols.length; j++) {
      const it = items[j]!;
      const w = this.itemCols[j]!.arrW;
      if (w !== 0) {
        this.addItem(sc.runArr[j]!, w, it);
      } else if (it.kind === ITEM_NULL) {
        if (!sc.runNull[j]) {
          sc.runNull[j] = true;
          sc.runD[j]!++;
        }
      } else if (it.kind === ITEM_OWN) {
        sc.runD[j]!++;
      } else if (flags[j] === null || flags[j]![i] !== 0) {
        sc.runD[j]!++;
      } else {
        sc.runDup[j]! += 1 + it.len;
      }
    }
  }

  // scanSaving is the region savings of the running half, which holds count rows.
  scanSaving(scan: unknown, count: number): number {
    const sc = scan as LeafScan;
    let total = 0;
    for (let j = 0; j < this.forCols.length; j++) {
      const w = this.forCols[j]!.w;
      total += forRangeSaving(sc.runFors[j]!, w, count);
    }
    for (let j = 0; j < this.itemCols.length; j++) {
      const w = this.itemCols[j]!.arrW;
      if (w !== 0) {
        const a = sc.runArr[j]!;
        if (!a.bad) {
          total += arrSaving(count, w, a.empties, a.arrays, a.elems, forRangeBits(a.r, w));
        }
      } else {
        total += dictSaving(count, sc.runD[j]!, sc.runDup[j]!);
      }
    }
    return total;
  }

  // factsDistinct reports whether some dictionary of the facts is kept as distinct: such facts
  // cannot take a row, so the writer drops them before an insert or replacement.
  factsDistinct(facts: unknown): boolean {
    return (facts as LeafFacts).distinct;
  }

  // factsGroup is the distinct group of the facts, or null.
  factsGroup(facts: unknown): object | null {
    return (facts as LeafFacts).group;
  }

  // packedSavings is a Packed leaf's region savings three ways (tests): measured from its decoded
  // rows, measured in full from its stored spans, and as its page shows them. All three must agree.
  packedSavings(p: PackedLeaf, cap: Cap): { rows: number; spans: number; shown: number } {
    const count = p.n;
    const keys = new Array<Uint8Array>(count);
    const lazy = new Array<number>(count);
    const fresh = this.newFacts();
    for (let i = 0; i < count; i++) {
      keys[i] = p.key(i);
      lazy[i] = i;
      this.addRow(fresh, keys[i]!, p.row(i), cap, null);
    }
    const view: PNode = {
      keys,
      vals: [],
      weights: [],
      children: [],
      page: 0,
      lazyBase: p,
      lazy,
      sameRows: false,
    };
    let shown = 0;
    for (const fc of this.forCols) shown += regionSaving(p, fc.col);
    for (const ic of this.itemCols) shown += regionSaving(p, ic.col);
    return {
      rows: this.saving(fresh, count),
      spans: this.saving(this.measureLazy(view, cap, null), count),
      shown,
    };
  }

  // boundarySavings measures every candidate half of a split (format.md "Leaf split"): pre[m] is the
  // saving of rows [0, m) and suf[m] that of rows [m, n), each half with its own bases, widths and
  // dictionaries.
  boundarySavings(
    keys: Uint8Array[],
    rows: Row[],
    cap: Cap,
    memo: CompressMemo | null = null,
    scan: unknown = null,
  ): { pre: number[]; suf: number[] } {
    const n = rows.length;
    const k = this.itemCols.length;
    // The rows' items: the scan's when the leaf was scanned.
    const items =
      (scan !== null ? (scan as LeafScan).items : null) ?? this.classifyAll(keys, rows, cap, memo);
    const pre = new Array<number>(n + 1);
    const suf = new Array<number>(n + 1);
    // These only ever add, so their dictionaries stop counting past 256 entries.
    let f = this.newFacts(true);
    pre[0] = 0;
    for (let i = 0; i < n; i++) {
      this.addFors(f, rows[i]!);
      if (k !== 0) this.addItems(f, items[i]!);
      pre[i + 1] = this.saving(f, i + 1);
    }
    f = this.newFacts(true);
    suf[n] = 0;
    for (let i = n - 1; i >= 0; i--) {
      this.addFors(f, rows[i]!);
      if (k !== 0) this.addItems(f, items[i]!);
      suf[i] = this.saving(f, n - i);
    }
    return { pre, suf };
  }
}

// leafShape is the leaf shape of a tree whose leaves hold these value-column types (an index tree —
// empty colTypes) and whose keys all have length keyLen (0 when they vary): the column-class counts
// leafOverhead needs, and the sizer measuring the content-dependent savings (pmap.ts). Computed once
// per TableStore.
export function leafShape(colTypes: ColType[], keyLen = 0): LeafShape {
  let fixed = 0;
  let fixedBytes = keyLen;
  let elided = 0;
  let bits = 0;
  const forCols: ForCol[] = [];
  const itemCols: ItemCol[] = [];
  for (let c = 0; c < colTypes.length; c++) {
    const ty = colTypes[c]!;
    if (isElided(ty)) {
      elided++;
      continue;
    }
    const w = fixedValueWidth(ty);
    if (w !== null) {
      fixed++;
      fixedBytes += w;
      if (forEligible(ty)) forCols.push({ col: c, w });
      if (bitEligible(ty)) bits++;
      continue;
    }
    const arrW = arrElemWidth(ty);
    if (stringPayload(ty) || arrW !== 0) itemCols.push({ col: c, arrW });
  }
  const variable = colTypes.length - fixed - elided;
  // Only a single variable column can be isolated from the leaf total.
  const arrayFixedBytes = keyLen && variable === 1 && itemCols[0]?.arrW ? fixedBytes : 0;
  return {
    fixed,
    var: variable,
    elided,
    bits,
    keyLen,
    sizer:
      forCols.length === 0 && itemCols.length === 0
        ? null
        : new TableLeafSizer(colTypes, forCols, itemCols, arrayFixedBytes),
    edits: newLeafEdits(colTypes),
  };
}

// packedLeafSavings is TableLeafSizer.packedSavings for a Packed leaf of a tree with this shape, or
// null when the leaf is not Packed or no column has a content-dependent saving (tests).
export function packedLeafSavings(
  shape: LeafShape,
  cap: Cap,
  n: PNode,
): { rows: number; spans: number; shown: number } | null {
  const sizer = shape.sizer;
  if (n.packed === undefined || !(sizer instanceof TableLeafSizer)) return null;
  return sizer.packedSavings(n.packed, cap);
}

// regionSaving is the bytes column c's region saves on this page: its plain size less its stored
// size, 0 for a plain region.
function regionSaving(p: PackedLeaf, c: number): number {
  const payload = p.payload;
  const d = p.dirs as PaxDirs;
  const r = d.regions[c]!;
  const n = d.n;
  let plain: number;
  if (r.kind === "fixed") {
    if (r.lazy !== 2) return 0;
    plain = 1 + Math.ceil(n / 8) + n * r.width;
  } else if (r.kind === "arr") {
    plain = 1 + 2 * n;
    for (let i = 0; i < n; i++) plain += arrSpanLen(payload[r.counts + i]!, r.w);
  } else {
    if (r.codes < 0) return 0;
    plain = 1 + 2 * n;
    for (let i = 0; i < n; i++) {
      const e = payload[r.codes + i]!;
      plain += paxDirEnd(payload, r.ends, e) - (e === 0 ? 0 : paxDirEnd(payload, r.ends, e - 1));
    }
  }
  const at = d.colDir + 2 * c;
  const stored =
    ((payload[at + 2]! << 8) | payload[at + 3]!) - ((payload[at]! << 8) | payload[at + 1]!);
  return plain - stored;
}

// storedSame reports whether the leaf encoder, writing v as column c of an all-inline record, would
// write exactly the bytes page p stores for record i of that column. It answers false whenever that
// is not certain.
//
// An UPDATE's unassigned variable-width value reaches the write as the deferred handle the scan read
// from this page, so the first test is identity: a body that is the same bytes of the same buffer.
// Otherwise the bodies are compared, which also covers a page re-read since the scan and a value
// assigned its old content. A fixed-width value is compared with the dense slot.
function storedSame(ty: ColType, v: Value, p: PackedLeaf, c: number, i: number, sp: Span): boolean {
  const payload = p.payload;
  const d = p.dirs as PaxDirs;
  const r = d.regions[c]!;
  if (r.kind === "fixed" && r.lazy === 1) return true; // rebuilt from the key, which is the same
  const isNull = paxIsNull(payload, d, c, i);
  if (v.kind === "null" || isNull) return v.kind === "null" && isNull;
  if (r.kind === "arr" && v.kind === "array" && v.elements.length !== payload[r.counts + i])
    return false;
  if (r.kind === "fixed") {
    if (v.kind === "unfetched") return false;
    const w = r.width;
    const span: Span = { buf: payload, start: 0, end: 0 };
    paxFixedSpan(payload, d, r, i, span, FIXED_SPAN_SCRATCH);
    const body = FIXED_SCRATCH;
    writeFixedBody(body, 0, ty, v);
    for (let b = 0; b < w; b++) if (body[b] !== span.buf[span.start + b]) return false;
    return true;
  }
  const str = stringPayload(ty);
  let body: Uint8Array;
  if (v.kind === "unfetched") {
    if (v.ref.form !== 0x00) return false;
    body = v.ref.comp!;
  } else {
    body = EMPTY_BYTES; // encoded below, once the page's span is known to be inline
  }
  paxSpan(payload, d, c, i, sp);
  const buf = sp.buf;
  if (sp.end > buf.length || sp.end <= sp.start) return false;
  // The inline form a writer gives this value: the bare tag and a string's bytes, or 0x00 and the body.
  if (buf[sp.start] !== (str ? TAG_INLINE_BARE : 0x00)) return false;
  const start = sp.start + 1;
  const len = sp.end - start;
  if (v.kind !== "unfetched") {
    body = str ? valuePayload(ty, v) : encodeValue(ty, v).subarray(1);
  }
  if (body.length !== len) return false;
  if (body.buffer === buf.buffer && body.byteOffset === buf.byteOffset + start) return true;
  for (let b = 0; b < len; b++) if (body[b] !== buf[start + b]) return false;
  return true;
}

// FIXED_SCRATCH holds one fixed-width slot (the widest is a host bytes(255) slot).
const FIXED_SCRATCH = new Uint8Array(255);

// newLeafEdits is the format layer's part of a lazy leaf's row edits (pmap.ts LeafEdits), over a
// tree's column types. A function, not a class: leafShape runs while this module is still loading
// (storage.ts builds a shape at its top level), before a class declaration here is initialized.
//
// The size summed by both methods is the record's all-inline size, exactly as planDispositions
// measures it; at most RECORD_MAX means no disposition plan runs and every value is written inline.
function newLeafEdits(colTypes: ColType[]): LeafEdits {
  const span: Span = { buf: new Uint8Array(0), start: 0, end: 0 };
  return {
    changedCols(
      base: PackedLeaf,
      at: number,
      key: Uint8Array,
      row: Row,
      cap: Cap,
      changed: boolean[],
    ): boolean {
      const d = base.dirs as PaxDirs;
      let size = key.length;
      for (let c = 0; c < colTypes.length; c++) {
        const ty = colTypes[c]!;
        const same = storedSame(ty, row[c]!, base, c, at, span);
        changed[c] = !same;
        if (isElided(ty)) continue; // rebuilt from the key: no stored bytes
        const w = fixedValueWidth(ty);
        if (w !== null) size += w;
        else if (same) size += paxValueLen(base.payload, d, c, at);
        else size += valueFacts(ty, row[c]!)[0];
      }
      return size <= recordMaxFor(cap.c, colTypes.length);
    },
    rowAllInline(key: Uint8Array, row: Row, cap: Cap): boolean {
      let size = key.length;
      for (let c = 0; c < colTypes.length; c++) {
        const ty = colTypes[c]!;
        if (isElided(ty)) continue;
        const w = fixedValueWidth(ty);
        size += w !== null ? w : valueFacts(ty, row[c]!)[0];
      }
      return size <= recordMaxFor(cap.c, colTypes.length);
    },
  };
}

// A value's planned on-disk disposition (large-values.md §2/§12/§13).
type ValueDisp = "inline" | "inlineComp" | "external" | "externalComp";

// A record's resolved disposition plan: per-column form, the LZ4 block a compressed form
// carries (so the serializer never re-compresses), the on-disk record size (the B-tree split
// weight), and the value_compress slabs the plan's pass-1 attempts cost (cost.md §3).
type RecordPlan = {
  disp: ValueDisp[];
  // comp is the LZ4 block of a compressed form, or null when the block is the one already on a
  // deferred external-compressed value's chain (large-values.md §15) — compLen is its length either
  // way.
  comp: (Uint8Array | null)[];
  compLen: number[];
  size: number;
  compressUnits: number;
  // external is the bytes externalized values occupy on their overflow chains — the raw payload of an
  // external-plain value, the compressed block of an external-compressed one.
  external: number;
  // payloadLen is each spillable, non-NULL value's content-payload length |P(v)| (0 otherwise) — the
  // raw length a compressed form records.
  payloadLen: number[];
};

// inlineHeaderLen is the bytes a leaf stores ahead of an inline-plain value's content payload P(v)
// (format.md "Leaf node"): the presence tag alone — 0x05 for a text / bytea / json value, whose span
// gives its length, and 0x00 for every other spillable body, whose payload is the body itself.
function inlineHeaderLen(_ty: ColType): number {
  return 1;
}

// valueFacts returns one variable-width value's planning facts: its inline-plain encoded size and its
// content-payload length. A deferred value supplies both from its stored fields, without reading its
// chain or decompressing its block (large-values.md §15).
function valueFacts(ty: ColType, v: Value): [number, number] {
  if (v.kind === "null") return [0, 0];
  if (v.kind === "unfetched") {
    const u = v.ref;
    let payload: number;
    // An inline-deferred value holds its content payload (a string's bytes, or the body after the tag).
    if (u.form === 0x00) payload = u.comp!.length;
    else if (u.form === TAG_EXTERNAL) payload = u.storedLen;
    else payload = u.rawLen;
    return [payload + inlineHeaderLen(ty), payload];
  }
  if (!isSpillable(ty)) return [encodeValue(ty, v).length, 0];
  // A spillable value's inline-plain encoding is its header then its payload P(v), so neither is
  // built just to be measured: a text / json body's length is its string's UTF-8 byte count (not
  // its UTF-16 length), a bytea body's its byte length.
  let payload: number;
  if (v.kind === "text" || v.kind === "bpchar" || v.kind === "json" || v.kind === "jsonpath")
    payload = utf8Length(v.text);
  else if (v.kind === "host" && v.body !== undefined) payload = v.body.length;
  else if (v.kind === "array" && ty.kind === "array") payload = arrayBodyLen(ty.elem, v);
  else payload = valuePayload(ty, v).length;
  return [inlineHeaderLen(ty) + payload, payload];
}

// arrayBodyLen is encodeArrayBody(elem, a).length. An array of fixed-width elements is measured from
// its shape (the header, the null bitmap when an element is NULL, and a slot per present element);
// any other is encoded.
function arrayBodyLen(
  elem: ColType,
  a: { dims: number[]; lbounds: number[]; elements: Value[] },
): number {
  const w = fixedValueWidth(elem);
  if (w === null) return encodeArrayBody(elem, a).length;
  const elems = a.elements;
  if (elems.length === 0) return 2;
  let present = 0;
  for (const e of elems) if (e.kind !== "null") present++;
  const bitmap = present === elems.length ? 0 : Math.ceil(elems.length / 8);
  return 2 + 8 * a.dims.length + bitmap + present * w;
}

// planningPayload is the content payload P(v) of a value the planner compresses: a resident value's,
// or an inline-deferred value's, which is the bytes it holds (a text / bytea / json value's content,
// every other spillable body whole — format.md "Leaf node"). No decode, so a corrupt span cannot fail
// planning; resolving it later reports it.
function planningPayload(ty: ColType, v: Value): Uint8Array {
  if (v.kind === "unfetched") {
    if (v.ref.form !== 0x00)
      throw new Error("BUG: a stored large form's compression outcome is known");
    return v.ref.comp!;
  }
  return valuePayload(ty, v);
}

// inlinePlanArrays is the shared, read-only per-column arrays of an all-inline-plain plan with k
// columns: every disposition inline, no compressed block, zero lengths. An inline plan's payloadLen is
// never read (only the compressed and external dispositions read it).
const INLINE_PLAN_ARRAYS = new Map<
  number,
  { disp: ValueDisp[]; comp: (Uint8Array | null)[]; zeros: number[] }
>();
function inlinePlanArrays(k: number): {
  disp: ValueDisp[];
  comp: (Uint8Array | null)[];
  zeros: number[];
} {
  let a = INLINE_PLAN_ARRAYS.get(k);
  if (a === undefined) {
    a = {
      disp: Object.freeze(new Array<ValueDisp>(k).fill("inline")) as ValueDisp[],
      comp: Object.freeze(new Array<Uint8Array | null>(k).fill(null)) as (Uint8Array | null)[],
      zeros: Object.freeze(new Array<number>(k).fill(0)) as number[],
    };
    INLINE_PLAN_ARRAYS.set(k, a);
  }
  return a;
}

// planDispositions decides each column's on-disk disposition (large-values.md §3/§12/§13;
// format.md "Large values"). Spill only when forced: if the all-inline-plain record already fits
// RECORD_MAX, nothing is compressed or spilled. Otherwise two passes, each visiting largest
// encoded size first, ties by ascending column index — deterministic, a §8 contract:
// (1) compress eligible values (payload ≥ S_COMPRESS), adopting iff the encoded compressed form
// is strictly smaller (store-smaller); (2) externalize values whose current encoded size still
// beats their pointer, moving the bytes pass 1 chose (compressed → a 0x04 chain of the
// compressed block) until the record fits. Shared by the serializer and recordSize (the B-tree
// split weight): in-memory node boundaries must match the serialized pages.
//
// The plan is a function of the row's logical values alone. A deferred value (large-values.md §15)
// contributes its sizes from its stored fields, and the outcome of a compression attempt on it is
// already known from its stored form: an external-plain value was attempted and rejected (pass 2
// ran, so pass 1 visited every candidate first), and an inline- or external-compressed one was
// adopted with the block it stores. Only an inline-deferred value, whose stored form records no
// outcome, is compressed when an attempt reaches it — from the bytes it holds.
function planDispositions(
  colTypes: ColType[],
  key: Uint8Array,
  row: Row,
  cap: Cap,
  memo: CompressMemo | null = null,
): RecordPlan {
  const capacity = cap.c;
  const max = recordMaxFor(capacity, colTypes.length);
  // The common case: the all-inline-plain record fits, so nothing is compressed or spilled and the
  // per-column arrays are the all-inline constants (never mutated). Measures exactly as the inline
  // pass below.
  {
    let size = key.length;
    for (let i = 0; i < colTypes.length; i++) {
      const ty = colTypes[i]!;
      if (isElided(ty)) continue; // rebuilt from the key: no stored bytes
      const w = fixedValueWidth(ty);
      size += w !== null ? w : valueFacts(ty, row[i]!)[0];
    }
    if (size <= max) {
      const k = inlinePlanArrays(colTypes.length);
      return {
        disp: k.disp,
        comp: k.comp,
        compLen: k.zeros,
        size,
        compressUnits: 0,
        external: 0,
        payloadLen: k.zeros,
      };
    }
  }
  const plan: RecordPlan = {
    disp: new Array<ValueDisp>(colTypes.length).fill("inline"),
    comp: new Array<Uint8Array | null>(colTypes.length).fill(null),
    compLen: new Array<number>(colTypes.length).fill(0),
    size: 0,
    compressUnits: 0,
    external: 0,
    payloadLen: new Array<number>(colTypes.length).fill(0),
  };
  // Each column's inline-plain contribution to recordSize (the v24 basis — format.md "Record"): a
  // fixed-width column always its width (a NULL occupies a zero-filled slot); a variable-width
  // column 0 when NULL (a zero-length span) else its tagged inline encoding.
  const inline = colTypes.map((ty, i) => {
    if (isElided(ty)) return 0; // rebuilt from the key: no stored bytes
    const w = fixedValueWidth(ty);
    if (w !== null) return w;
    const [size, payload] = valueFacts(ty, row[i]!);
    if (isSpillable(ty)) plan.payloadLen[i] = payload;
    return size;
  });
  const cur = inline.slice();
  let size = key.length + inline.reduce((a, b) => a + b, 0);
  // Pass 1 — compress (lz4.md): spillable, non-NULL, payload ≥ S_COMPRESS; largest inline-plain
  // encoded size first, ties by ascending index (Array.prototype.sort is stable, ES2019+).
  // Every attempt is metered (ceil(raw/capacity) value_compress slabs) whether or not
  // store-smaller adopts it — including an attempt whose outcome a deferred value's stored form
  // already records (cost.md §3: the unit counts the logical attempt).
  let cand: number[] = [];
  for (let i = 0; i < colTypes.length; i++) {
    if (plan.payloadLen[i]! >= S_COMPRESS) cand.push(i);
  }
  cand.sort((a, b) => inline[b]! - inline[a]!);
  for (const i of cand) {
    if (size <= max) break;
    plan.compressUnits += Math.ceil(plan.payloadLen[i]! / capacity);
    const v = row[i]!;
    let comp: Uint8Array | null = null;
    let compLen = -1; // -1: the attempt is known to be rejected
    if (v.kind === "unfetched" && v.ref.form !== 0x00) {
      if (v.ref.form === TAG_INLINE_COMP) {
        comp = v.ref.comp!;
        compLen = comp.length;
      } else if (v.ref.form === TAG_EXTERNAL_COMP) {
        compLen = v.ref.storedLen; // the block stays on the value's chain
      }
    } else {
      const known = memo?.lookup(v);
      if (known !== undefined) {
        comp = known.block;
        compLen = known.compLen;
      } else {
        // The attempt's block is a view of the encoder's worst-case buffer; it is copied out only if
        // adopted.
        const block = lz4CompressScratch(planningPayload(colTypes[i]!, v));
        compLen = block.length;
        if (INLINE_COMP_OVERHEAD + compLen < inline[i]!) comp = block.slice();
        memo?.record(v, comp, compLen);
      }
    }
    if (compLen >= 0 && INLINE_COMP_OVERHEAD + compLen < inline[i]!) {
      size = size - cur[i]! + INLINE_COMP_OVERHEAD + compLen;
      cur[i] = INLINE_COMP_OVERHEAD + compLen;
      plan.disp[i] = "inlineComp";
      plan.comp[i] = comp;
      plan.compLen[i] = compLen;
    }
  }
  if (size <= max) {
    plan.size = size;
    return plan;
  }
  // Pass 2 — externalize: anything whose current encoded size beats its pointer, largest
  // current size first, ties by ascending index. (A NULL is 1 byte and never qualifies.)
  cand = [];
  // An encrypted file's external pointer also carries its chain's first-page tag (encrypted.md §2).
  for (let i = 0; i < colTypes.length; i++) {
    const ptr =
      (plan.disp[i] === "inlineComp" ? EXTERNAL_COMP_PTR_LEN : EXTERNAL_PTR_LEN) + cap.tag;
    if (isSpillable(colTypes[i]!) && cur[i]! > ptr) cand.push(i);
  }
  cand.sort((a, b) => cur[b]! - cur[a]!);
  for (const i of cand) {
    if (size <= max) break;
    const compressed = plan.disp[i] === "inlineComp";
    const ptr = (compressed ? EXTERNAL_COMP_PTR_LEN : EXTERNAL_PTR_LEN) + cap.tag;
    plan.external += compressed ? plan.compLen[i]! : plan.payloadLen[i]!;
    plan.disp[i] = compressed ? "externalComp" : "external";
    size = size - cur[i]! + ptr;
    cur[i] = ptr;
  }
  plan.size = size;
  return plan;
}

// CompressMemo holds, for one writing transaction's table store, the outcome of each pass-1
// compression attempt on a resident text / bytea / json value: the block's length and, when
// store-smaller adopts it, the block. The same value is planned for its value_compress charge, its
// B-tree weight, and its commit encoding; with the memo it is compressed once. The outcome depends
// only on the value's payload bytes, and values are immutable, so keying by the value object is exact
// and plans, bytes, and costs are unchanged. (A string key would be no better: V8 hashes a string
// longer than 16383 code units by its length alone, so equal-length payloads would share one
// bucket.) A WeakMap, so the memo keeps no value the transaction has dropped. The store's writer owns
// it; a clone starts without one, and the commit encoder drops it once it has planned the store's dirty
// leaves (serializeIncremental), so a published or rolled-back store keeps nothing.
export class CompressMemo {
  private entries = new WeakMap<Value, { block: Uint8Array | null; compLen: number }>();

  // lookup returns the recorded outcome for v (block null when the attempt was rejected), or
  // undefined. A value that is not a resident text / bytea / json body never hits.
  lookup(v: Value): { block: Uint8Array | null; compLen: number } | undefined {
    if (!memoizable(v)) return undefined;
    return this.entries.get(v);
  }

  // record remembers the outcome of compressing v's payload.
  record(v: Value, block: Uint8Array | null, compLen: number): void {
    if (memoizable(v)) this.entries.set(v, { block, compLen });
  }
}

function memoizable(v: Value): boolean {
  return (
    v.kind === "text" ||
    v.kind === "bpchar" ||
    (v.kind === "host" && v.body !== undefined) ||
    v.kind === "json" ||
    v.kind === "jsonpath"
  );
}

// deferredInStoredForm reports, per column, whether the value is deferred AND the record's plan
// stores it in exactly its stored form (large-values.md §15) — the deferred values a rewritten
// record may keep, written from their stored bytes with their chains kept.
export function deferredInStoredForm(
  colTypes: ColType[],
  key: Uint8Array,
  row: Row,
  cap: Cap,
): boolean[] {
  const plan = planDispositions(colTypes, key, row, cap);
  return row.map((v, i) => {
    if (v.kind !== "unfetched") return false;
    switch (v.ref.form) {
      case 0x00:
        return plan.disp[i] === "inline";
      case TAG_INLINE_COMP:
        return plan.disp[i] === "inlineComp";
      case TAG_EXTERNAL:
        return plan.disp[i] === "external";
      default:
        return plan.disp[i] === "externalComp";
    }
  });
}

// recordSize is the on-disk size of a record — the weight the page-backed B-tree splits on
// (format.md). Accounts for compression and out-of-line spill: a compressed value contributes
// its compressed inline form, an externalized one its fixed pointer size (large-values.md
// §12/§13). Must equal what the serializer produces, so in-memory node boundaries match
// serialized page boundaries.
export function recordSize(colTypes: ColType[], key: Uint8Array, row: Row, cap: Cap): number {
  return planDispositions(colTypes, key, row, cap).size;
}

// recordFootprint returns a record's on-disk record size (the split weight) and its stored bytes —
// that size plus the overflow-chain payload of its externalized values (memory.md §7, the
// pending-write measure).
export function recordFootprint(
  colTypes: ColType[],
  key: Uint8Array,
  row: Row,
  cap: Cap,
  memo: CompressMemo | null = null,
): [number, number] {
  const plan = planDispositions(colTypes, key, row, cap, memo);
  return [plan.size, plan.size + plan.external];
}

// A bound string-length read can collect the same units as spanScanUnits
// without visiting the record twice. Check framing before updating units.
// A malformed header is left to the ordinary reader.
function stringSpanOctets(
  span: Span,
  cap: Cap,
  units?: { pages: number; decompress: number },
): number {
  const { buf, start, end } = span;
  const len = end - start;
  if (len === 0) return -1;
  if (end > buf.length) return NaN;
  switch (buf[start]) {
    case TAG_INLINE_BARE:
      return len - 1;
    case TAG_EXTERNAL: {
      if (len !== EXTERNAL_PTR_LEN + cap.tag) return NaN;
      const bytes = u32At(buf, start + 5);
      if (units) units.pages += Math.ceil(bytes / capChain(cap));
      return bytes;
    }
    case TAG_INLINE_COMP: {
      if (
        len < INLINE_COMP_OVERHEAD ||
        len !== INLINE_COMP_OVERHEAD + ((buf[start + 5]! << 8) | buf[start + 6]!)
      )
        return NaN;
      const bytes = u32At(buf, start + 1);
      if (units) units.decompress += Math.ceil(bytes / cap.c);
      return bytes;
    }
    case TAG_EXTERNAL_COMP: {
      if (len !== EXTERNAL_COMP_PTR_LEN + cap.tag) return NaN;
      const bytes = u32At(buf, start + 9);
      if (units) {
        units.pages += Math.ceil(u32At(buf, start + 5) / capChain(cap));
        units.decompress += Math.ceil(bytes / cap.c);
      }
      return bytes;
    }
    default:
      return NaN;
  }
}

// spanScanUnits returns the large-value units one stored variable-column span payload[start, end)
// contributes to a scan's cost block (cost.md §3) — read straight off its presence tag and pointer
// fields, the same numbers recordScanUnits reads off the unfetched reference readValueLazy would build
// from these bytes: one page_read per overflow-chain page and ceil(raw_len / capacity) value_decompress
// slabs per compressed value; nothing for an inline-plain value. A malformed span adds nothing
// (resolving it reports the corruption). Packed-leaf.md §11 Track A4.
export function spanScanUnits(
  payload: Uint8Array,
  start: number,
  end: number,
  cap: Cap,
  units: { pages: number; decompress: number },
): void {
  // A chain page carries C − tag bytes of content after its successor's tag (encrypted.md §2); a
  // decompress slab is C.
  const capacity = cap.c;
  const slab = capChain(cap);
  const field = (at: number): number | null => {
    const p = start + at;
    if (p + 4 > end) return null;
    return u32At(payload, p);
  };
  if (start >= end) return;
  const tag = payload[start]!;
  if (tag === TAG_EXTERNAL) {
    const len = field(5);
    if (len !== null) units.pages += Math.ceil(len / slab);
  } else if (tag === TAG_INLINE_COMP) {
    const raw = field(1);
    if (raw !== null) units.decompress += Math.ceil(raw / capacity);
  } else if (tag === TAG_EXTERNAL_COMP) {
    const stored = field(5);
    const raw = field(9);
    if (stored !== null && raw !== null) {
      units.pages += Math.ceil(stored / slab);
      units.decompress += Math.ceil(raw / capacity);
    }
  }
}

// recordScanUnits returns the per-record units a scan's up-front cost block charges beyond the
// B-tree nodes (cost.md §3; large-values.md §8/§12/§14): for every column in the query's TOUCHED
// SET (mask), pages = one page_read per overflow chain page (the chain carries the payload for
// external-plain, the COMPRESSED block for external-compressed) and decompress =
// ceil(raw/capacity) value_decompress slabs per compressed stored value (inline- or external-).
// Zero/zero for a fully-inline-plain record or an untouched column.
export function recordScanUnits(
  colTypes: ColType[],
  key: Uint8Array,
  row: Row,
  cap: Cap,
  mask: boolean[],
): { pages: number; decompress: number } {
  const capacity = cap.c;
  const slab = capChain(cap);
  let pages = 0;
  let decompress = 0;
  // A lazily-loaded row carries its on-disk forms as unfetched references (large-values.md
  // §14): read the units straight off them — no disposition re-plan. The numbers equal the plan
  // below by construction (the references ARE that plan's stored output, and a rewritten row keeps
  // a deferred value only where its plan stores it in its stored form — §15), so a paged and an
  // in-memory database charge identically (cost.md §3, logical cost). A row that also holds a
  // resident variable-width value (an UPDATE's new row) takes the plan.
  const residentVar = row.some(
    (v, i) => fixedValueWidth(colTypes[i]!) === null && v.kind !== "null" && v.kind !== "unfetched",
  );
  if (!residentVar && row.some((v) => v.kind === "unfetched")) {
    for (let i = 0; i < row.length; i++) {
      const v = row[i]!;
      if (!mask[i] || v.kind !== "unfetched") continue;
      if (v.ref.form === 0x00) {
        // Inline-deferred values live in the record — no chain page, no decompress slab
        // (lazy-record.md §8: cost is invariant; matches the resident plan's "inline").
      } else if (v.ref.form === TAG_EXTERNAL) {
        pages += Math.ceil(v.ref.storedLen / slab);
      } else if (v.ref.form === TAG_INLINE_COMP) {
        decompress += Math.ceil(v.ref.rawLen / capacity);
      } else {
        pages += Math.ceil(v.ref.storedLen / slab);
        decompress += Math.ceil(v.ref.rawLen / capacity);
      }
    }
    return { pages, decompress };
  }
  const plan = planDispositions(colTypes, key, row, cap);
  for (let i = 0; i < plan.disp.length; i++) {
    if (!mask[i]) continue; // an untouched column's chain/slabs are never read (cost.md §3)
    switch (plan.disp[i]) {
      case "external":
        pages += Math.ceil(plan.payloadLen[i]! / slab);
        break;
      case "inlineComp":
        decompress += Math.ceil(plan.payloadLen[i]! / capacity);
        break;
      case "externalComp":
        pages += Math.ceil(plan.compLen[i]! / slab);
        decompress += Math.ceil(plan.payloadLen[i]! / capacity);
        break;
    }
  }
  return { pages, decompress };
}

// recordCompressUnits returns the value_compress slabs storing this record costs — one
// ceil(raw/capacity) block per pass-1 compression attempt, adopted or not (cost.md §3;
// large-values.md §13). Charged once per stored row version at the statement's write site,
// never for B-tree re-encodes.
export function recordCompressUnits(
  colTypes: ColType[],
  key: Uint8Array,
  row: Row,
  cap: Cap,
  memo: CompressMemo | null = null,
): number {
  return planDispositions(colTypes, key, row, cap, memo).compressUnits;
}

// valuePayload is a value's content payload P(v) — the bytes stored in the overflow chain when it is
// externalized (large-values.md §12): raw UTF-8 for text, raw bytes for bytea, the decimal body
// (encoding minus its presence tag) for decimal, and for a COMPOSITE its body — the encoding minus the
// leading presence tag, i.e. the null bitmap + present-field bodies (spec/design/composite.md §4).
// Only spillable types reach here.
function valuePayload(ty: ColType, v: Value): Uint8Array {
  if (ty.kind === "composite" && v.kind === "composite")
    return encodeCompositeBody(ty.fields, v.fields);
  // An array's payload is its body (the ndim/flags/dims header + bitmap + element bodies); a large
  // array spills through the same overflow + LZ4 path (spec/design/array.md §4).
  if (ty.kind === "array" && v.kind === "array") return encodeArrayBody(ty.elem, v);
  // A range's payload is its body (the flags byte + present bound bodies, spec/design/ranges.md §4).
  if (ty.kind === "range" && v.kind === "range") return encodeRangeBody(ty.elem, v);
  if (v.kind === "text" || v.kind === "bpchar") return UTF8.encode(v.text);
  if (v.kind === "host" && v.body !== undefined) return v.body;
  // A jsonb- or decimal-class host value's payload is its class's built-in value's.
  if (v.kind === "host" && v.carried !== undefined) v = v.carried;
  // json's payload is the verbatim UTF-8 (no length prefix — the chain tracks its own length,
  // exactly like text), jsonpath's its canonical text; jsonb's payload is the tagged-node tree body
  // (spec/design/json.md §4/§2, jsonpath.md §1).
  if (v.kind === "json" || v.kind === "jsonpath") return UTF8.encode(v.text);
  if (v.kind === "jsonb") return jsonbBodyBytes(v.node);
  if (v.kind === "decimal" && ty.kind === "scalar") return encodeScalar(ty.scalar, v).subarray(1); // strip the presence tag
  throw engineError("data_corrupted", "only spillable values are externalized");
}

// valueFromPayload reconstructs a value from the P(v) content gathered from its overflow chain
// (inverse of valuePayload) — large-values.md §12.
function valueFromPayload(ty: ColType, payload: Uint8Array): Value {
  if (ty.kind === "composite") {
    // A composite's payload is its body (bitmap + present-field bodies); decode it with a fresh
    // cursor (spec/design/composite.md §4).
    return readCompositeBody(ty, payload, { pos: 0 }, "construct");
  }
  if (ty.kind === "array") {
    // An array's payload is its body; decode it with a fresh cursor (spec/design/array.md §4).
    return readArrayBody(ty, payload, { pos: 0 }, "construct");
  }
  if (ty.kind === "range") {
    // A range's payload is its body; decode it with a fresh cursor (spec/design/ranges.md §4).
    return readRangeBody(ty.elem, payload, { pos: 0 }, "construct");
  }
  // An enum is never spillable (enum.md §4), so it is never stored external.
  if (ty.kind === "enum") throw engineError("data_corrupted", "an enum value was stored external");
  if (ty.host !== undefined && ty.host.carriesClass) {
    // A jsonb- or decimal-class host value: its class's built-in value, carrying the type.
    const c = valueFromPayload({ kind: "scalar", scalar: ty.scalar }, payload);
    return hostClassValueOf(ty.host, c as CarriedValue);
  }
  // The jsonb class's payload is its tagged-node tree body (json.md §2).
  if (isJsonbCarrier(ty.scalar)) {
    return jsonbValue(decodeJsonbBody(payload, { pos: 0 }, "construct"));
  }
  // A host value's body is a bytea's (host-types.md §8).
  if (ty.host !== undefined) {
    // A string-valued inline type's body (json's) decodes in place; any other is copied.
    return ty.host.stringInput !== null
      ? storedHostValue(ty.host, payload)
      : hostValueOf(ty.host, payload.slice());
  }
  const s = ty.scalar;
  if (isTextLike(s)) {
    const str = decodeStoredText(payload);
    return isBpchar(s) ? bpcharValue(str) : textValue(str);
  }
  if (isVarbytesCarrier(s)) return byteaValue(payload.slice());
  if (s === "decimal") return decodeDecimalBody(payload, { pos: 0 }, "construct");
  throw engineError("data_corrupted", "a non-spillable type was stored external");
}

function decodeStoredText(payload: Uint8Array): string {
  try {
    return UTF8_DECODE.decode(payload);
  } catch {
    throw engineError("data_corrupted", "non-UTF-8 text value");
  }
}

// OverflowPageOut is one overflow page produced (built and sealed) while serializing a record's
// external value: its page index and stored bytes. Exported for the lazy-record white-box test
// (lazy_inline_values.test.ts); the barrel is unaffected.
export type OverflowPageOut = { index: number; bytes: Uint8Array };

// encodeInterior builds a v24 INTERIOR node payload (format.md "Interior node"): N+1 child
// pointers ‖ an N-entry end-offset separator directory ‖ the separator key blob. Record-free —
// no value codec, no overflow chains; a separator is raw order-preserving key bytes. In an encrypted
// file each child pointer is bound: its page then its tag (encrypted.md §2).
function encodeInterior(
  seps: Uint8Array[],
  childPages: { page: number; tag: Uint8Array | undefined }[],
  cap: Cap,
): Uint8Array {
  const w = new ByteWriter();
  for (const cp of childPages) writePointer(w, cp.page, cp.tag, cap);
  let off = 0;
  for (const s of seps) {
    off += s.length;
    w.u32(off);
  }
  for (const s of seps) w.bytes(s);
  return w.toBytes();
}

// ChainSource says where the leaf encoder finds a deferred value's stored bytes, and what it does
// with a deferred external value's existing overflow chain (large-values.md §15). An INCREMENTAL
// commit (share) keeps the chain: the rewritten record stores the same pointer and no chain page is
// written, because a chain page is immutable and the chain stays reachable from exactly one record of
// the new snapshot. A FROM-SCRATCH image renumbers every page, so it copies the chain's stored bytes —
// the raw payload or the compressed block, never decompressed — into a fresh chain. paging is the
// database the pointers name; shared collects the first page of every chain the encoder kept, so the
// live-page count does not count the chain as orphaned with the old leaf (memory.md §8.7).
// ChainMiss stops an incremental serialization that reached a deferred overflow chain missing from its
// commit-local chain cache (ts-runtime.md §11.1): the caller undoes the pass, awaits that whole chain,
// and serializes again. Never escapes incrementalImageSteps.
export class ChainMiss {
  readonly first: number;
  readonly firstTag: Uint8Array;
  readonly length: number;

  constructor(first: number, firstTag: Uint8Array, length: number) {
    this.first = first;
    this.firstTag = firstTag;
    this.length = length;
  }
}

export class ChainSource {
  readonly shared: number[] = [];
  private readonly paging: SharedPaging | null;
  private readonly share: boolean;
  // chains, when set, serves every chain page from a commit-local cache (an asynchronous write side):
  // a page it lacks raises ChainMiss for the chain being read (current) instead of a synchronous read.
  // The cache holds opened (plaintext) pages.
  private readonly chains: Map<number, Uint8Array> | null;
  private current: ChainMiss | null = null;

  constructor(
    paging: SharedPaging | null,
    share: boolean,
    chains: Map<number, Uint8Array> | null = null,
  ) {
    this.paging = paging;
    this.share = share;
    this.chains = chains;
  }

  private fetch(p: number, tag: Uint8Array): Uint8Array {
    if (this.paging === null) {
      throw engineError("data_corrupted", "deferred large value with no pager at encode");
    }
    if (this.chains === null) return this.paging.readBody(p, tag);
    const cached = this.chains.get(p);
    if (cached !== undefined) return cached;
    throw this.current!;
  }

  private tagLen(): number {
    return this.paging?.cap().tag ?? 0;
  }

  readChain(first: number, firstTag: Uint8Array, length: number): Uint8Array {
    this.current = new ChainMiss(first, firstTag, length);
    try {
      return readOverflowChain(
        first,
        firstTag,
        length,
        (p, t) => this.fetch(p, t),
        this.tagLen(),
        [],
      );
    } finally {
      this.current = null;
    }
  }

  // resident returns v materialized: a deferred value resolved through the database's pager
  // (unmetered, like all commit work), a resident value as is.
  resident(ty: ColType, v: Value): Value {
    if (v.kind !== "unfetched") return v;
    this.current = new ChainMiss(v.ref.firstPage, v.ref.firstTag ?? NO_TAG, v.ref.storedLen);
    try {
      return resolveUnfetched(ty, v.ref, (p, t) => this.fetch(p, t), this.tagLen());
    } finally {
      this.current = null;
    }
  }

  // keepChain returns the pointer to the first page of the chain carrying a deferred value's stored
  // bytes in the image being written: the existing chain itself (shared), or a fresh copy.
  keepChain(
    first: number,
    firstTag: Uint8Array,
    stored: number,
    seal: Sealer,
    take: () => number,
    ovf: OverflowPageOut[],
  ): { page: number; tag: Uint8Array } {
    if (this.share) {
      this.shared.push(first);
      return { page: first, tag: firstTag };
    }
    return writeOverflowChain(this.readChain(first, firstTag, stored), seal, take, ovf);
  }
}

// planBlock is the LZ4 block a compressed disposition stores: the plan's own block, or the one
// already on the deferred value's chain.
function planBlock(plan: RecordPlan, c: number, v: Value, src: ChainSource): Uint8Array {
  const own = plan.comp[c];
  if (own !== null && own !== undefined) return own;
  if (v.kind !== "unfetched" || v.ref.form !== TAG_EXTERNAL_COMP) {
    throw engineError("data_corrupted", "a chained LZ4 block with no chain");
  }
  return src.readChain(v.ref.firstPage, v.ref.firstTag ?? NO_TAG, v.ref.storedLen);
}

// encodeDisposedValue encodes one value's on-disk body given its planned disposition — the value
// codec, unchanged across the row-major and PAX leaf layouts (large-values.md §12/§13). An
// inline-plain value is encodeValue; the large-value forms carry a pointer / inline block and
// allocate overflow chains via `take`. The plan's LZ4 block is reused, so the serializer never
// re-compresses. A deferred value planned in its own stored form is written from its stored bytes —
// an inline body or block verbatim, an external pointer to its kept chain (§15) — so a rewritten
// record never re-reads, decompresses, or recompresses an unchanged value. An encrypted file's
// external pointer ends with its chain's first-page tag (encrypted.md §2).
function encodeDisposedValue(
  ty: ColType,
  v: Value,
  plan: RecordPlan,
  c: number,
  seal: Sealer,
  take: () => number,
  ovf: OverflowPageOut[],
  src: ChainSource,
): Uint8Array {
  const cap = seal.cap;
  const u = v.kind === "unfetched" ? v.ref : null;
  const rawLen = plan.payloadLen[c]!;
  const w = new ByteWriter();
  const tagOf = (tag: Uint8Array): void => {
    if (cap.tag !== 0) w.bytes(tag);
  };
  switch (plan.disp[c]) {
    case "external": {
      if (u !== null && u.form === TAG_EXTERNAL) {
        const first = src.keepChain(
          u.firstPage,
          u.firstTag ?? NO_TAG,
          u.storedLen,
          seal,
          take,
          ovf,
        );
        w.u8(TAG_EXTERNAL);
        w.u32(first.page);
        w.u32(u.storedLen);
        tagOf(first.tag);
        break;
      }
      const payload = valuePayload(ty, src.resident(ty, v));
      const first = writeOverflowChain(payload, seal, take, ovf);
      w.u8(TAG_EXTERNAL);
      w.u32(first.page);
      w.u32(payload.length);
      tagOf(first.tag);
      break;
    }
    case "inlineComp": {
      const comp = planBlock(plan, c, v, src);
      w.u8(TAG_INLINE_COMP);
      w.u32(rawLen);
      w.u16(comp.length);
      w.bytes(comp);
      break;
    }
    case "externalComp": {
      if (u !== null && u.form === TAG_EXTERNAL_COMP) {
        const first = src.keepChain(
          u.firstPage,
          u.firstTag ?? NO_TAG,
          u.storedLen,
          seal,
          take,
          ovf,
        );
        w.u8(TAG_EXTERNAL_COMP);
        w.u32(first.page);
        w.u32(u.storedLen);
        w.u32(u.rawLen);
        tagOf(first.tag);
        break;
      }
      // The chain carries the COMPRESSED block (its page count follows comp size).
      const comp = planBlock(plan, c, v, src);
      const first = writeOverflowChain(comp, seal, take, ovf);
      w.u8(TAG_EXTERNAL_COMP);
      w.u32(first.page);
      w.u32(comp.length);
      w.u32(rawLen);
      tagOf(first.tag);
      break;
    }
    default:
      // An inline-plain text / bytea / json value is the leaf tag 0x05 and its content, with no
      // length (format.md "Leaf node"); any other body follows the tag 0x00.
      if (u !== null && u.form === 0x00) {
        w.u8(stringPayload(ty) ? TAG_INLINE_BARE : 0x00);
        w.bytes(u.comp!);
      } else if (stringPayload(ty)) {
        w.u8(TAG_INLINE_BARE);
        w.bytes(valuePayload(ty, src.resident(ty, v)));
      } else {
        w.bytes(encodeValue(ty, src.resident(ty, v)));
      }
  }
  return w.toBytes();
}

// encodeLeafPax builds a v52 PAX (column-major) leaf payload from records in ascending key order
// (format.md "Leaf node"). Values encode in (record, column) order — so each external value's
// overflow chain allocates via `take` in exactly that order, keeping overflow page indices
// golden-pinned, and is built and sealed (last page first) into ovf before the leaf that points at it
// (encrypted.md §7) — then assembled: the leaf flags byte ‖ the key length (a fixed-key tree) ‖ the
// shared key prefix (when it saves bytes) ‖ the key directory (N u16 end offsets; absent in a
// fixed-key tree) ‖ the stored keys ‖ the column directory (K+1 u16 absolute offsets, colStart[K] =
// payload end) ‖ per stored column a region: its kind byte, then the kind's body. keyLen is the one
// length of every key of the tree, 0 when keys vary (an index tree, a variable-length primary key). A
// kept chain (src, large-values.md §15) allocates nothing. Exported for the lazy-record white-box test
// (lazy_inline_values.test.ts); the barrel (tooling.ts) is unaffected.
export function encodeLeafPax(
  colTypes: ColType[],
  keyLen: number,
  keys: Uint8Array[],
  rows: Row[],
  seal: Sealer,
  take: () => number,
  ovf: OverflowPageOut[],
  src: ChainSource = new ChainSource(null, false),
  memo: CompressMemo | null = null,
): Uint8Array {
  const n = keys.length;
  const k = colTypes.length;
  const widths = colTypes.map(fixedValueWidth);
  const elided = colTypes.map(isElided);
  // Encode each variable column's values in (record, column) order — overflow chains allocate here
  // — as their tagged disposed form (empty for NULL). A fixed-width column's slot (the untagged
  // inline body, zeros for NULL) is written straight into the payload below.
  const valBytes: (Uint8Array[] | null)[] = widths.map((w) =>
    w === null ? new Array<Uint8Array>(n) : null,
  );
  for (let i = 0; i < n; i++) {
    const plan = planDispositions(colTypes, keys[i]!, rows[i]!, seal.cap, memo);
    for (let c = 0; c < k; c++) {
      const vb = valBytes[c];
      if (vb === null) continue;
      const v = rows[i]![c]!;
      vb![i] =
        v.kind === "null"
          ? EMPTY_BYTES
          : encodeDisposedValue(colTypes[c]!, v, plan, c, seal, take, ovf, src);
    }
  }
  // An elided key column is not stored: the key must reproduce the value exactly, or readers would
  // see another.
  for (let c = 0; c < k; c++) {
    if (!elided[c]) continue;
    const ty = colTypes[c]!;
    const w = widths[c]!;
    const at = (ty.kind === "scalar" ? ty.keyAt! : 1) - 1;
    const slot = new Uint8Array(w);
    for (let i = 0; i < n; i++) {
      const v = rows[i]![c]!;
      const key = keys[i]!;
      let same = v.kind !== "null" && at + w <= key.length;
      if (same) {
        writeFixedBody(slot, 0, ty, v);
        for (let b = 0; b < w; b++) same = same && slot[b] === key[at + b];
      }
      if (!same) {
        throw engineError("data_corrupted", "a key column's value is not recoverable from its key");
      }
    }
  }
  const head = encodeLeafKeys(keyLen, keys);
  // Each stored column region, the smallest of its kinds (kind 0 on a tie).
  const regions = new Array<Uint8Array>(k);
  const bm = Math.ceil(n / 8);
  for (let c = 0; c < k; c++) {
    if (elided[c]) {
      regions[c] = EMPTY_BYTES; // an empty region: its directory entry equals the next column's
      continue;
    }
    const ty = colTypes[c]!;
    const w = widths[c]!;
    if (w === null) {
      regions[c] = varRegion(ty, n, valBytes[c]!);
      continue;
    }
    // The plain form: kind 0, the null bitmap, the dense slots (a NULL's zero-filled).
    const plain = new Uint8Array(1 + bm + n * w);
    let o = 1 + bm;
    for (let i = 0; i < n; i++) {
      const v = rows[i]![c]!;
      if (v.kind === "null") plain[1 + (i >> 3)] |= 0x80 >> (i % 8);
      else writeFixedBody(plain, o, ty, v);
      o += w;
    }
    regions[c] = fixedRegion(ty, w, n, plain);
  }
  return assembleLeaf(head, regions);
}

// encodeLeafKeys is the head of a leaf payload (format.md "Leaf node"): the flags byte, the fixed key
// length and the shared key prefix when the leaf has them, the key directory, and the stored keys.
function encodeLeafKeys(keyLen: number, keys: Uint8Array[]): Uint8Array {
  const n = keys.length;
  // A fixed-key tree's every key has the tree's length; the shared prefix is the longest one, stored
  // exactly when it saves bytes.
  const fixedKey = keyLen > 0;
  if (fixedKey) {
    for (let i = 0; i < n; i++) {
      if (keys[i]!.length !== keyLen) {
        throw engineError("data_corrupted", "a key's length is not its tree's fixed key length");
      }
    }
  }
  const kp = n >= 2 ? leafPrefixLen(n, keys[0]!, keys[n - 1]!) : 0;
  if (kp > 0) {
    const first = keys[0]!;
    for (let i = 0; i < n; i++) {
      const key = keys[i]!;
      let same = key.length >= kp;
      for (let b = 0; same && b < kp; b++) same = key[b] === first[b];
      if (!same) {
        throw engineError("data_corrupted", "a leaf key does not share its leaf's key prefix");
      }
    }
  }
  let storedKeyBytes = 0;
  for (let i = 0; i < n; i++) storedKeyBytes += keys[i]!.length - kp;
  const out = leafKeyBuffer(keyLen, n, kp, keys[0], storedKeyBytes);
  let o = out.length - storedKeyBytes;
  if (!fixedKey) {
    let dir = o - 2 * n;
    let off = 0;
    for (let i = 0; i < n; i++) {
      off += keys[i]!.length - kp;
      out[dir++] = off >>> 8;
      out[dir++] = off;
    }
  }
  for (let i = 0; i < n; i++) {
    // A byte loop: a stored key is often a byte or two, where a subarray and set cost far more.
    const key = keys[i]!;
    for (let b = kp; b < key.length; b++) out[o++] = key[b]!;
  }
  return out;
}

// The full and patch encoders share the flags, width and prefix. Each
// fills its own suffix blob and, for variable keys, the directory before it.
function leafKeyBuffer(
  keyLen: number,
  n: number,
  kp: number,
  first: Uint8Array | undefined,
  storedKeyBytes: number,
): Uint8Array {
  const fixedKey = keyLen > 0;
  const out = new Uint8Array(1 + (fixedKey ? 2 : 2 * n) + (kp > 0 ? 2 + kp : 0) + storedKeyBytes);
  let o = 0;
  const u16 = (x: number): void => {
    out[o] = (x >>> 8) & 0xff;
    out[o + 1] = x & 0xff;
    o += 2;
  };
  out[o++] = (fixedKey ? LEAF_FLAG_FIXED_KEY : 0) | (kp > 0 ? LEAF_FLAG_PREFIX : 0);
  if (fixedKey) u16(keyLen);
  if (kp > 0) {
    u16(kp);
    out.set(first!.subarray(0, kp), o);
  }
  return out;
}

// Only the two endpoints need full keys to determine the canonical prefix.
// Original slots can then contribute their stored suffixes directly. Exported
// for byte comparisons with the full encoder (leaf_keys.test.ts).
export function patchLeafKeys(
  payload: Uint8Array,
  d: PaxDirs,
  slots: number[],
  keys: Uint8Array[],
): Uint8Array | null {
  const n = slots.length;
  const keyLen = d.keyLen;
  const endpoint = (i: number) => (slots[i]! < 0 ? keys[i]! : paxKey(payload, d, slots[i]!));
  const first = n >= 2 ? endpoint(0) : EMPTY_BYTES;
  const kp = n >= 2 ? leafPrefixLen(n, first, endpoint(n - 1)) : 0;
  const prefix = d.prefix ?? EMPTY_BYTES;
  const old = prefix.length;
  // A private first key may supply the new prefix. All originals share
  // these bytes so they need checking only once.
  for (let b = 0; b < Math.min(kp, old); b++) {
    if (first[b] !== prefix[b]) {
      if (slots.some((slot) => slot >= 0)) return null;
      break;
    }
  }
  let size = 0;
  if (keyLen === 0) {
    for (let i = 0; i < n; i++) {
      const at = slots[i]!;
      const width = at < 0 ? keys[i]!.length : paxKeyLen(payload, d, at);
      if (width < kp) return null;
      size += width - kp;
    }
  } else {
    if (kp >= keyLen) return null;
    size = n * (keyLen - kp);
  }
  if (size > 0xffff) return null;
  const out = leafKeyBuffer(keyLen, n, kp, first, size);
  const blob = out.length - size;
  let o = blob;
  let dir = blob - 2 * n;
  const end = (off: number): void => {
    out[dir++] = off >>> 8;
    out[dir++] = off;
  };
  for (let i = 0; i < n; ) {
    const at = slots[i]!;
    if (at < 0) {
      const key = keys[i]!;
      if (keyLen > 0 && key.length !== keyLen) return null;
      for (let b = 0; b < kp; b++) if (key[b] !== first[b]) return null;
      for (let b = kp; b < key.length; b++) out[o++] = key[b]!;
    } else if (kp === old) {
      // One copy per surviving run, even when holes shift the suffixes.
      const lo = paxSuffixLo(payload, d, at);
      let j = i + 1;
      while (j < n && slots[j] === at + (j - i)) j++;
      const hi = paxSuffixHi(payload, d, slots[j - 1]!);
      if (keyLen === 0) {
        for (let k = i; k < j; k++) end(o - blob + paxSuffixHi(payload, d, slots[k]!) - lo);
      }
      out.set(payload.subarray(lo, hi), o);
      o += hi - lo;
      i = j;
      continue;
    } else {
      // Restore bytes dropped by a shorter prefix, or check and skip
      // bytes newly covered by a longer one.
      let lo = paxSuffixLo(payload, d, at);
      const hi = paxSuffixHi(payload, d, at);
      for (let b = kp; b < old; b++) out[o++] = prefix[b]!;
      for (let b = old; b < kp; b++) if (lo >= hi || payload[lo++] !== first[b]) return null;
      while (lo < hi) out[o++] = payload[lo++]!;
    }
    if (keyLen === 0) end(o - blob);
    i++;
  }
  return out;
}

// assembleLeaf joins a leaf payload: the head (encodeLeafKeys), the column directory (K+1 u16
// absolute offsets, the last the payload's end), and the column regions (empty for a column with no
// stored region).
function assembleLeaf(head: Uint8Array, regions: Uint8Array[]): Uint8Array {
  const k = regions.length;
  let total = head.length + 2 * (k + 1);
  for (const r of regions) total += r.length;
  // Every directory entry is a u16: a payload that cannot be a page's is refused here, before an
  // offset would wrap (the caller reports any payload over the page capacity the same way).
  if (total > 0xffff) {
    throw engineError(
      "feature_not_supported",
      "a record larger than the per-row limit is not supported",
    );
  }
  const out = new Uint8Array(total);
  out.set(head, 0);
  let o = head.length;
  let cur = head.length + 2 * (k + 1);
  for (let c = 0; c <= k; c++) {
    out[o] = (cur >>> 8) & 0xff;
    out[o + 1] = cur & 0xff;
    o += 2;
    if (c < k) cur += regions[c]!.length;
  }
  for (const r of regions) {
    out.set(r, o);
    o += r.length;
  }
  return out;
}

// fixedRegion is a fixed-width column's region of n values from its plain form (kind byte, null
// bitmap, n dense slots): the plain region, bits (kind 7, leaf_bits.ts; a bool column), base plus
// offsets (kind 1), or base plus offsets with up to 16 values stored whole (kind 6, leaf_pfor.ts),
// each exactly when the size rule says it is smaller (format.md "Leaf node"; kind 6 over kind 1 only
// when it saves more). The one place a fixed-width region's form is decided, for the full encoder,
// the patch encoder and the canonical-leaf check alike.
function fixedRegion(ty: ColType, w: number, n: number, plain: Uint8Array): Uint8Array {
  if (bitEligible(ty)) return bitsSaving(n) > 0 ? bitsRegion(n, plain) : plain;
  if (!forEligible(ty)) return plain;
  const bm = Math.ceil(n / 8);
  const slots = 1 + bm;
  // The present slots as unsigned integers held in two halves (a 64-bit slot does not fit a number):
  // hi is the bytes above the low four. Kept: the smallest and largest, and the kind 6 facts (an
  // 8-byte slot's bigint is built only when the facts may keep it).
  const hw = w > 4 ? w - 4 : 0;
  const lw = w - hw;
  const acc = new PforAcc(hw !== 0);
  let count = 0;
  let minHi = 0;
  let minLo = 0;
  let maxHi = 0;
  let maxLo = 0;
  for (let i = 0; i < n; i++) {
    if ((plain[1 + (i >> 3)]! & (0x80 >> (i % 8))) !== 0) continue;
    const at = slots + i * w;
    const lo = beUintN(plain, at + hw, lw);
    if (hw === 0) {
      acc.add(lo);
    } else {
      const hi = beUintN(plain, at, hw);
      const approx = hi * 0x1_0000_0000 + lo;
      if (acc.full && approx > acc.skipLoN && approx < acc.skipHiN) acc.np++;
      else acc.add((BigInt(hi) << 32n) | BigInt(lo));
      if (count === 0 || hi < minHi || (hi === minHi && lo < minLo)) {
        minHi = hi;
        minLo = lo;
      }
      if (count === 0 || hi > maxHi || (hi === maxHi && lo > maxLo)) {
        maxHi = hi;
        maxLo = lo;
      }
      count++;
      continue;
    }
    if (count === 0 || lo < minLo) minLo = lo;
    if (count === 0 || lo > maxLo) maxLo = lo;
    count++;
  }
  // The offset width of values spanning [a, b]: exact for every span a width can hold (below 2^32).
  const width = (aH: number, aL: number, bH: number, bL: number): number =>
    hw === 0 ? forWidthN(w, bL - aL) : forWidthN(w, (bH - aH) * 0x1_0000_0000 + (bL - aL));
  const bw = count === 0 ? forWidthN(w, 0) : width(minHi, minLo, maxHi, maxLo);
  const k1 = forSaving(n, w, bw);
  const plan = acc.plan(n, w);
  const x = plan === null ? 0 : n * w - plan.size;
  if (k1 <= 0 && x <= 0) return plain;
  if (plan !== null && x > k1) return pforRegion(w, n, plain, plan);
  // Base plus offsets: the bitmap, the smallest present slot (zero when no value is present), the
  // offset width, and each value's distance from the base (a NULL's is zero). An offset fits 4 bytes.
  const out = new Uint8Array(1 + bm + w + 1 + n * bw);
  out[0] = REGION_FOR;
  out.set(plain.subarray(1, 1 + bm), 1);
  let o = 1 + bm;
  if (hw !== 0) putBEUintN(out, o, hw, minHi);
  putBEUintN(out, o + hw, lw, minLo);
  o += w;
  out[o++] = bw;
  if (bw !== 0) {
    for (let i = 0; i < n; i++) {
      if ((plain[1 + (i >> 3)]! & (0x80 >> (i % 8))) === 0) {
        const at = slots + i * w;
        const hi = hw === 0 ? 0 : beUintN(plain, at, hw);
        const lo = beUintN(plain, at + hw, lw);
        putBEUintN(out, o, bw, (hi - minHi) * 0x1_0000_0000 + (lo - minLo));
      }
      o += bw;
    }
  }
  return out;
}

// pforRegion writes a kind 6 region of n values from the plain form under plan p (leaf_pfor.ts): the
// null bitmap, the base, the offset width, the exception count, the exceptions' rows and bodies, then
// each other present value's offset from the base (an exception's and a NULL's are zero).
function pforRegion(w: number, n: number, plain: Uint8Array, p: PforPlan): Uint8Array {
  const bm = Math.ceil(n / 8);
  const slots = 1 + bm;
  const hw = w > 4 ? w - 4 : 0;
  const lw = w - hw;
  const bw = p.bw;
  const r = bw === 0 ? 0 : 2 ** (8 * bw) - 1;
  const baseHi = hw === 0 ? 0 : Number((p.base as bigint) >> 32n);
  const baseLo = hw === 0 ? (p.base as number) : Number((p.base as bigint) & 0xffff_ffffn);
  const e = p.e;
  const out = new Uint8Array(1 + bm + (e + 1) * (w + 2) + n * bw);
  out[0] = REGION_PFOR;
  out.set(plain.subarray(1, slots), 1);
  let o = slots;
  if (hw !== 0) putBEUintN(out, o, hw, baseHi);
  putBEUintN(out, o + hw, lw, baseLo);
  o += w;
  out[o++] = bw;
  out[o++] = e;
  let rows = o;
  let bodies = o + 2 * e;
  const offs = o + e * (w + 2);
  let k = 0;
  for (let i = 0; i < n; i++) {
    if ((plain[1 + (i >> 3)]! & (0x80 >> (i % 8))) !== 0) continue;
    const at = slots + i * w;
    // The distance from the base: exact while it is below 2^53, and on the right side of 0 and of r
    // whatever its size (one rounding of an exact sum).
    const d =
      (hw === 0 ? 0 : (beUintN(plain, at, hw) - baseHi) * 0x1_0000_0000) +
      (beUintN(plain, at + hw, lw) - baseLo);
    if (d < 0 || d > r) {
      if (++k > e) break;
      out[rows++] = i >> 8;
      out[rows++] = i & 0xff;
      out.set(plain.subarray(at, at + w), bodies);
      bodies += w;
    } else if (bw !== 0) {
      putBEUintN(out, offs + i * bw, bw, d);
    }
  }
  if (k !== e) throw new Error("BUG: a kind 6 plan's exception count differs from the encoded one");
  pforStats.regions++;
  pforStats.exceptions += e;
  return out;
}

// Validate a private or newly encoded array by the same rules in both writers.
function addArraySpan(a: ItemAcc, span: Uint8Array, w: number): boolean {
  if (span.length === 0) return true;
  if (span[0] !== 0x00) return false;
  const at = arrElems(span, 1, span.length, w);
  if (at < 0) return false;
  if (at === 0) a.empties++;
  else {
    a.arrays++;
    a.elems += (span.length - at) / w;
    forRangeAddElems(a.r, span, at, span.length, w);
  }
  return true;
}

// Emit an inline span at the region's base and bit width. Subtract as
// unsigned halves, including a carry across an eight-byte body's low word.
function putArraySpan(
  writer: ArrayBitWriter,
  span: Uint8Array,
  w: number,
  bits: number,
  baseHi: number,
  baseLo: number,
): void {
  const high = Math.max(0, w - 4);
  for (let p = 11; p < span.length; p += w) {
    const low = beUintN(span, p + high, w - high) - baseLo;
    if (bits > 32) writer.put(beUintN(span, p, high) - baseHi - Number(low < 0), bits - 32);
    writer.put(low >>> 0, Math.min(bits, 32));
  }
}

// varRegion is a variable-width column's region of n values: vb[i] is value i's tagged span (empty
// for NULL). A text / bytea / json column is written as a dictionary (kind 2) and an integer-array
// column as packed arrays (kind 4), each exactly when that is smaller; otherwise the region is plain
// (kind 0: the value directory and the spans). The one region encoder of both the full leaf encoder
// and the patch encoder (patchLeaf): the form depends only on the spans.
function varRegion(ty: ColType, n: number, vb: Uint8Array[]): Uint8Array {
  let bodies = 0;
  for (let i = 0; i < n; i++) bodies += vb[i]!.length;
  const plainLen = 1 + 2 * n + bodies;
  if (stringPayload(ty)) {
    // A dictionary: entries in order of first use. Two values share an entry only when both are
    // NULL or both are inline-plain with equal content.
    const entries: Uint8Array[] = [];
    const codes = new Uint8Array(n);
    const index = new Map<string, number>();
    let nullAt = -1;
    let dup = 0;
    for (let i = 0; i < n && entries.length <= 256; i++) {
      const span = vb[i]!;
      let at = -1;
      let key: string | null = null;
      if (span.length === 0) at = nullAt;
      else if (span[0] === TAG_INLINE_BARE) {
        key = binaryString(span);
        at = index.get(key) ?? -1;
        if (at >= 0) dup += span.length;
      }
      if (at < 0) {
        at = entries.length;
        entries.push(span);
        if (span.length === 0) nullAt = at;
        else if (key !== null) index.set(key, at);
      }
      codes[i] = at;
    }
    const saved = entries.length <= 256 ? dictSaving(n, entries.length, dup) : 0;
    if (saved > 0) {
      // The entry count, the entries' end offsets and bytes, then the N one-byte codes.
      const out = new Uint8Array(plainLen - saved);
      let o = 0;
      out[o++] = REGION_DICT;
      out[o++] = (entries.length >>> 8) & 0xff;
      out[o++] = entries.length & 0xff;
      let off = 0;
      for (const e of entries) {
        off += e.length;
        out[o++] = (off >>> 8) & 0xff;
        out[o++] = off & 0xff;
      }
      for (const e of entries) {
        out.set(e, o);
        o += e.length;
      }
      out.set(codes, o);
      o += n;
      if (o !== out.length)
        throw new Error("BUG: a dictionary region's size disagrees with its saving");
      return out;
    }
  } else {
    const aw = arrElemWidth(ty);
    if (aw !== 0) {
      // Packed integer arrays: every value NULL, the empty array, or a one-dimensional inline-plain
      // array with lower bound 1, no NULL element and at most 254 elements.
      const a = newItemAcc(true);
      for (let i = 0; i < n && !a.bad; i++) a.bad = !addArraySpan(a, vb[i]!, aw);
      const bits = forRangeBits(a.r, aw);
      const saved = a.bad ? 0 : arrSaving(n, aw, a.empties, a.arrays, a.elems, bits);
      if (saved > 0) {
        const out = new Uint8Array(plainLen - saved);
        let o = 0;
        out[o++] = REGION_ARR;
        for (let i = 0; i < n; i++) {
          const span = vb[i]!;
          // 255 = NULL, 0 = the empty array (a 3-byte span), else the element count.
          out[o++] = span.length === 0 ? 255 : span.length === 3 ? 0 : (span.length - 11) / aw;
        }
        // The base is the smallest element body, which is already the unsigned image.
        if (aw <= 4) putBEUintN(out, o, aw, a.r.nlo);
        else putBEUint(out, o, aw, a.r.lo);
        o += aw;
        out[o++] = bits;
        if (bits > 0) {
          const high = Math.max(0, aw - 4);
          const baseLo = beUintN(out, n + 1 + high, aw - high);
          const baseHi = bits > 32 ? beUintN(out, n + 1, high) : 0;
          const writer = new ArrayBitWriter(out, o);
          for (let i = 0; i < n; i++) {
            putArraySpan(writer, vb[i]!, aw, bits, baseHi, baseLo);
          }
          o = writer.finish();
        }
        if (o !== out.length)
          throw new Error("BUG: a packed-array region's size disagrees with its saving");
        return out;
      }
    }
  }
  const out = new Uint8Array(plainLen);
  let o = 1; // kind 0
  let voff = 0;
  for (let i = 0; i < n; i++) {
    voff += vb[i]!.length;
    out[o++] = (voff >>> 8) & 0xff;
    out[o++] = voff & 0xff;
  }
  for (let i = 0; i < n; i++) {
    out.set(vb[i]!, o);
    o += vb[i]!.length;
  }
  return out;
}

// Patch kind 4 directly from surviving runs and the private inline spans.
// Also used by the byte-equivalence test.
export function compactPackedArrays(
  payload: Uint8Array,
  r: ArrRegion,
  lazy: number[],
  privateSpan?: (i: number) => Uint8Array,
): Uint8Array | null {
  const a = newItemAcc(true);
  const original = paxArrN(r);
  const n = lazy.length;
  const w = r.w;
  // Determine all private extrema before using any witness for the
  // original slots. Cache at most one page of expanded private spans.
  const edits: Uint8Array[] = [];
  let bytes = 0;
  for (let i = 0; i < n; i++) {
    if (lazy[i]! >= 0) continue;
    if (!privateSpan) return null;
    const span = privateSpan(i);
    bytes += span.length;
    if (bytes > MAX_PAGE_SIZE || !addArraySpan(a, span, w)) return null;
    edits.push(span);
  }
  const runs: ArrayRun[] = [];
  if (!arrAccPacked(a, payload, r, original, lazy, runs)) return null;
  const bits = forRangeBits(a.r, w);
  if (!arrSaving(n, w, a.empties, a.arrays, a.elems, bits)) return null;
  const start = 1 + n + w + 1;
  const out = new Uint8Array(start + Math.ceil((a.elems * bits) / 8));
  out[0] = REGION_ARR;
  const base = w <= 4 ? BigInt(a.r.nlo) : a.r.lo;
  putBEUint(out, 1 + n, w, base);
  out[start - 1] = bits;
  const delta = base - beUint(payload, r.counts + original, w);
  const copy = delta === 0n && bits === r.bits;
  const narrow = r.bits <= 32 && bits <= 32;
  const narrowDelta = narrow ? Number(delta) : 0;
  const high = Math.max(0, w - 4);
  const baseLo = beUintN(out, n + 1 + high, w - high);
  const baseHi = bits > 32 ? beUintN(out, n + 1, high) : 0;
  const writer = new ArrayBitWriter(out, start);
  let run = 0;
  let edit = 0;
  for (let i = 0; i < n; ) {
    const at = lazy[i]!;
    if (at < 0) {
      const span = edits[edit++]!;
      out[1 + i++] = span.length === 0 ? 255 : span.length === 3 ? 0 : (span.length - 11) / w;
      if (bits > 0) putArraySpan(writer, span, w, bits, baseHi, baseLo);
      continue;
    }
    const { end, elems, bit: first } = runs[run++]!;
    const lo = r.counts + at;
    out.set(payload.subarray(lo, lo + end - i), 1 + i);
    i = end;
    if (bits === 0) continue;
    let bit = first;
    if (copy) {
      writer.copy(payload, bit, elems * bits);
    } else if (narrow) {
      for (let j = 0; j < elems; j++, bit += r.bits) {
        writer.put(getBitsN(payload, bit, r.bits) - narrowDelta, bits);
      }
    } else {
      for (let j = 0; j < elems; j++, bit += r.bits) {
        const v = getBits(payload, bit, r.bits) - delta;
        if (bits > 32) writer.put(Number(v >> 32n), bits - 32);
        writer.put(Number(v & 0xffff_ffffn), Math.min(bits, 32));
      }
    }
  }
  if (writer.finish() !== out.length)
    throw new Error("BUG: compacted array region has the wrong size");
  return out;
}

const EMPTY_BYTES = new Uint8Array(0);

// leafPatchCheck makes the commit encode a patched lazy leaf both ways and compare the bytes (tests).
let leafPatchCheck = false;

// setLeafPatchCheck turns the patch-encoder cross-check on or off (tests only).
export function setLeafPatchCheck(on: boolean): void {
  leafPatchCheck = on;
}

// encodeLazyLeaf is a dirty lazy leaf's payload (pmap.ts PNode.lazyBase): patched from its page when
// it can be, else the full encoder's over its rows. Synchronous and free of side effects on the node,
// like encodeLeafPax, so a serialization pass that is undone and repeated encodes it again.
function encodeLazyLeaf(
  n: PNode,
  colTypes: ColType[],
  keyLen: number,
  seal: Sealer,
  take: () => number,
  ovf: OverflowPageOut[],
  src: ChainSource,
  memo: CompressMemo | null,
): Uint8Array {
  const patch = patchLeaf(n, colTypes, keyLen, seal, src);
  if (patch !== null && !leafPatchCheck) return patch;
  // A patched leaf's records are all inline, so encoding it again takes no page and keeps no chain.
  const full = encodeLeafPax(
    colTypes,
    keyLen,
    keyViews(n),
    decodedRows(n),
    seal,
    take,
    ovf,
    src,
    memo,
  );
  if (patch !== null) {
    let at = 0;
    while (at < patch.length && at < full.length && patch[at] === full[at]) at++;
    if (patch.length !== full.length || at < full.length) {
      throw new Error(
        `BUG: a patched leaf of ${nodeLen(n)} records differs from the full encoder's (${patch.length} and ${full.length} bytes) at byte ${at}`,
      );
    }
  }
  return full;
}

// patchTake is the page allocator of a patched leaf: an all-inline record writes no overflow chain.
function patchTake(): number {
  throw new Error("BUG: a patched leaf allocated an overflow page");
}

// patchLeaf encodes a lazy leaf from its page, or returns null when the full encoder must run.
//
// It applies when every record of the page and every row written since is stored all-inline (so no
// overflow chain is kept, shared or written, and no disposition plan is consulted) and the column
// codecs and key length are the page's. A row still on the page then contributes its stored spans
// and slots, undecoded, and a row written since its newly encoded values. While the leaf's keys are
// the page's (rows were only replaced) the key section is the page's and a column no replacement
// changed keeps the page's region; otherwise the key section and every region are built again.
//
// This is the full encoder's output because that encoder, given a page's own rows, writes the page
// again: an inline value read from a page is written from its stored bytes, and a region's form
// depends only on its values (fixedRegion, varRegion or the equivalent packed-array compaction).
// A copied region rests on the assumption stated at TableLeafSizer's lazy facts: a jed writer
// stores a region compactly exactly when the size rule says that is smaller, so the page's region
// is the one the rule gives its values. A page that breaks it (only a hand-corrupted, re-sealed
// page) is copied as it is.
function patchLeaf(
  n: PNode,
  colTypes: ColType[],
  keyLen: number,
  seal: Sealer,
  src: ChainSource,
): Uint8Array | null {
  const p = n.lazyBase!;
  const lazy = n.lazy!;
  const rows = nodeLen(n);
  const same = n.sameRows === true;
  if (
    !n.patchOK ||
    (same && rows !== p.n) ||
    !sameLeafShape(p.colTypes, colTypes) ||
    !p.inlineOnly()
  ) {
    return null;
  }
  const payload = p.payload;
  const d = p.dirs as PaxDirs;
  if (d.keyLen !== keyLen) return null;
  const k = colTypes.length;
  const inlinePlan = inlinePlanArrays(k);
  const plan: RecordPlan = {
    disp: inlinePlan.disp,
    comp: inlinePlan.comp,
    compLen: inlinePlan.zeros,
    size: 0,
    compressUnits: 0,
    external: 0,
    payloadLen: inlinePlan.zeros,
  };
  const regions = new Array<Uint8Array>(k);
  const bm = Math.ceil(rows / 8);
  const sp: Span = { buf: payload, start: 0, end: 0 };
  for (let c = 0; c < k; c++) {
    const ty = colTypes[c]!;
    const r = d.regions[c]!;
    const w = fixedValueWidth(ty);
    if (isElided(ty)) {
      // Not stored. A replaced row's value must still be the one its key gives.
      const at = (ty.kind === "scalar" ? ty.keyAt! : 1) - 1;
      const slot = FIXED_SCRATCH;
      for (let i = 0; i < rows; i++) {
        if (lazy[i]! >= 0) continue;
        const v = n.vals[i]![c]!;
        const key = n.keys[i]!;
        if (v.kind === "null" || at + w! > key.length) return null; // the full encoder reports it
        writeFixedBody(slot, 0, ty, v);
        for (let b = 0; b < w!; b++) if (slot[b] !== key[at + b]) return null;
      }
      regions[c] = EMPTY_BYTES;
      continue;
    }
    if (same && !n.colDirty![c]) {
      // No replacement changed the column: the page's region, as it is.
      const at = d.colDir + 2 * c;
      regions[c] = payload.subarray(
        (payload[at]! << 8) | payload[at + 1]!,
        (payload[at + 2]! << 8) | payload[at + 3]!,
      );
      continue;
    }
    if (w !== null) {
      const fr = r as FixedRegion;
      const span: Span = { buf: payload, start: 0, end: 0 };
      const plain = new Uint8Array(1 + bm + rows * w);
      let o = 1 + bm;
      for (let i = 0; i < rows; i++) {
        const at = lazy[i]!;
        if (at >= 0) {
          // Still the page's record: its slot, or its NULL.
          if ((payload[fr.bitmap + (at >> 3)]! & (0x80 >> (at % 8))) !== 0) {
            plain[1 + (i >> 3)] |= 0x80 >> (i % 8);
          } else {
            paxFixedSpan(payload, d, fr, at, span, FIXED_SPAN_SCRATCH);
            plain.set(span.buf.subarray(span.start, span.end), o);
          }
        } else {
          const v = n.vals[i]![c]!;
          if (v.kind === "null") plain[1 + (i >> 3)] |= 0x80 >> (i % 8);
          else writeFixedBody(plain, o, ty, v);
        }
        o += w;
      }
      regions[c] = fixedRegion(ty, w, rows, plain);
      continue;
    }
    const privateSpan = (i: number): Uint8Array => {
      const v = n.vals[i]![c]!;
      return v.kind === "null"
        ? EMPTY_BYTES
        : encodeDisposedValue(ty, v, plan, c, seal, patchTake, NO_OVERFLOW, src);
    };
    if (r.kind === "arr") {
      const packed = compactPackedArrays(payload, r, lazy, privateSpan);
      if (packed !== null) {
        regions[c] = packed;
        continue;
      }
    }
    const vb = new Array<Uint8Array>(rows);
    for (let i = 0; i < rows; i++) {
      const at = lazy[i]!;
      if (at >= 0) {
        // Still the page's record: its stored span.
        if (paxIsNull(payload, d, c, at)) {
          vb[i] = EMPTY_BYTES;
        } else {
          paxSpan(payload, d, c, at, sp);
          if (sp.end > sp.buf.length) return null;
          vb[i] = sp.buf.subarray(sp.start, sp.end);
        }
        continue;
      }
      vb[i] = privateSpan(i);
    }
    regions[c] = varRegion(ty, rows, vb);
  }
  let head: Uint8Array | null;
  if (same) {
    head = payload.subarray(0, d.colDir);
  } else {
    try {
      head = patchLeafKeys(payload, d, lazy, n.keys);
      if (head === null) return null;
    } catch {
      return null; // the full encoder reports it
    }
  }
  return assembleLeaf(head, regions);
}

// NO_OVERFLOW is the overflow-page list of a patched leaf, which writes none.
const NO_OVERFLOW: OverflowPageOut[] = [];

// writeFixedBody writes a present fixed-width value's slot — encodeValue minus its 0x00 presence tag —
// into out at off. The integer-coded types encode in place; the rest copy their encoding.
function writeFixedBody(out: Uint8Array, off: number, ty: ColType, v: Value): void {
  if (ty.kind === "scalar") {
    if (ty.fixedDec !== undefined) return writeFixedDecimal(out, off, ty.fixedDec, v);
    if (v.kind === "int") return encodeIntInto(out, off, ty.scalar, v.int);
    // An integer-class host value's slot is its carrier integer's (host-types.md §8).
    if (v.kind === "host" && v.int !== undefined) return encodeIntInto(out, off, ty.scalar, v.int);
    if (v.kind === "date") return encodeIntInto(out, off, ty.scalar, v.days);
    if (v.kind === "timestamp" || v.kind === "timestamptz" || v.kind === "time")
      return encodeIntInto(out, off, ty.scalar, v.micros);
  }
  out.set(encodeValue(ty, v).subarray(1), off);
}

// writeOverflowChain writes payload across a chain of overflow pages (C − tag byte slabs, in order),
// allocating each page via `take` in chain order and linking it with nextPage (0 terminates), then
// builds and seals the pages last first so each binds its successor (encrypted.md §7), appending
// them to ovf. Returns the pointer to the first page for the record. payload is always non-empty
// (only values larger than the pointer spill — planDispositions).
function writeOverflowChain(
  payload: Uint8Array,
  seal: Sealer,
  take: () => number,
  ovf: OverflowPageOut[],
): { page: number; tag: Uint8Array } {
  const slab = capChain(seal.cap);
  const n = Math.ceil(payload.length / slab);
  const indices: number[] = [];
  for (let i = 0; i < n; i++) indices.push(take());
  let next = 0;
  let nextTag = NO_TAG;
  for (let j = n - 1; j >= 0; j--) {
    const lo = j * slab;
    const hi = Math.min(lo + slab, payload.length);
    const { bytes, tag } = seal.page(
      indices[j]!,
      PAGE_OVERFLOW,
      0,
      hi - lo,
      next,
      nextTag,
      payload.subarray(lo, hi),
    );
    ovf.push({ index: indices[j]!, bytes });
    next = indices[j]!;
    nextTag = tag;
  }
  return { page: next, tag: nextTag };
}

function statisticsDistributionEligible(type: Type): boolean {
  if (type.kind === "composite" || type.kind === "record" || type.kind === "array") return false;
  return (
    type.kind === "range" ||
    // An enum keys its facts by sort key (statistics.md §4.1, enum.md §6).
    type.kind === "enum" ||
    // A host type's facts are its bodies' bytea facts (host-types.md §8), except a built-in with no
    // scalar member whose inline values have no equality (json, builtin-registration.md §3.6 item
    // 5), which has no key, as its scalar had none, and the jsonb class, which has an equality and
    // no distribution form yet — kept by name of the class (layout-classes.md §13.7 7j item 3).
    (type.kind === "host" &&
      !(type.entry?.inline && !type.entry.comparable) &&
      !layoutInClass(type.layout, "jsonb")) ||
    // Not a scalar without an equality (json, jsonpath: layout-classes.md §13.3 item 4).
    (type.kind === "scalar" && hasEquality(type.scalar))
  );
}

// viewEntryBytes serializes a view catalog entry's BODY (after its entry_kind = 5 byte) — format.md
// *View entry*: the name; the output columns, each its name, a flags byte (bit0 has_default, v48),
// and the default's text when set; the definition (u32 length); the dependency list (in (name, kind)
// byte order, each table's columns in name byte order); the check option; and the view flags byte
// (v48: bit0 security_barrier, bit1 security_invoker; v63: bit2 materialized, bit3 populated).
export function viewEntryBytes(v: ViewDef): Uint8Array {
  const w = new ByteWriter();
  wstr(w, v.name);
  w.u16(v.columns.length);
  v.columns.forEach((c, i) => {
    wstr(w, c);
    const d = v.defaults[i] ?? null;
    if (d === null) {
      w.u8(0);
    } else {
      w.u8(1);
      const text = UTF8.encode(d.exprText);
      w.u32(text.length);
      w.bytes(text);
    }
  });
  const def = UTF8.encode(v.definition);
  w.u32(def.length);
  w.bytes(def);
  w.u16(v.deps.length);
  for (const d of v.deps) {
    w.u8(viewDepKindCode(d.kind));
    wstr(w, d.name);
    w.u16(d.columns.length);
    for (const c of d.columns) wstr(w, c);
  }
  w.u8(v.checkOption === null ? 0 : v.checkOption === "local" ? 1 : 2);
  w.u8(
    (v.securityBarrier ? 1 : 0) |
      (v.securityInvoker ? 2 : 0) |
      (v.materialized ? 4 : 0) |
      (v.populated ? 8 : 0),
  );
  return w.toBytes();
}

// viewDepKindCode is a view dependency's dep_kind byte (format.md *View entry*).
export function viewDepKindCode(kind: ViewDepKind): number {
  switch (kind) {
    case "table":
      return 0;
    case "view":
      return 1;
    case "sequence":
      return 2;
    default:
      return 3;
  }
}

// readLongString reads a u32-length-prefixed UTF-8 string (a view definition or column default).
function readLongString(buf: Uint8Array, cur: Cursor, what: string): string {
  const len = readU32(buf, cur);
  if (len > buf.length - cur.pos) throw engineError("data_corrupted", `truncated ${what}`);
  let text: string;
  try {
    text = UTF8_DECODE.decode(buf.subarray(cur.pos, cur.pos + len));
  } catch {
    throw engineError("data_corrupted", `${what} is not UTF-8`);
  }
  cur.pos += len;
  return text;
}

// decodeViewEntry decodes a view catalog entry's body (inverse of viewEntryBytes); the caller has
// consumed the entry_kind byte. The definition is parsed (kept unparsed if it does not parse as a
// subquery_expr) but never planned (views.md §3).
function decodeViewEntry(buf: Uint8Array, cur: Cursor): ViewDef {
  const name = readString(buf, cur);
  const colCount = readU16(buf, cur);
  const columns: string[] = [];
  const defaults: (DefaultExpr | null)[] = [];
  for (let i = 0; i < colCount; i++) {
    columns.push(readString(buf, cur));
    const flags = readU8(buf, cur);
    if (flags === 0) {
      defaults.push(null);
    } else if (flags === 1) {
      const exprText = readLongString(buf, cur, "view column default");
      defaults.push({ exprText, ...parseStoredExpression(exprText) });
    } else {
      throw engineError("data_corrupted", "unknown view column flags");
    }
  }
  const definition = readLongString(buf, cur, "view definition");
  const depCount = readU16(buf, cur);
  const deps: ViewDep[] = [];
  for (let i = 0; i < depCount; i++) {
    const code = readU8(buf, cur);
    const kinds: ViewDepKind[] = ["table", "view", "sequence", "type"];
    const kind = kinds[code];
    if (kind === undefined) {
      throw engineError("data_corrupted", "unknown view dependency kind");
    }
    const depName = readString(buf, cur);
    const n = readU16(buf, cur);
    if (kind !== "table" && n !== 0) {
      throw engineError("data_corrupted", "a non-table view dependency lists columns");
    }
    const cols: string[] = [];
    for (let k = 0; k < n; k++) cols.push(readString(buf, cur));
    deps.push({ kind, name: depName, columns: cols });
  }
  const optionCode = readU8(buf, cur);
  let checkOption: CheckOption | null;
  if (optionCode === 0) checkOption = null;
  else if (optionCode === 1) checkOption = "local";
  else if (optionCode === 2) checkOption = "cascaded";
  else throw engineError("data_corrupted", "unknown view check option");
  const viewFlags = readU8(buf, cur);
  if ((viewFlags & ~0b1111) !== 0) throw engineError("data_corrupted", "unknown view flags");
  // A materialized view (v63, materialized-views.md §5): populated only with materialized, and no
  // view option, check option, or column default.
  const materialized = (viewFlags & 4) !== 0;
  if ((viewFlags & 8) !== 0 && !materialized) {
    throw engineError("data_corrupted", "a populated view that is not materialized");
  }
  if (
    materialized &&
    ((viewFlags & 3) !== 0 || checkOption !== null || defaults.some((d) => d !== null))
  ) {
    throw engineError("data_corrupted", "a materialized view with a view option or default");
  }
  // A definition this binary cannot parse — typically newer syntax — is kept, unparsed, rather than
  // failing the load (spec/design/unparsable-definitions.md): every use of the view is XX003.
  let parsed: { body: QueryExpr | null; depth: number };
  try {
    parsed = parseViewDefinition(definition);
  } catch {
    parsed = { body: null, depth: 0 };
  }
  return {
    name,
    columns,
    definition,
    deps,
    body: parsed.body,
    depth: parsed.depth,
    checkOption,
    defaults,
    securityBarrier: (viewFlags & 1) !== 0,
    securityInvoker: (viewFlags & 2) !== 0,
    materialized,
    populated: (viewFlags & 8) !== 0,
  };
}

// checkMatviewTable checks the table half of a materialized view (format.md *A materialized view*,
// v63): it exists, its columns match the view's output names, it carries no constraint, key, or column
// flag other than a collation, and an unpopulated view's table holds no row. Any violation is XX001.
function checkMatviewTable(snap: Snapshot, v: ViewDef): void {
  const corrupt = (msg: string) => engineError("data_corrupted", msg);
  const table = snap.table(v.name);
  if (table === undefined) throw corrupt("a materialized view has no table");
  if (
    table.columns.length !== v.columns.length ||
    table.columns.some((c, i) => c.name !== v.columns[i])
  ) {
    throw corrupt("a materialized view's columns differ from its table's");
  }
  const flagged = table.columns.some(
    (c) =>
      c.primaryKey ||
      c.notNull ||
      c.default !== null ||
      c.defaultExpr !== null ||
      c.identity !== null ||
      (c.generated ?? null) !== null ||
      c.generatedVirtual === true ||
      (c.domain ?? null) !== null,
  );
  if (
    flagged ||
    table.pk.length > 0 ||
    table.checks.length > 0 ||
    table.fks.length > 0 ||
    table.exclusions.length > 0
  ) {
    throw corrupt("a materialized view's table has a constraint");
  }
  const count = snap.store(v.name).count();
  if (!v.populated && count !== null && count !== 0n) {
    throw corrupt("an unpopulated materialized view holds rows");
  }
}

// compareViewDeps orders view dependencies by (name bytes, kind code) — the persisted order (§6).
export function compareViewDeps(a: ViewDep, b: ViewDep): number {
  const c = compareTextC(a.name, b.name);
  return c !== 0 ? c : viewDepKindCode(a.kind) - viewDepKindCode(b.kind);
}

// installViews validates the loaded views against the catalog and registers them (format.md *View
// entry*): each dependency names an existing table / view of its kind, each listed column exists in
// its table, the view-dependency graph is acyclic, output names are non-empty and unique, and no
// dependency or column repeats. Any violation is XX001.
function installViews(snap: Snapshot, views: ViewDef[]): void {
  const corrupt = (msg: string) => engineError("data_corrupted", msg);
  const names = new Set(views.map((v) => v.name));
  if (names.size !== views.length) throw corrupt("duplicate view name");
  for (const v of views) {
    if (v.columns.length === 0) throw corrupt("a view has no column");
    for (let i = 0; i < v.columns.length; i++) {
      const c = v.columns[i]!;
      if (c === "" || v.columns.slice(0, i).includes(c)) {
        throw corrupt("empty or duplicate view column name");
      }
    }
    if (
      (snap.table(v.name) !== undefined && !v.materialized) ||
      snap.sequence(v.name) !== undefined
    ) {
      throw corrupt("a view name collides with another relation");
    }
    if (v.materialized) checkMatviewTable(snap, v);
    for (let i = 0; i < v.deps.length; i++) {
      const d = v.deps[i]!;
      if (i > 0 && compareViewDeps(v.deps[i - 1]!, d) >= 0) {
        throw corrupt("view dependencies out of order or repeated");
      }
      if (d.kind === "table") {
        if (views.some((w) => w.materialized && w.name === d.name)) {
          throw corrupt("a view records a table dependency on a materialized view");
        }
        const table = snap.table(d.name);
        if (table === undefined) throw corrupt("a view depends on a missing table");
        for (let k = 0; k < d.columns.length; k++) {
          const c = d.columns[k]!;
          if (d.columns.slice(0, k).includes(c)) {
            throw corrupt("duplicate view dependency column");
          }
          if (!table.columns.some((col) => col.name === c)) {
            throw corrupt("a view depends on a missing column");
          }
        }
      } else if (d.kind === "view") {
        if (!names.has(d.name)) throw corrupt("a view depends on a missing view");
      } else if (d.kind === "sequence") {
        if (snap.sequence(d.name) === undefined) {
          throw corrupt("a view depends on a missing sequence");
        }
      } else if (!snap.typeNameTaken(d.name)) {
        throw corrupt("a view depends on a missing type");
      }
    }
  }
  // Acyclicity: repeatedly settle a view whose view dependencies are all settled.
  const settled = new Set<string>();
  while (settled.size < views.length) {
    const before = settled.size;
    for (const v of views) {
      if (settled.has(v.name)) continue;
      if (v.deps.filter((d) => d.kind === "view").every((d) => settled.has(d.name))) {
        settled.add(v.name);
      }
    }
    if (settled.size === before) throw corrupt("a cycle through view dependencies");
  }
  for (const v of views) snap.putView(v);
}

// statisticsColumnEntries is one column's statistics entries in the chain layout (kind 4, stats_kind,
// table, column, an item's ordinal, then the fields): its summary, then its MCV, histogram and term
// items. The catalog tree's key carries the leading fields (catalog_tree.ts catStatsKey).
export function statisticsColumnEntries(
  snap: Snapshot,
  tableKey: string,
  column: number,
  statistics: ColumnStatistics,
): Uint8Array[] {
  const entries: Uint8Array[] = [];
  const table = snap.tables.get(tableKey)!;
  const summary = new ByteWriter();
  summary.u8(4);
  summary.u8(0);
  wstr(summary, table.name);
  summary.u16(column);
  summary.u8(
    (statistics.stale ? 1 : 0) |
      (statistics.distinctCount !== null ? 2 : 0) |
      (statistics.terms !== null ? 4 : 0),
  );
  summary.i64(statistics.analyzedRows);
  summary.i64(statistics.nullCount);
  summary.i64(statistics.widthSum);
  summary.i64(statistics.distinctCount ?? 0n);
  summary.u32(statistics.sampleRows);
  summary.u32(statistics.sampleNonNullRows);
  summary.u16(statistics.mcv.length);
  summary.u16(statistics.histogram.length);
  if (statistics.terms !== null) {
    summary.i64(statistics.terms.occurrences);
    summary.i64(statistics.terms.untrackedRows);
    summary.u16(statistics.terms.entries.length);
  }
  entries.push(summary.toBytes());

  // A statistics value is a single-value context: the self-describing codec, never a leaf slot.
  const colType = singleValueColType(snap.stores.get(tableKey)!.columnTypes()[column]!);
  for (let ordinal = 0; ordinal < statistics.mcv.length; ordinal++) {
    const mcv = statistics.mcv[ordinal]!;
    const entry = new ByteWriter();
    entry.u8(4);
    entry.u8(1);
    wstr(entry, table.name);
    entry.u16(column);
    entry.u16(ordinal);
    entry.u32(mcv.frequency);
    const encoded = encodeValue(colType, mcv.value.value);
    entry.u16(encoded.length);
    entry.bytes(encoded);
    entries.push(entry.toBytes());
  }
  for (let ordinal = 0; ordinal < statistics.histogram.length; ordinal++) {
    const bound = statistics.histogram[ordinal]!;
    const entry = new ByteWriter();
    entry.u8(4);
    entry.u8(2);
    wstr(entry, table.name);
    entry.u16(column);
    entry.u16(ordinal);
    const encoded = encodeValue(colType, bound.value);
    entry.u16(encoded.length);
    entry.bytes(encoded);
    entries.push(entry.toBytes());
  }
  // v42 GIN term items (statistics.md §4.5/§7).
  const termEntries = statistics.terms?.entries ?? [];
  for (let ordinal = 0; ordinal < termEntries.length; ordinal++) {
    const [term, rows] = termEntries[ordinal]!;
    const entry = new ByteWriter();
    entry.u8(4);
    entry.u8(3);
    wstr(entry, table.name);
    entry.u16(column);
    entry.u16(ordinal);
    entry.i64(rows);
    entry.u16(term.length);
    entry.bytes(term);
    entries.push(entry.toBytes());
  }
  return entries;
}

function decodeStatisticsValue(
  buf: Uint8Array,
  cur: Cursor,
  snap: Snapshot,
  tableKey: string,
  column: number,
): StatisticsValue {
  const table = snap.tables.get(tableKey);
  if (table === undefined || column >= table.columns.length) {
    throw engineError("data_corrupted", "statistics reference an unknown table or column");
  }
  const colType = singleValueColType(snap.stores.get(tableKey)!.columnTypes()[column]!);
  const valueLength = readU16(buf, cur);
  if (valueLength === 0 || valueLength > STATISTICS_MAX_VALUE_BYTES) {
    throw engineError("data_corrupted", "invalid statistics value length");
  }
  const encoded = take(buf, cur, valueLength);
  const valueCursor = { pos: 0 };
  const value = readValue(colType, encoded, valueCursor, null, []);
  if (
    valueCursor.pos !== encoded.length ||
    compareBytes(encodeValue(colType, value), encoded) !== 0
  ) {
    throw engineError("data_corrupted", "noncanonical statistics value");
  }
  if (value.kind === "null") {
    throw engineError("data_corrupted", "statistics values may not be NULL");
  }
  const declared = table.columns[column]!;
  // A custom-key type without its host code (host-types.md §9) has no key at all: its values are
  // kept unkeyed and unchecked for order, as a skewed collation's are, so the database still opens.
  const collationSkewed =
    (declared.collation !== null && snap.collationSkew(declared.collation) !== undefined) ||
    typeCustomKeyUnavailable(declared.type);
  const coll =
    declared.collation === null ? null : (snap.resolveCollation(declared.collation) ?? null);
  let key: Uint8Array = new Uint8Array();
  if (!collationSkewed) {
    try {
      key = encodeTypedKey(declared.type, value, coll);
    } catch {
      throw engineError("data_corrupted", "invalid statistics comparison value");
    }
  }
  // A skewed collation's values were ordered by the file-pinned bundle. Their value bytes remain
  // canonical, but rebuilding comparison keys with the loaded bundle cannot validate the old order.
  // The estimator ignores these facts and upgradeCollations clears them.
  // The length-bounded encoded bytes already matched the canonical form.
  if (key.length > STATISTICS_MAX_VALUE_BYTES) {
    throw engineError("data_corrupted", "oversized persisted statistics value");
  }
  return { value, key };
}

function decodeStatisticsEntry(
  buf: Uint8Array,
  cur: Cursor,
  snap: Snapshot,
  expected: Map<string, readonly [number, number, number]>,
): void {
  const subkind = readU8(buf, cur);
  const tableKey = readString(buf, cur);
  const column = readU16(buf, cur);
  const table = snap.tables.get(tableKey);
  if (table === undefined)
    throw engineError("data_corrupted", "statistics reference an unknown table");
  if (column >= table.columns.length)
    throw engineError("data_corrupted", "statistics reference an unknown column");
  const declared = table.columns[column]!;
  // An unavailable custom-key column's values carry no key (decodeStatisticsValue): skip the
  // key-order checks as for a skewed collation.
  const collationSkewed =
    (declared.collation !== null && snap.collationSkew(declared.collation) !== undefined) ||
    typeCustomKeyUnavailable(declared.type);
  const groupKey = `${tableKey}\0${column}`;

  if (subkind === 0) {
    if (expected.has(groupKey)) throw engineError("data_corrupted", "duplicate statistics summary");
    const flags = readU8(buf, cur);
    const analyzedRows = readI64(buf, cur);
    const nullCount = readI64(buf, cur);
    const widthSum = readI64(buf, cur);
    const distinctRaw = readI64(buf, cur);
    const sampleRows = readU32(buf, cur);
    const sampleNonNullRows = readU32(buf, cur);
    const mcvCount = readU16(buf, cur);
    const histogramCount = readU16(buf, cur);
    const distribution = (flags & 2) !== 0;
    const termFlag = (flags & 4) !== 0;
    const termOccurrences = termFlag ? readI64(buf, cur) : 0n;
    const untrackedRows = termFlag ? readI64(buf, cur) : 0n;
    const termCount = termFlag ? readU16(buf, cur) : 0;
    if (
      (flags & ~7) !== 0 ||
      analyzedRows < 0n ||
      nullCount < 0n ||
      nullCount > analyzedRows ||
      widthSum < 0n ||
      BigInt(sampleRows) > analyzedRows ||
      sampleRows > STATISTICS_SAMPLE_ROWS ||
      sampleNonNullRows > sampleRows ||
      mcvCount > STATISTICS_MCV_ENTRIES ||
      histogramCount > STATISTICS_HISTOGRAM_BOUNDS ||
      (distribution && distinctRaw < 0n) ||
      (!distribution && distinctRaw !== 0n) ||
      (distribution && distinctRaw > analyzedRows - nullCount) ||
      (histogramCount !== 0 && histogramCount < 2) ||
      distribution !== statisticsDistributionEligible(table.columns[column]!.type) ||
      termFlag !== termEligible(snap.stores.get(tableKey)!.columnTypes()[column]!) ||
      termOccurrences < 0n ||
      untrackedRows < 0n ||
      untrackedRows > analyzedRows - nullCount ||
      termCount > STATISTICS_TERM_ENTRIES
    ) {
      throw engineError("data_corrupted", "invalid statistics summary");
    }
    const statistics: ColumnStatistics = {
      analyzedRows,
      stale: (flags & 1) !== 0,
      nullCount,
      widthSum,
      distinctCount: distribution ? distinctRaw : null,
      sampleRows,
      sampleNonNullRows,
      mcv: [],
      histogram: [],
      terms: termFlag ? { occurrences: termOccurrences, untrackedRows, entries: [] } : null,
    };
    snap.putColumnStatistics(tableKey, column, statistics);
    expected.set(groupKey, [mcvCount, histogramCount, termCount]);
    return;
  }

  const counts = expected.get(groupKey);
  if (counts === undefined) {
    throw engineError(
      "data_corrupted",
      subkind === 1
        ? "statistics MCV precedes its summary"
        : subkind === 3
          ? "statistics term precedes its summary"
          : "statistics histogram precedes its summary",
    );
  }
  const statistics = snap.columnStatistics(tableKey, column)!;
  if (subkind === 1) {
    const ordinal = readU16(buf, cur);
    const frequency = readU32(buf, cur);
    const value = decodeStatisticsValue(buf, cur, snap, tableKey, column);
    if (
      ordinal !== statistics.mcv.length ||
      ordinal >= counts[0] ||
      frequency === 0 ||
      frequency > statistics.sampleNonNullRows
    ) {
      throw engineError("data_corrupted", "invalid statistics MCV ordinal or frequency");
    }
    if (
      !collationSkewed &&
      statistics.mcv.some((existing) => compareBytes(existing.value.key, value.key) === 0)
    ) {
      throw engineError("data_corrupted", "duplicate statistics MCV value");
    }
    const previous = statistics.mcv.at(-1);
    if (
      !collationSkewed &&
      previous !== undefined &&
      (frequency > previous.frequency ||
        (frequency === previous.frequency && compareBytes(value.key, previous.value.key) < 0))
    ) {
      throw engineError("data_corrupted", "statistics MCV values are out of order");
    }
    statistics.mcv.push({ value, frequency });
    return;
  }
  if (subkind === 2) {
    const ordinal = readU16(buf, cur);
    const value = decodeStatisticsValue(buf, cur, snap, tableKey, column);
    if (ordinal !== statistics.histogram.length || ordinal >= counts[1]) {
      throw engineError("data_corrupted", "invalid statistics histogram ordinal");
    }
    const previous = statistics.histogram.at(-1);
    if (!collationSkewed && previous !== undefined && compareBytes(previous.key, value.key) > 0) {
      throw engineError("data_corrupted", "statistics histogram is out of order");
    }
    statistics.histogram.push(value);
    return;
  }
  if (subkind === 3) {
    const ordinal = readU16(buf, cur);
    const rows = readI64(buf, cur);
    const termLength = readU16(buf, cur);
    if (
      termLength === 0 ||
      termLength > STATISTICS_MAX_VALUE_BYTES ||
      termLength > buf.length - cur.pos
    ) {
      throw engineError("data_corrupted", "invalid statistics term length");
    }
    const term = take(buf, cur, termLength).slice();
    const nonnull = statistics.analyzedRows - statistics.nullCount;
    const terms = statistics.terms;
    if (terms === null) {
      throw engineError("data_corrupted", "statistics term under a term-ineligible summary");
    }
    if (ordinal !== terms.entries.length || ordinal >= counts[2] || rows < 1n || rows > nonnull) {
      throw engineError("data_corrupted", "invalid statistics term ordinal or row count");
    }
    if (terms.entries.some(([existing]) => compareBytes(existing, term) === 0)) {
      throw engineError("data_corrupted", "duplicate statistics term");
    }
    const previous = terms.entries.at(-1);
    if (
      previous !== undefined &&
      (rows > previous[1] || (rows === previous[1] && compareBytes(term, previous[0]) < 0))
    ) {
      throw engineError("data_corrupted", "statistics terms are out of order");
    }
    terms.entries.push([term, rows]);
    return;
  }
  throw engineError("data_corrupted", "unknown statistics entry subkind");
}

// checkTableRowCount rejects a row count that disagrees with its tree before a table state entry is
// written or trusted. The engine maintains the count exactly, so a disagreement here means the count restored from
// the catalog did not match the leaves it described: a corrupt or misdirected page (storage.md §7).
export function checkTableRowCount(rootDataPage: number, rowCount: bigint): void {
  if (rowCount < 0n || (rootDataPage === 0) !== (rowCount === 0n))
    throw engineError("data_corrupted", "table row count disagrees with its tree");
}

// TreeRef is a pointer to a tree's root page and, in an encrypted file, the tag the pointer binds
// (encrypted.md §2; NO_TAG otherwise and for page 0 — no tree).
export type TreeRef = { page: number; tag: Uint8Array };

const NO_TREE: TreeRef = { page: 0, tag: NO_TAG };

// tableEntryBytes builds one table's definition: its name (u16 length, then the bytes), then the body
// of its table definition entry (format.md *Table definition entry*), whose key carries the name. The
// table's roots and row count are not here: they are its table state entry's (catalog_tree.ts
// catStateBody). dir writes the type references (a collecting writer gathers the type directory).
export function tableEntryBytes(table: Table, dir: TypeDirWriter): Uint8Array {
  const w = new ByteWriter();
  const nameB = UTF8.encode(table.name);
  w.u16(nameB.length);
  w.bytes(nameB);
  w.u16(table.columns.length);
  for (const col of table.columns) {
    const cn = UTF8.encode(col.name);
    w.u16(cn.length);
    w.bytes(cn);
    if (col.domain != null) {
      pushDomainColumn(w, dir, col, col.domain);
      continue;
    }
    if (col.type.kind === "composite" || col.type.kind === "enum") {
      // A composite column (v9): type_code 14, then flags, then the type name in the typmod slot
      // (spec/fileformat/format.md). A composite DEFAULT is always an EXPRESSION default (v44,
      // flags bit3): its expr-text follows the type name. Bit2 (a constant default) is never set.
      // An enum column (v57) is the same with type_code 21 (spec/design/enum.md §4).
      w.u8(col.type.kind === "enum" ? 21 : 14);
      let cflags = col.notNull ? 0b10 : 0;
      if (col.defaultExpr !== null) cflags |= 0b1000;
      // bit7 is_generated (v55): the generation expression takes the expr-text slot.
      if (col.generated) cflags |= 0b1000_1000;
      w.u8(cflags);
      const tn = UTF8.encode(col.type.name);
      w.u16(tn.length);
      w.bytes(tn);
      pushExprText(w, col);
      pushGeneratedFlags(w, dir, col);
      continue;
    }
    if (col.type.kind === "array") {
      // An array column (v10): type_code 15, flags, then the element type descriptor
      // (spec/design/array.md §3). A DEFAULT is always an expression default (bit3, v92); bit2 is
      // never set.
      w.u8(15);
      let aflags = col.notNull ? 0b10 : 0;
      // bit6 has_collation (v36) — a text[] column with a non-C effective collation; the name
      // follows the element descriptor (spec/design/array.md §3).
      if (col.collation !== null) aflags |= 0b100_0000;
      if (col.defaultExpr !== null) aflags |= 0b1000;
      // bit7 is_generated + bit3 (v55): the generation expression text follows the element
      // descriptor, before the collation name. bit0 generated_virtual (v62).
      if (col.generated) {
        aflags |= 0b1000_1000;
        if (col.generatedVirtual === true) aflags |= 0b1;
      }
      w.u8(aflags);
      pushArrayElementType(w, dir, col.type.elem, {
        decimal: col.decimal,
        varcharLen: col.varcharLen,
        temporal: col.temporal,
      });
      pushExprText(w, col);
      pushGeneratedFlags(w, dir, col);
      if (col.collation !== null) {
        const cb = UTF8.encode(col.collation);
        w.u16(cb.length);
        w.bytes(cb);
      }
      continue;
    }
    if (col.type.kind === "range") {
      // A range column (v16): type_code 17, flags, then the element type descriptor — one scalar
      // code (spec/design/ranges.md §3). A DEFAULT is always an expression default (bit3, v92).
      w.u8(17);
      let rflags = col.notNull ? 0b10 : 0;
      if (col.defaultExpr !== null) rflags |= 0b1000;
      // bit7 is_generated + bit3 (v55): the generation expression text follows the element
      // descriptor. bit0 generated_virtual (v62).
      if (col.generated) {
        rflags |= 0b1000_1000;
        if (col.generatedVirtual === true) rflags |= 0b1;
      }
      w.u8(rflags);
      pushRangeElementType(w, dir, col.type.elem);
      pushExprText(w, col);
      pushGeneratedFlags(w, dir, col);
      continue;
    }
    // A scalar column (v74): code 26, flags, then the rest of its type reference — u16 directory
    // index ‖ i32 typmod (format.md *Type reference*) — for a preloaded and a host type alike.
    w.u8(TYPE_REF_SCALAR);
    // bit0 (primary_key through v4) is RETIRED in v5 — the pk ordinal list below is the
    // single authority; the bit is reserved, written 0 (spec/fileformat/format.md).
    let flags = 0;
    if (col.notNull) flags |= 0b10;
    if (col.default !== null) flags |= 0b100;
    // bit3 default_is_expr (v8) — mutually exclusive with bit2 (a column has at most one of a
    // constant or an expression default — spec/fileformat/format.md).
    if (col.defaultExpr !== null) flags |= 0b1000;
    // bit4 is_identity + bit5 identity_always (v15) — an IDENTITY column also carries not_null
    // (bit1) + the nextval expression default (bit3) — spec/design/sequences.md §13.
    if (col.identity !== null) {
      flags |= 0b1_0000;
      if (col.identity === "always") flags |= 0b10_0000;
    }
    // bit6 has_collation (v17) — a text column with a non-C effective collation
    // (spec/design/collation.md §5); the name is appended after the default.
    if (col.collation !== null) flags |= 0b100_0000;
    // bit7 is_generated (v55) — a generated column, always with bit3: its generation expression
    // takes the expr-text slot (spec/design/generated-columns.md §9). bit0 generated_virtual (v62) —
    // a virtual generated column, only with bit7.
    if (col.generated) {
      flags |= 0b1000_1000;
      if (col.generatedVirtual === true) flags |= 0b1;
    }
    w.u8(flags);
    dir.typeRefRest(w, col.type, {
      decimal: col.decimal,
      varcharLen: col.varcharLen,
      temporal: col.temporal,
    });
    // A column with a constant DEFAULT (flags bit2) appends its pre-evaluated default value via
    // the same value codec rows use — AFTER the type reference, presence-gated, so a column without
    // a default is byte-unchanged (format.md). A DEFAULT NULL is one 0x01. An EXPRESSION default
    // (flags bit3, v8) instead appends its expr-text (u16 length + UTF-8) there, the same token
    // rendering a CHECK uses — bit2/bit3 are exclusive.
    if (col.default !== null) {
      // A host column's default is in its use's class codec (host-types.md §8); any other column's
      // is its scalar's (composite columns carry no constant default — composite.md §12).
      w.bytes(
        col.type.kind === "host" && !typePreloaded(col.type)
          ? encodeScalar(hostLayoutCarrier(col.type.layout), col.default)
          : encodeScalar(typeScalar(col.type), col.default),
      );
    } else if (col.defaultExpr !== null || col.generated) {
      const et = UTF8.encode((col.defaultExpr ?? col.generated)!.exprText);
      w.u16(et.length);
      w.bytes(et);
    }
    pushGeneratedFlags(w, dir, col);
    // The effective collation name (v17, flags bit6) — last in the per-column entry, so a
    // non-collated column is byte-unchanged (spec/design/collation.md §5).
    if (col.collation !== null) {
      const cb = UTF8.encode(col.collation);
      w.u16(cb.length);
      w.bytes(cb);
    }
  }
  // The primary key (v5): count, then the member column ordinals in KEY order
  // (constraints.md §3 — the list persists an order independent of declaration order).
  w.u16(table.pk.length);
  for (const i of table.pk) w.u16(i);
  // CHECK constraints (v4): count, then (name, expression text) per check, in the
  // catalog's evaluation order — the text is written back VERBATIM, so the bytes are
  // stable across create → commit → load → commit (spec/fileformat/format.md
  // "Check-expression text").
  w.u16(table.checks.length);
  for (const check of table.checks) {
    const cn = UTF8.encode(check.name);
    w.u16(cn.length);
    w.bytes(cn);
    const ce = UTF8.encode(check.exprText);
    w.u16(ce.length);
    w.bytes(ce);
    // v35: check_flags (bit0 has_host_deps — extensibility.md §7.1.3), then the dependency list.
    const checkDeps = check.hostDeps ?? [];
    if (checkDeps.length > 0) {
      w.u8(1);
      writeHostDeps(w, dir, checkDeps);
    } else {
      w.u8(0);
    }
  }
  // Secondary indexes (v5): count, then per index the name, key-column ordinals
  // (index-key order, duplicates allowed), the v6 flags byte (bit0 unique —
  // spec/design/indexes.md §8), and its tree's root page — in the catalog's ascending
  // name byte order (spec/design/indexes.md §6).
  w.u16(table.indexes.length);
  for (let k = 0; k < table.indexes.length; k++) {
    const idx = table.indexes[k]!;
    const inm = UTF8.encode(idx.name);
    w.u16(inm.length);
    w.bytes(inm);
    w.u16(idx.keys.length);
    for (const k of idx.keys) {
      if (k.kind === "column") {
        // A column key: its ordinal (< col_count, so never 0xFFFF).
        w.u16(k.column);
      } else {
        // An expression key (v26): the 0xFFFF sentinel, then the canonical text (u16 len +
        // UTF-8) — spec/design/indexes.md §6, format.md.
        w.u16(0xffff);
        wstr(w, k.exprText);
      }
    }
    // index_flags: bit0 unique (v6), bit1 has_predicate (v27 — a partial index, indexes.md §9),
    // bit2 has_host_deps (v31 — a host-function index dependency, extensibility.md §8.1).
    const hostDeps = idx.hostDeps ?? [];
    const timezoneDeps = idx.timezoneDeps;
    const hasTimezoneDeps =
      timezoneDeps !== undefined && (timezoneDeps.dynamic || timezoneDeps.zones.length > 0);
    // bit4 has_key_options (v46 — ordered index keys, indexes.md §11): some element is not the
    // default ASC NULLS LAST.
    const orders = idx.orders ?? [];
    const opclassDeps = idx.opclassDeps ?? [];
    w.u8(
      (idx.unique ? 1 : 0) |
        (idx.predicate ? 2 : 0) |
        (hostDeps.length > 0 ? 4 : 0) |
        (hasTimezoneDeps ? 8 : 0) |
        (orders.length > 0 ? 16 : 0) |
        // bit5 is_constraint (v50 — the index backs a UNIQUE constraint, constraints.md §5.5).
        (idx.constraint === true ? 32 : 0) |
        // bit6 has_opclass_deps (v86 — a GiST index's host opclasses, builtin-registration.md §7
        // step 7c).
        (opclassDeps.length > 0 ? 64 : 0),
    );

    // v13: index_kind byte (0 = btree, 1 = GIN); v20: 2 = GiST (gist.md §8).
    w.u8(idx.kind === "gist" ? 2 : idx.kind === "gin" ? 1 : 0);
    // v90: one result descriptor per GiST expression, in key order.
    if (idx.kind === "gist") {
      for (const k of idx.keys) {
        if (k.kind === "column") continue;
        const ty = k.gistType!;
        if (ty.kind === "range") {
          w.u8(17);
          pushRangeElementType(w, dir, ty.elem);
        } else dir.typeRef(w, ty, NO_TYPMOD_PARTS);
      }
    }
    // v27: a partial index's predicate canonical text (u16 len + UTF-8).
    if (idx.predicate) wstr(w, idx.predicate.exprText);
    // v31: the host-function dependency list (extensibility.md §8.1), after the predicate — only when
    // bit2 is set. Already sorted by (name, arg-type codes) at CREATE INDEX (a stable order, §8).
    if (hostDeps.length > 0) writeHostDeps(w, dir, hostDeps);
    if (hasTimezoneDeps) {
      w.u8(timezoneDeps.dynamic ? 1 : 0);
      w.u16(timezoneDeps.zones.length);
      for (const dep of timezoneDeps.zones) {
        wstr(w, dep.name);
        wstr(w, dep.version);
        w.u32(dep.checksum);
      }
    }
    // v46: the per-element key options (bit0 desc, bit1 nulls_first — indexes.md §11), one byte per
    // key element after every other optional section — only when bit4 is set.
    for (const o of orders) w.u8(keyOrderToByte(o));
    // v86: a GiST index's host opclass dependencies (builtin-registration.md §7 step 7c), last —
    // only when bit6 is set.
    if (opclassDeps.length > 0) {
      w.u16(opclassDeps.length);
      for (const dep of opclassDeps) {
        dir.sigRef(w, dep.type);
        wstr(w, dep.opclass);
        wstr(w, dep.componentId);
        w.u32(dep.version);
      }
    }
  }
  // Foreign keys (v11): count, then per FK the name, the local-column ordinals (into THIS
  // table, list order), the referenced table name, the referenced-column ordinals (into the
  // PARENT, list order), and the v30 actions byte (bits 0-2 on_delete, bits 3-5 on_update; v40 bit 6
  // MATCH FULL) — in the catalog's ascending name byte order (spec/design/constraints.md §6.9). An FK owns no
  // B-tree (no root page).
  w.u16(table.fks.length);
  for (const fk of table.fks) {
    const fnm = UTF8.encode(fk.name);
    w.u16(fnm.length);
    w.bytes(fnm);
    w.u16(fk.columns.length);
    for (const c of fk.columns) w.u16(c);
    const rt = UTF8.encode(fk.refTable);
    w.u16(rt.length);
    w.bytes(rt);
    w.u16(fk.refColumns.length);
    for (const c of fk.refColumns) w.u16(c);
    w.u8(
      fkActionCode(fk.onDelete) | (fkActionCode(fk.onUpdate) << 3) | (fk.matchFull ? 1 << 6 : 0),
    );
  }
  // EXCLUDE constraints (v21): count, then per exclusion the name, the backing GiST index name, and
  // the (column ordinal u16, operator strategy u8) element vector (&& = 0, = 1), in ascending
  // name byte order (spec/design/gist.md §7/§8). The backing index is stored like any GiST
  // index (in the index list above); this entry layers the operator vector the probe needs.
  w.u16(table.exclusions.length);
  for (const ex of table.exclusions) {
    const en = UTF8.encode(ex.name);
    w.u16(en.length);
    w.bytes(en);
    const ei = UTF8.encode(ex.index);
    w.u16(ei.length);
    w.bytes(ei);
    w.u16(ex.elements.length);
    for (const el of ex.elements) {
      w.u16(el.column);
      w.u8(el.op === "equal" ? 1 : el.op === "host" ? 2 : 0);
      if (el.op === "host") {
        // v87: a host operator's symbol and right operand type (builtin-registration.md §7 step
        // 7d).
        wstr(w, el.symbol!);
        dir.sigRef(w, el.right!);
      }
    }
  }
  return w.toBytes();
}

// fkActionCode is the v30 three-bit on-disk referential-action code.
function fkActionCode(a: FkAction): number {
  if (a === "noAction") return 0;
  if (a === "restrict") return 1;
  if (a === "cascade") return 2;
  if (a === "setNull") return 3;
  return 4;
}

// fkActionFromCode decodes a v30 three-bit code; reserved codes are XX001.
function fkActionFromCode(c: number): FkAction {
  if (c === 0) return "noAction";
  if (c === 1) return "restrict";
  if (c === 2) return "cascade";
  if (c === 3) return "setNull";
  if (c === 4) return "setDefault";
  throw engineError("data_corrupted", "unsupported foreign-key action code");
}

// compositeTypeEntryBytes serializes a composite-type catalog entry's BODY (after its
// entry_kind = 1 byte): name, field count, then per field — name, its type reference (a nested
// composite's (14) or enum's (21) name, an array's (15) or range's (17) element reference, a domain's
// (22) name, a scalar's (26) directory index and typmod), then flags (bit0 not_null)
// (spec/fileformat/format.md *Composite-type entry*).
export function compositeTypeEntryBytes(ct: CompositeType, dir: TypeDirWriter): Uint8Array {
  const w = new ByteWriter();
  const nameB = UTF8.encode(ct.name);
  w.u16(nameB.length);
  w.bytes(nameB);
  w.u16(ct.fields.length);
  for (const f of ct.fields) {
    const fn = UTF8.encode(f.name);
    w.u16(fn.length);
    w.bytes(fn);
    if (f.domain != null) {
      // A domain-typed field (v58): code 22 + name (15 first for an array of a domain), then the
      // flags; the domain carries any typmod.
      if (f.domain.element) w.u8(15);
      pushNamedType(w, 22, f.domain.name);
      w.u8(f.notNull ? 0b1 : 0);
      continue;
    }
    const tm: TypmodParts = {
      decimal: f.decimal,
      varcharLen: f.varcharLen,
      temporal: f.temporal,
    };
    if (f.type.kind === "composite") {
      pushNamedType(w, 14, f.type.name);
    } else if (f.type.kind === "enum") {
      // An enum-typed field (v57): type code 21 + the enum's name, like a nested composite.
      pushNamedType(w, 21, f.type.name);
    } else if (f.type.kind === "array") {
      // An array-typed field (spec/design/array.md §12): code 15, then the same element reference an
      // array column uses (§3), its element typmod included.
      w.u8(15);
      pushArrayElementType(w, dir, f.type.elem, tm);
    } else if (f.type.kind === "range") {
      // A range-typed field (v41): code 17, then the same element reference a range column uses.
      w.u8(17);
      pushRangeElementType(w, dir, f.type.elem);
    } else if (f.type.kind === "record") {
      throw new Error("an anonymous record is never stored (composite.md §1)");
    } else {
      dir.typeRef(w, f.type, tm);
    }
    w.u8(f.notNull ? 0b1 : 0);
  }
  return w.toBytes();
}

// decodeCompositeTypeEntry decodes a composite-type catalog entry's body (inverse of
// compositeTypeEntryBytes); the caller has already consumed the entry_kind byte. Nested composite
// fields hold the referenced type's NAME (resolved/validated after the whole catalog is read — the
// two-pass load).
function decodeCompositeTypeEntry(buf: Uint8Array, cur: Cursor, ld: TypeDirLoad): CompositeType {
  const name = readString(buf, cur);
  const fieldCount = readU16(buf, cur);
  // CREATE TYPE requires a field, and a field-less type would give its values zero-byte bodies, so
  // an array of them could claim billions of elements without the decoder ever running out of bytes.
  if (fieldCount === 0) throw engineError("data_corrupted", "composite type has no fields");
  const fields: CompositeField[] = [];
  for (let i = 0; i < fieldCount; i++) {
    const fname = readString(buf, cur);
    const tc = readU8(buf, cur);
    let fty: Type;
    let domain: DomainUse | null = null;
    let tm: TypmodParts = NO_TYPMOD_PARTS;
    if (tc === 22) {
      // A domain-typed field (v58): the loader fills in the erased type (domain.md §7).
      domain = { name: readString(buf, cur), element: false };
      fty = scalarT("i32");
    } else if (tc === 15 && buf[cur.pos] === 22) {
      const d = readArrayElementDecl(buf, cur, ld);
      domain = { name: d.domain!, element: true };
      fty = scalarT("i32");
    } else if (tc === 14) {
      fty = compositeT(readString(buf, cur));
    } else if (tc === 21) {
      fty = enumT(readString(buf, cur));
    } else if (tc === 15) {
      // An array-typed field (spec/design/array.md §12): the element reference and its typmod.
      const e = readArrayElementType(buf, cur, ld);
      tm = e.tm;
      fty = arrayT(e.elem);
    } else if (tc === 17) {
      // A range-typed field (v41): the range element reference.
      fty = rangeT(readRangeElementType(buf, cur, ld));
    } else if (tc === TYPE_REF_SCALAR) {
      const r = ld.readType(buf, cur);
      fty = r.type;
      tm = r.tm;
    } else {
      throw engineError("data_corrupted", "unknown field type code");
    }
    const flags = readU8(buf, cur);
    if ((flags & ~0b1) !== 0) {
      throw engineError("data_corrupted", "reserved composite field flag set");
    }
    const notNull = (flags & 0b1) !== 0;
    const { decimal, varcharLen, temporal } = tm;
    fields.push({ name: fname, type: fty, decimal, varcharLen, temporal, notNull, domain });
  }
  return { name, fields };
}

// enumTypeEntryBody is an enum-type entry's body (format.md *Enum-type entry*, v57): label_count u32,
// then per label in sort-key order label_len u8 ‖ label ‖ sort_key_len u8 ‖ sort key. The name is
// the key's.
export function enumTypeEntryBody(e: EnumType): Uint8Array {
  const w = new ByteWriter();
  w.u32(e.labels.length);
  for (const l of e.labels) {
    const lb = UTF8.encode(l.label);
    w.u8(lb.length);
    w.bytes(lb);
    w.u8(l.sortKey.length);
    w.bytes(l.sortKey);
  }
  return w.toBytes();
}

// ---- The function entry (format.md *Function entry*, format v76, v79, v80) ----------------------
// A function definition (funcdef.ts) is a catalog tree entry of group 11, keyed by name(identity) —
// its name and its argument types' stored spellings, comma-separated — whose body holds the
// definition.

const FUNC_PARAM_VARIADIC = 1 << 0;
const FUNC_PARAM_NAMED = 1 << 1;
const FUNC_PARAM_HAS_DEFAULT = 1 << 2;

// The returns byte of a function entry (v79, v80): what the result field names.
const FUNC_RETURNS_VALUE = 0; // RETURNS type
const FUNC_RETURNS_SETOF = 1; // RETURNS SETOF type (the result field may be "record")
const FUNC_RETURNS_TABLE = 2; // RETURNS TABLE (…): the result field is empty, the columns follow
const FUNC_RETURNS_WINDOW = 3; // RETURNS type WINDOW (v80): a window function

function writeFuncString(w: ByteWriter, s: string): void {
  const b = UTF8.encode(s);
  w.u16(b.length);
  w.bytes(b);
}

// funcEntryBody is a function entry's body: the name, the parameter count, each parameter (a flags
// byte, its name when named, its type, its DEFAULT text when it has one), the result type, the
// returns byte (v79; v80 adds WINDOW) and, for RETURNS TABLE, the column count and each column's
// name and type, the kernel's name and the kernel's version.
export function funcEntryBody(d: FuncDef): Uint8Array {
  const w = new ByteWriter();
  writeFuncString(w, d.name);
  w.u16(d.params.length);
  for (const p of d.params) {
    let flags = 0;
    if (p.variadic) flags |= FUNC_PARAM_VARIADIC;
    if (p.name !== "") flags |= FUNC_PARAM_NAMED;
    if (p.default !== null) flags |= FUNC_PARAM_HAS_DEFAULT;
    w.u8(flags);
    if (p.name !== "") writeFuncString(w, p.name);
    writeFuncString(w, p.type);
    if (p.default !== null) writeFuncString(w, p.default.text);
  }
  writeFuncString(w, d.result);
  if (d.columns !== null) {
    w.u8(FUNC_RETURNS_TABLE);
    w.u16(d.columns.length);
    for (const c of d.columns) {
      writeFuncString(w, c.name);
      writeFuncString(w, c.type);
    }
  } else if (d.set) {
    w.u8(FUNC_RETURNS_SETOF);
  } else if (d.window) {
    w.u8(FUNC_RETURNS_WINDOW);
  } else {
    w.u8(FUNC_RETURNS_VALUE);
  }
  writeFuncString(w, d.kernel);
  w.u32(d.version);
  return w.toBytes();
}

// decodeFuncEntry decodes the function entry keyed key (XX001 for a body that does not decode,
// unknown flag bits, an empty parameter name, a default that does not parse, or a key that is not
// the definition's).
export function decodeFuncEntry(key: string, body: Uint8Array): FuncDef {
  const bad = (msg: string): never => {
    throw engineError("data_corrupted", msg);
  };
  const cur: Cursor = { pos: 0 };
  const d: FuncDef = {
    name: readString(body, cur),
    params: [],
    result: "",
    set: false,
    columns: null,
    window: false,
    kernel: "",
    version: 0,
  };
  const n = readU16(body, cur);
  for (let i = 0; i < n; i++) {
    const flags = readU8(body, cur);
    if ((flags & ~(FUNC_PARAM_VARIADIC | FUNC_PARAM_NAMED | FUNC_PARAM_HAS_DEFAULT)) !== 0) {
      bad("a function parameter has unknown flag bits");
    }
    const p: FuncParam = {
      name: "",
      type: "",
      variadic: (flags & FUNC_PARAM_VARIADIC) !== 0,
      default: null,
    };
    if ((flags & FUNC_PARAM_NAMED) !== 0) {
      p.name = readString(body, cur);
      if (p.name === "") bad("a function parameter's name is empty");
    }
    p.type = readString(body, cur);
    if ((flags & FUNC_PARAM_HAS_DEFAULT) !== 0) {
      const text = readString(body, cur);
      let expr: Expr;
      try {
        expr = parseExpression(text);
      } catch {
        return bad("a function parameter's default does not parse");
      }
      p.default = { expr, text };
    }
    d.params.push(p);
  }
  d.result = readString(body, cur);
  switch (readU8(body, cur)) {
    case FUNC_RETURNS_VALUE:
      if (d.result === "") bad("a function entry has no result type");
      break;
    case FUNC_RETURNS_SETOF:
      if (d.result === "") bad("a function entry has no result type");
      d.set = true;
      break;
    case FUNC_RETURNS_WINDOW:
      if (d.result === "") bad("a function entry has no result type");
      d.window = true;
      break;
    case FUNC_RETURNS_TABLE: {
      if (d.result !== "") bad("a RETURNS TABLE function entry names a result type");
      const nc = readU16(body, cur);
      if (nc === 0) bad("a RETURNS TABLE function entry has no column");
      d.set = true;
      d.columns = [];
      for (let i = 0; i < nc; i++) {
        const name = readString(body, cur);
        const type = readString(body, cur);
        if (name === "") bad("a RETURNS TABLE column's name is empty");
        d.columns.push({ name, type, variadic: false, default: null });
      }
      break;
    }
    default:
      bad("a function entry's returns byte is unknown");
  }
  d.kernel = readString(body, cur);
  d.version = readU32(body, cur);
  if (cur.pos !== body.length) bad("a function entry's body is not the length its fields give");
  if (funcKey(d) !== key) {
    bad("a function entry's key is not its definition's name and argument types");
  }
  return d;
}

// installLoadedFunctions adds the function definitions a load read, once every type is: each type a
// signature names must exist (XX001 otherwise). The kernel is not looked for — a file opens without
// its kernels (builtin-registration.md D12 item 3).
function installLoadedFunctions(
  snap: Snapshot,
  entries: readonly { name: string; body: Uint8Array }[],
): void {
  for (const e of entries) {
    const d = decodeFuncEntry(e.name, e.body);
    try {
      boundSignature(snap, d);
    } catch {
      throw engineError(
        "data_corrupted",
        `function ${funcDisplay(d)} names a type the file does not hold`,
      );
    }
    snap.functions.set(e.name, d);
  }
}

// ---- The operator, aggregate and cast entries (format.md *Operator entry*, *Aggregate entry*,
// *Cast entry*, format v77) ----------------------------------------------------------------------
// An operator definition (opdef.ts) is a catalog tree entry of group 12 keyed symbol(left,right), an
// aggregate definition one of group 13 keyed name(arguments), and a cast definition one of group 14
// keyed source,target; each body holds the definition.

const AGG_HAS_INITCOND = 1 << 0;
const AGG_HAS_MOVING = 1 << 1; // msfunc, minvfunc, mstype, mfinalfunc follow
const AGG_HAS_MINITCOND = 1 << 2; // minitcond follows (needs AGG_HAS_MOVING)
const AGG_HAS_COMBINE = 1 << 3; // combinefunc follows
const AGG_ORDERED_SET = 1 << 4; // an ordered-set aggregate: u16 direct_count follows, last (v81)
const AGG_HYPOTHETICAL = 1 << 5; // HYPOTHETICAL (needs AGG_ORDERED_SET)
const AGG_FINAL_EXTRA = 1 << 6; // FINALFUNC_EXTRA
const AGG_KERNEL = 1 << 7; // KERNEL: the kernel's name follows, the only part (sfunc, stype, finalfunc empty) (v82)
const SELECTIVITY_CODES: readonly OperatorSelectivity[] = ["opaque", "match", "matching"];
const CAST_CONTEXT_CODES: readonly CastContext[] = ["explicit", "assignment", "implicit"];

// operEntryBody is an operator entry's body: the symbol, the left operand type ("" for a prefix
// operator), the right operand type, the function's name, the commutator and negator symbols (""
// for none) and the restriction selectivity class (u8: 0 opaque, 1 match, 2 matching).
export function operEntryBody(d: OperDef): Uint8Array {
  const w = new ByteWriter();
  for (const f of [d.name, d.left, d.right, d.func, d.commutator, d.negator]) {
    writeFuncString(w, f);
  }
  w.u8(SELECTIVITY_CODES.indexOf(d.restrict));
  return w.toBytes();
}

// aggEntryBody is an aggregate entry's body: the name, the argument count (0 for name(*)) and types,
// the transition function's name, the state type, the final function's name ("" for none), a flags
// byte (bit0 has_initcond, bit1 has_moving, bit2 has_minitcond, bit3 has_combinefunc, bit4
// ordered_set, bit5 hypothetical, bit6 finalfunc_extra, bit7 kernel) and, in this order, each part
// its bit announces: the initial condition's text (u32 length); the moving transition, inverse
// transition, moving state type and moving final function ("" for none); the moving initial
// condition's text (u32 length); the combine function's name; an ordered-set aggregate's direct
// argument count (u16). A kernel aggregate (v82) writes the three names empty, the flags byte 0x80
// alone and then the kernel's name, its only part.
export function aggEntryBody(d: AggDef): Uint8Array {
  const w = new ByteWriter();
  writeFuncString(w, d.name);
  w.u16(d.args.length);
  for (const a of d.args) writeFuncString(w, a);
  if (d.kernel !== "") {
    for (let i = 0; i < 3; i++) writeFuncString(w, "");
    w.u8(AGG_KERNEL);
    writeFuncString(w, d.kernel);
    return w.toBytes();
  }
  writeFuncString(w, d.sfunc);
  writeFuncString(w, d.stype);
  writeFuncString(w, d.finalFunc);
  let flags = 0;
  if (d.initCond !== null) flags |= AGG_HAS_INITCOND;
  if (d.msfunc !== "") flags |= AGG_HAS_MOVING;
  if (d.minitCond !== null) flags |= AGG_HAS_MINITCOND;
  if (d.combineFunc !== "") flags |= AGG_HAS_COMBINE;
  if (d.orderedSet) flags |= AGG_ORDERED_SET;
  if (d.hypothetical) flags |= AGG_HYPOTHETICAL;
  if (d.finalExtra) flags |= AGG_FINAL_EXTRA;
  w.u8(flags);
  const long = (t: string): void => {
    const b = UTF8.encode(t);
    w.u32(b.length);
    w.bytes(b);
  };
  if (d.initCond !== null) long(d.initCond);
  if (d.msfunc !== "") {
    for (const t of [d.msfunc, d.minvfunc, d.mstype, d.mfinalFunc]) writeFuncString(w, t);
  }
  if (d.minitCond !== null) long(d.minitCond);
  if (d.combineFunc !== "") writeFuncString(w, d.combineFunc);
  if (d.orderedSet) w.u16(d.numDirect);
  return w.toBytes();
}

// castEntryBody is a cast entry's body: the source and target types, the function's name and the
// context (u8: 0 explicit, 1 assignment, 2 implicit).
export function castEntryBody(d: CastDef): Uint8Array {
  const w = new ByteWriter();
  writeFuncString(w, d.source);
  writeFuncString(w, d.target);
  writeFuncString(w, d.func);
  w.u8(CAST_CONTEXT_CODES.indexOf(d.context));
  return w.toBytes();
}

// defEntryEnd is XX001 unless the body was read to its end and the key is the definition's.
function defEntryEnd(what: string, body: Uint8Array, cur: Cursor, key: string, want: string): void {
  if (cur.pos !== body.length) {
    throw engineError("data_corrupted", `a ${what} entry's body is not the length its fields give`);
  }
  if (key !== want) {
    throw engineError("data_corrupted", `a ${what} entry's key is not its definition's`);
  }
}

// decodeOperEntry decodes the operator entry keyed key (XX001 for a body that does not decode, an
// empty symbol, right type or function, a selectivity class past 2, or a key that is not the
// definition's).
export function decodeOperEntry(key: string, body: Uint8Array): OperDef {
  const cur: Cursor = { pos: 0 };
  const f: string[] = [];
  for (let i = 0; i < 6; i++) f.push(readString(body, cur));
  const restrict = readU8(body, cur);
  if (f[0] === "" || f[2] === "" || f[3] === "") {
    throw engineError(
      "data_corrupted",
      "an operator entry has an empty symbol, operand type or function",
    );
  }
  if (restrict >= SELECTIVITY_CODES.length) {
    throw engineError("data_corrupted", "an operator entry's selectivity class is unknown");
  }
  const d: OperDef = {
    name: f[0]!,
    left: f[1]!,
    right: f[2]!,
    func: f[3]!,
    commutator: f[4]!,
    negator: f[5]!,
    restrict: SELECTIVITY_CODES[restrict]!,
  };
  defEntryEnd("operator", body, cur, key, operKey(d));
  return d;
}

// decodeAggEntry decodes the aggregate entry keyed key (XX001 for a body that does not decode, an
// empty name, transition function or state type, a moving initial condition
// without a moving implementation, an empty moving transition, inverse transition, moving state type
// or combine function, or a key that is not the definition's; v81: an ordered-set aggregate without an
// aggregated argument or with a moving implementation, or a hypothetical one that is not ordered-set
// or whose last direct arguments are not its aggregated ones' types; v82: a kernel aggregate with
// another part, or an empty kernel).
export function decodeAggEntry(key: string, body: Uint8Array): AggDef {
  const cur: Cursor = { pos: 0 };
  const name = readString(body, cur);
  const n = readU16(body, cur);
  const args: string[] = [];
  for (let i = 0; i < n; i++) args.push(readString(body, cur));
  const sfunc = readString(body, cur);
  const stype = readString(body, cur);
  const finalFunc = readString(body, cur);
  const flags = readU8(body, cur);
  if ((flags & AGG_KERNEL) !== 0) {
    // A kernel aggregate (v82): the kernel's name is its only part.
    if (flags !== AGG_KERNEL || sfunc !== "" || stype !== "" || finalFunc !== "") {
      throw engineError("data_corrupted", "a kernel aggregate entry has another part");
    }
    const kernel = readString(body, cur);
    if (name === "" || kernel === "") {
      throw engineError("data_corrupted", "an aggregate entry has an empty name or kernel");
    }
    const d: AggDef = {
      name,
      args,
      sfunc: "",
      stype: "",
      finalFunc: "",
      initCond: null,
      msfunc: "",
      minvfunc: "",
      mstype: "",
      mfinalFunc: "",
      minitCond: null,
      combineFunc: "",
      orderedSet: false,
      numDirect: 0,
      hypothetical: false,
      finalExtra: false,
      kernel,
    };
    defEntryEnd("aggregate", body, cur, key, aggKey(d));
    return d;
  }
  if ((flags & AGG_HAS_MINITCOND) !== 0 && (flags & AGG_HAS_MOVING) === 0) {
    throw engineError(
      "data_corrupted",
      "an aggregate entry has a moving initial condition without a moving implementation",
    );
  }
  let initCond: string | null = null;
  if ((flags & AGG_HAS_INITCOND) !== 0) {
    initCond = readLongString(body, cur, "aggregate initial condition");
  }
  let msfunc = "";
  let minvfunc = "";
  let mstype = "";
  let mfinalFunc = "";
  if ((flags & AGG_HAS_MOVING) !== 0) {
    msfunc = readString(body, cur);
    minvfunc = readString(body, cur);
    mstype = readString(body, cur);
    mfinalFunc = readString(body, cur);
    if (msfunc === "" || minvfunc === "" || mstype === "") {
      throw engineError(
        "data_corrupted",
        "an aggregate entry has an empty moving transition, inverse transition or moving state type",
      );
    }
  }
  let minitCond: string | null = null;
  if ((flags & AGG_HAS_MINITCOND) !== 0) {
    minitCond = readLongString(body, cur, "aggregate moving initial condition");
  }
  let combineFunc = "";
  if ((flags & AGG_HAS_COMBINE) !== 0) {
    combineFunc = readString(body, cur);
    if (combineFunc === "") {
      throw engineError("data_corrupted", "an aggregate entry has an empty combine function");
    }
  }
  const hypothetical = (flags & AGG_HYPOTHETICAL) !== 0;
  const finalExtra = (flags & AGG_FINAL_EXTRA) !== 0;
  let orderedSet = false;
  let numDirect = 0;
  if ((flags & AGG_ORDERED_SET) !== 0) {
    numDirect = readU16(body, cur);
    orderedSet = true;
    if (numDirect >= args.length) {
      throw engineError(
        "data_corrupted",
        "an ordered-set aggregate entry has no aggregated argument",
      );
    }
    if ((flags & AGG_HAS_MOVING) !== 0) {
      throw engineError(
        "data_corrupted",
        "an ordered-set aggregate entry has a moving implementation",
      );
    }
  }
  if (hypothetical) {
    const nagg = args.length - numDirect;
    let ok = orderedSet && numDirect >= nagg;
    for (let i = 0; ok && i < nagg; i++) ok = args[numDirect - nagg + i] === args[numDirect + i];
    if (!ok) {
      throw engineError(
        "data_corrupted",
        "a hypothetical-set aggregate entry's direct arguments do not match its aggregated arguments",
      );
    }
  }
  if (name === "" || sfunc === "" || stype === "") {
    throw engineError(
      "data_corrupted",
      "an aggregate entry has an empty name, transition function or state type",
    );
  }
  const d: AggDef = {
    name,
    args,
    sfunc,
    stype,
    finalFunc,
    initCond,
    msfunc,
    minvfunc,
    mstype,
    mfinalFunc,
    minitCond,
    combineFunc,
    orderedSet,
    numDirect,
    hypothetical,
    finalExtra,
    kernel: "",
  };
  defEntryEnd("aggregate", body, cur, key, aggKey(d));
  return d;
}

// decodeCastEntry decodes the cast entry keyed key (XX001 for a body that does not decode, an empty
// type or function, a context past 2, or a key that is not the definition's).
export function decodeCastEntry(key: string, body: Uint8Array): CastDef {
  const cur: Cursor = { pos: 0 };
  const source = readString(body, cur);
  const target = readString(body, cur);
  const func = readString(body, cur);
  const ctx = readU8(body, cur);
  if (source === "" || target === "" || func === "") {
    throw engineError("data_corrupted", "a cast entry has an empty type or function");
  }
  if (ctx >= CAST_CONTEXT_CODES.length) {
    throw engineError("data_corrupted", "a cast entry's context is unknown");
  }
  const d: CastDef = { source, target, func, context: CAST_CONTEXT_CODES[ctx]! };
  defEntryEnd("cast", body, cur, key, castKey(d));
  return d;
}

// installLoadedDefinitions adds the operator, aggregate and cast definitions a load read, after the
// function definitions: each type a definition names must exist in the file or the environment
// (XX001 otherwise). The functions are not looked for — a definition whose function the environment
// lacks is left out of the database's registry view, as a function whose kernel is missing is
// unavailable (builtin-registration.md D12 item 7).
function installLoadedDefinitions(
  snap: Snapshot,
  entries: readonly { group: number; name: string; body: Uint8Array }[],
): void {
  const known = (what: string, types: readonly string[]): void => {
    for (const t of types) {
      if (t === "") continue;
      try {
        funcType(snap, t);
      } catch {
        throw engineError("data_corrupted", `${what} names a type the file does not hold: ${t}`);
      }
    }
  };
  for (const e of entries) {
    switch (e.group) {
      case CAT_GROUP_OPERATOR: {
        const d = decodeOperEntry(e.name, e.body);
        known(`operator ${operDisplay(d)}`, [d.left, d.right]);
        snap.operators.set(e.name, d);
        break;
      }
      case CAT_GROUP_AGGREGATE: {
        const d = decodeAggEntry(e.name, e.body);
        known(`aggregate ${aggDisplay(d)}`, [d.stype, ...d.args]);
        snap.aggregates.set(e.name, d);
        break;
      }
      case CAT_GROUP_CAST: {
        const d = decodeCastEntry(e.name, e.body);
        known(castDisplay(d), [d.source, d.target]);
        snap.casts.set(e.name, d);
        break;
      }
    }
  }
}

// decodeEnumTypeEntry decodes an enum-type entry (the loader's kind-6 stream entry: the name, then
// the body). Rejects (XX001) a label over 63 bytes or not UTF-8, a duplicate label, a malformed sort
// key, and sort keys not strictly ascending.
function decodeEnumTypeEntry(buf: Uint8Array, cur: Cursor): EnumType {
  const name = readString(buf, cur);
  const count = readU32(buf, cur);
  // Each label takes at least 3 bytes, so a count the entry cannot hold is corrupt before any
  // allocation sized by it.
  if (count > Math.floor(Math.max(0, buf.length - cur.pos) / 3)) {
    throw engineError("data_corrupted", "enum label count exceeds the entry");
  }
  const labels: EnumLabel[] = [];
  const seen = new Set<string>();
  for (let i = 0; i < count; i++) {
    const n = readU8(buf, cur);
    if (n > MAX_LABEL_BYTES) throw engineError("data_corrupted", "enum label longer than 63 bytes");
    let label: string;
    try {
      label = UTF8_DECODE.decode(take(buf, cur, n));
    } catch {
      throw engineError("data_corrupted", "enum label is not valid UTF-8");
    }
    const k = readU8(buf, cur);
    const sortKey = take(buf, cur, k).slice();
    if (!validSortKey(sortKey)) throw engineError("data_corrupted", "malformed enum sort key");
    if (labels.length > 0 && compareSortKeys(labels[labels.length - 1]!.sortKey, sortKey) >= 0) {
      throw engineError("data_corrupted", "enum sort keys are not strictly ascending");
    }
    if (seen.has(label)) throw engineError("data_corrupted", "duplicate enum label");
    seen.add(label);
    labels.push({ label, sortKey });
  }
  return new EnumType(name, labels);
}

// sequenceEntryBytes serializes a sequence catalog entry's BODY (after its entry_kind = 2 byte):
// name, then the six fixed i64 fields (big-endian two's-complement, no sign-flip) and a flags byte
// — spec/fileformat/format.md *Sequence entry*. Fixed-width, every field present (no presence tags).
export function sequenceEntryBytes(s: SequenceDef): Uint8Array {
  const w = new ByteWriter();
  const nameB = UTF8.encode(s.name);
  w.u16(nameB.length);
  w.bytes(nameB);
  w.i64(s.increment);
  w.i64(s.minValue);
  w.i64(s.maxValue);
  w.i64(s.start);
  w.i64(s.cache);
  w.i64(s.lastValue);
  let flags = 0;
  if (s.cycle) flags |= 0b1;
  if (s.isCalled) flags |= 0b10;
  if (s.ownedBy !== undefined) flags |= 0b100; // bit2 has_owner (v13)
  w.u8(flags);
  // The OWNED BY tail (v13): only present when has_owner — owner table name + column ordinal
  // (spec/design/sequences.md §12, format.md *Sequence entry*).
  if (s.ownedBy !== undefined) {
    const tableB = UTF8.encode(s.ownedBy.table);
    w.u16(tableB.length);
    w.bytes(tableB);
    w.u16(s.ownedBy.column);
  }
  return w.toBytes();
}

// decodeSequenceEntry decodes a sequence catalog entry's body (inverse of sequenceEntryBytes); the
// caller has already consumed the entry_kind byte. A sequence is self-contained — registered
// directly, no two-pass (spec/design/sequences.md §3).
function decodeSequenceEntry(buf: Uint8Array, cur: Cursor): SequenceDef {
  const name = readString(buf, cur);
  const increment = readI64(buf, cur);
  const minValue = readI64(buf, cur);
  const maxValue = readI64(buf, cur);
  const start = readI64(buf, cur);
  const cache = readI64(buf, cur);
  const lastValue = readI64(buf, cur);
  const flags = readU8(buf, cur);
  if ((flags & ~0b111) !== 0) {
    throw engineError("data_corrupted", "reserved sequence flag set");
  }
  // The OWNED BY tail (v13): present iff bit2 (has_owner) is set.
  let ownedBy: SeqOwner | undefined;
  if ((flags & 0b100) !== 0) {
    const table = readString(buf, cur);
    const column = readU16(buf, cur);
    ownedBy = { table, column };
  }
  return {
    name,
    increment,
    minValue,
    maxValue,
    start,
    cache,
    cycle: (flags & 0b1) !== 0,
    lastValue,
    isCalled: (flags & 0b10) !== 0,
    ownedBy,
  };
}

// wstr writes a u16-length-prefixed UTF-8 string (the catalog's name/string encoding).
function wstr(w: ByteWriter, s: string): void {
  const b = UTF8.encode(s);
  w.u16(b.length);
  w.bytes(b);
}

// collationEntryBytes serializes a collation reference entry's BODY (after its entry_kind = 3 byte,
// v18): a flags byte (bit0 is_default), then metadata ONLY — name + unicodeVersion + cldrVersion +
// description, each u16-len + UTF-8. NO table: it is vendored into the binary and resolved by name on
// open (spec/design/collation.md §2/§5/§9).
export function collationEntryBytes(c: Collation, isDefault: boolean): Uint8Array {
  const w = new ByteWriter();
  w.u8(isDefault ? 0b1 : 0);
  wstr(w, c.name);
  wstr(w, c.unicodeVersion);
  wstr(w, c.cldrVersion);
  wstr(w, c.description);
  return w.toBytes();
}

// decodeCollationEntry decodes a collation reference entry's body (inverse of collationEntryBytes);
// the caller has consumed the entry_kind byte. Reads the metadata, then resolves the compiled table
// from the binary's VENDORED set by name (§2/§9) — the table is no longer in the file. Returns the
// resolved collation + whether it is the per-database default (the is_default flag bit).
function decodeCollationEntry(
  buf: Uint8Array,
  cur: Cursor,
  environment: Environment,
): { coll: Collation; isDefault: boolean } {
  const flags = readU8(buf, cur);
  if ((flags & ~0b1) !== 0) {
    throw engineError("data_corrupted", "reserved collation flag set");
  }
  const isDefault = (flags & 0b1) !== 0;
  const name = readString(buf, cur);
  const unicode = readString(buf, cur);
  const cldr = readString(buf, cur);
  const desc = readString(buf, cur);
  // The file records only the version PIN; the table comes from a bundle the opening environment
  // loaded (collation.md §4/§9, environment.md §3). A name no loaded bundle
  // provides at all is the graded verdict's legible refusal (slice 2d, collation.md §12 /
  // compatibility.md §7): the open is refused with XX002 naming the collation + version, rather than
  // degrading the rest of the database (the conservative resolution of compatibility.md §12 open #3 —
  // a version-skewed collation, by contrast, opens and is enforced read-only at write time §14).
  const loaded = environment.collation(name);
  if (loaded === undefined) {
    throw engineError(
      "collation_version_mismatch",
      `collation "${name}" (@ ${unicode}/${cldr}) is not provided by any loaded bundle`,
    );
  }
  const coll: Collation = {
    name,
    unicodeVersion: unicode,
    cldrVersion: cldr,
    description: desc,
    singles: loaded.singles,
    contractions: loaded.contractions,
  };
  return { coll, isDefault };
}

// toImage serializes a snapshot's whole state to one on-disk image (format.md). pageSize is
// recorded in the meta page; txid is written into both meta slots. Accepts a Snapshot directly
// (the writer's working snapshot at commit) or a Engine (serializing its committed snapshot —
// the form callers/tests holding a Engine use). With codec the image is the encrypted variant
// (spec/fileformat/encrypted.md §4–§7): the codec's key block at pages 2 and 3, every body page sealed.
export function toImage(
  src: Engine | Snapshot,
  pageSize: number,
  txid: bigint,
  codec: PageCodec | null = null,
): Uint8Array {
  const snap = src instanceof Snapshot ? src : src.committed;
  const chunks: Uint8Array[] = [];
  const pageCount = writeImage(
    snap,
    pageSize,
    txid,
    (index, page) => {
      chunks[index] = page;
    },
    codec,
  );
  const image = new Uint8Array(pageCount * pageSize);
  for (let index = 0; index < pageCount; index++) {
    const page = chunks[index];
    if (page !== undefined) image.set(page, index * pageSize);
  }
  return image;
}

// writeImageSteps is writeImage as a continuation: under an asynchronous codec every pass of the image
// is sealed through a seal session (crypto.ts SealSession) and the pages reach sink after the last;
// otherwise it is writeImage.
export function* writeImageSteps(
  snap: Snapshot,
  pageSize: number,
  txid: bigint,
  sink: PageSinkFn,
  codec: PageCodec | null = null,
): Steps<number> {
  if (codec === null || !codec.async) return writeImage(snap, pageSize, txid, sink, codec);
  let out: { index: number; page: Uint8Array }[] = [];
  const count = yield* sealPassesSteps(codec, () => {
    out = [];
    return writeImage(
      snap,
      pageSize,
      txid,
      (index, page) => {
        out.push({ index, page: page.slice() });
      },
      codec,
    );
  });
  for (const pg of out) sink(pg.index, pg.page);
  return count;
}

// toImageSteps is toImage as a continuation (writeImageSteps).
export function* toImageSteps(
  snap: Snapshot,
  pageSize: number,
  txid: bigint,
  codec: PageCodec | null,
): Steps<Uint8Array> {
  const chunks: Uint8Array[] = [];
  const pageCount = yield* writeImageSteps(
    snap,
    pageSize,
    txid,
    (index, page) => {
      chunks[index] = page;
    },
    codec,
  );
  const image = new Uint8Array(pageCount * pageSize);
  for (let index = 0; index < pageCount; index++) {
    const page = chunks[index];
    if (page !== undefined) image.set(page, index * pageSize);
  }
  return image;
}

// PageSinkFn receives one full page of a from-scratch image: its page index and its pageSize bytes.
export type PageSinkFn = (index: number, page: Uint8Array) => void;

// writeImage streams a snapshot's from-scratch image (the bytes toImage returns) to sink one full page
// at a time and returns the image's page count. Pages arrive in no particular index order; both meta
// slots arrive last. The sink sees each page exactly once, so a file sink writes the image in bounded
// memory — host compaction (Database.compact, spec/design/api.md §2.6) relies on this to rewrite a
// larger-than-RAM file without a whole-image buffer. With codec the image is the encrypted variant
// (encrypted.md): the codec's key block at pages 2 and 3, body pages from 4, sealed in seal order (§7).
export function writeImage(
  snap: Snapshot,
  pageSize: number,
  txid: bigint,
  sink: PageSinkFn,
  codec: PageCodec | null = null,
): number {
  const ps = pageSize;
  checkPageSize(ps, codec !== null);
  const seal = new Sealer(ps, codec).stamped(txid);
  const cap = seal.cap;
  // Every check that can refuse the image runs before the first page is sealed.
  checkCatalogTextLengths(snap);

  // An encrypted image's key block: the same copy at pages 2 and 3 (encrypted.md §5).
  if (codec !== null) {
    for (const index of [2, 3]) sink(index, codec.keyBlockPage(ps));
  }

  // Tables in ascending name byte order (no map-iteration order leak).
  const keys = [...snap.tables.keys()].sort(compareTextC);

  // Serialize each table's B-tree post-order, body pages allocated from the first body page. Each
  // page is emitted to the sink as soon as its bytes are final; children precede their parent so
  // parent child-pointers reference already-allocated (and sealed) pages (format.md).
  const rootDataPage: TreeRef[] = new Array(keys.length).fill(NO_TREE);
  const indexRoots: TreeRef[][] = keys.map(() => []);
  let nextIndex = capFirstBody(cap);
  for (let ti = 0; ti < keys.length; ti++) {
    const store = snap.stores.get(keys[ti]!)!;
    const root = store.treeRoot();
    if (root !== null) {
      const r = serializeNode(root, store, seal, nextIndex, sink);
      rootDataPage[ti] = r.ref;
      nextIndex = r.next;
    }
    // The table's index trees follow its data tree, in catalog (name) order
    // (spec/fileformat/format.md "From-scratch image").
    for (const idx of snap.tables.get(keys[ti]!)!.indexes) {
      let ir = NO_TREE;
      if (idx.kind === "gist") {
        // GiST: the on-disk form is the R-tree (pages 5/6), not the flat leaf store (gist.md §4.1).
        ir = runSync(
          serializeGistIndexSteps(
            snap.indexStore(idx.name),
            gistIndexOps(snap.tables.get(keys[ti]!)!, idx),
            seal,
            () => nextIndex++,
            sink,
          ),
        );
      } else {
        const istore = snap.indexStore(idx.name);
        const iroot = istore.treeRoot();
        if (iroot !== null) {
          const r = serializeNode(iroot, istore, seal, nextIndex, sink);
          ir = r.ref;
          nextIndex = r.next;
        }
      }
      indexRoots[ti]!.push(ir);
    }
  }

  // The catalog tree follows the data; its root is the relocatable root_page (format.md *Catalog*).
  // A from-scratch image does not carry the snapshot's catalog tree over. It builds one by putting
  // every entry, in ascending key order, into an empty tree, so the image's catalog pages are a
  // function of the catalog alone.
  const cstore = new TableStore(cap, CAT_COL_TYPES);
  runSync(syncCatalogSteps(snap, cstore, null, keys, rootDataPage, indexRoots, cap));
  let catRoot = NO_TREE;
  const croot = cstore.treeRoot();
  if (croot !== null) {
    const r = serializeNode(croot, cstore, seal, nextIndex, sink);
    catRoot = r.ref;
    nextIndex = r.next;
  }
  const pageCount = nextIndex;

  // Meta last: both slots hold the current meta (a fresh from-scratch image has no distinct prior
  // version; slot alternation is the live incremental-commit path — format.md). A from-scratch image
  // has an empty free-list, so free_list_head = 0 (v25), and every body page is live (v34).
  const meta = metaPage(
    pageSize,
    txid,
    catRoot.page,
    pageCount,
    0,
    pageCount - capFirstBody(cap),
    undefined,
    codec !== null ? { root: catRoot.tag, freeList: NO_TAG } : undefined,
  );
  for (const slot of [0, 1]) {
    const m = meta.slice();
    if (codec !== null) codec.sealMeta(slot, m, []);
    sink(slot, m);
  }
  return pageCount;
}

// Incremental commits can keep clean roots on their original pager.
// Full copies stream clean nodes in post-order with fresh child pointers.
// An edited index serializes only the changed paths on an incremental commit.
// A synchronous image writer has already prefetched an async source.
function* serializeGistIndexSteps(
  istore: TableStore,
  ops: GistOpclass[],
  seal: Sealer,
  alloc: () => number,
  sink: PageSinkFn,
  reuse?: { paging: SharedPaging; kept: Set<number> },
): Steps<TreeRef> {
  const emit = (p: GistPage) => {
    if (p.payload.length > seal.cap.c)
      throw engineError("data_corrupted", "GiST node overflows its page");
    const { bytes, tag } = seal.page(p.pageNo, p.pageType, 0, p.itemCount, 0, NO_TAG, p.payload);
    sink(p.pageNo, bytes);
    return tag;
  };
  const tree = yield* istore.gistTreeSteps(ops);
  if (gistEmpty(tree)) return NO_TREE;
  return yield* serializeGistTreeSteps(tree, ops, alloc, emit, seal.cap.tag, reuse);
}

// serializeNode serializes one node and its subtree post-order, emitting each page to sink, and
// returns the pointer to this node's page and the next free index. A leaf's payload is its records
// (their overflow chains written and sealed first); an interior's is its N+1 child pointers then its
// separators (format.md). A node whose payload would exceed the page is an oversized record (over
// RECORD_MAX) → feature_not_supported.
function serializeNode(
  n: PNode,
  store: TableStore,
  seal: Sealer,
  nextIndex: number,
  sink: PageSinkFn,
): { ref: TreeRef; next: number } {
  const colTypes = store.columnTypes();
  const childPages: TreeRef[] = [];
  for (const c of n.children) {
    // Whole-image serialize renumbers pages from scratch. Under B3 (bplus-reshape.md) every
    // database — in-memory included — is demand-paged, so a clean leaf may be an OnDisk reference
    // into the source store: fault it through the store's pool for the duration of its own
    // serialization (whole-image serialize is not a hot path).
    const child = c.node !== null ? c.node : store.faultLeaf(c.page, c.tag ?? NO_TAG);
    const r = serializeNode(child, store, seal, nextIndex, sink);
    childPages.push(r.ref);
    nextIndex = r.next;
  }
  const index = nextIndex;
  nextIndex++;

  // Encode a leaf's records, spilling over-large values to overflow pages allocated after this
  // node's index (post-order traversal + record-then-column order → deterministic,
  // golden-pinnable). An INTERIOR node is the record-free keys+children skeleton (v24) — no
  // values, no chains.
  const ovf: OverflowPageOut[] = [];
  const take = (): number => nextIndex++;
  let pageType = PAGE_LEAF;
  let payload: Uint8Array;
  if (n.children.length > 0) {
    pageType = PAGE_INTERIOR;
    payload = encodeInterior(n.keys, childPages, seal.cap);
  } else {
    // A leaf may be Packed here: a demand-paged load keeps leaves as page blocks and toImage
    // re-serializes them. Materialize through the seam (decodedRows reconstructs a Packed leaf,
    // clones a Decoded one). A deferred large value is written from its stored bytes, its chain
    // copied into the renumbered image (large-values.md §15). Whole-image serialize is not a hot
    // path (create's empty image / golden generator / toImage canonical / compaction), so the
    // clones are acceptable (packed-leaf.md §7).
    const src = new ChainSource(store.pagingContext(), false);
    payload = encodeLeafPax(
      colTypes,
      store.leafKeyLen(),
      keyViews(n),
      decodedRows(n),
      seal,
      take,
      ovf,
      src,
    );
  }
  if (payload.length > seal.cap.c) {
    throw engineError(
      "feature_not_supported",
      "a record larger than the per-row limit is not supported",
    );
  }
  // The leaf's chains were sealed while its values were encoded (their tags are in the payload).
  for (const o of ovf) sink(o.index, o.bytes);
  const { bytes, tag } = seal.page(index, pageType, 0, nodeLen(n), 0, NO_TAG, payload);
  sink(index, bytes);
  return { ref: { page: index, tag }, next: nextIndex };
}

// IncrementalWrite is the pages an incremental commit must write durably, plus the new catalog root
// and high-water for the meta slot (spec/fileformat/format.md, P6.1 part B). file.ts pwrites pages,
// then publishes rootPage/pageCount in the alternate meta slot.
export type IncrementalWrite = {
  pages: { index: number; bytes: Uint8Array }[];
  rootPage: number;
  // rootTag is the catalog tree root's tag in an encrypted file (NO_TAG in plaintext).
  rootTag: Uint8Array;
  pageCount: number;
  // freeRemaining is the free-list entries this commit did not consume by its tree/catalog pages — all
  // pages dead at the fallback (prior) snapshot, so safe to overwrite this commit. The durable path draws
  // its persisted page_type 7 free-list pages from these (never the high-water) and reclaims this commit's
  // fresh orphans into the persisted list too (serializeFreeList / planFreeList — v25).
  freeRemaining: number[];
  // kept is the committed B-tree or GiST pages still referenced at the boundary of the dirty
  // region: every clean node or OnDisk leaf a dirty node points at, and every clean tree root. Their
  // subtrees are shared with the previous snapshot, so the live-page delta skips them (liveAfter,
  // spec/design/memory.md §8.7).
  kept: Set<number>;
  // sharedChains is the first page of every overflow chain a rewritten record kept (large-values.md
  // §15): the chain is shared with the previous snapshot, so the live-page delta does not count it as
  // orphaned with the leaf that held it before.
  sharedChains: Set<number>;
  // The complete set of published GiST roots, including unmodified ones.
  diskGist: Map<string, DiskGist>;
  // catGrew says the commit adds a catalog entry or lengthens one: the catalog clause of the storage
  // limit's repair exemption (memory.md §8.3).
  catGrew: boolean;
  // Deferral (deferred-interior.md §9): the retained interiors -- pages that kept their place though
  // the live-page delta counts them as replaced -- and their pages, which the orphan walk reaches
  // but which stay live. remap is the list this commit publishes (null: the layout is off).
  retained: number;
  retainedIds: number[];
  remap: RemapState | null;
};

// LiveCount is the live-page accounting of one committed file state (spec/design/memory.md §8.7):
// live is the number of pages reachable from the catalog root — every B-tree node (the catalog tree's
// among them) and GiST node, and every live overflow page; never the meta slots, free-list pages, or
// manifest pages. live is persisted at meta offset 56 (v34).
export type LiveCount = { live: number };

// Walk only replaced or dropped GiST paths of the previous snapshot.
// A retained page shares its entire subtree with the incoming snapshot.
function* orphanedGistPagesSteps(prev: Snapshot, kept: Set<number>, ids?: number[]): Steps<number> {
  const seen = new Set<number>();
  for (const ist of prev.indexStores.values()) {
    const tree = ist.diskGist;
    if (tree !== null && !kept.has(tree.root.page))
      yield* walkDiskGistSteps(tree, { kept, page: (pg) => ids?.push(pg) }, seen);
  }
  return seen.size;
}

// liveAfter is the accounting after write replaces prev (the committed snapshot count describes):
// every written page is reachable from the new root, and the orphans are prev's B-tree and GiST
// nodes outside the shared subtrees, including catalog nodes, plus retired
// overflow pages. A count that would go negative (or past u32) means the persisted count was wrong:
// XX001.
export function liveAfter(
  count: LiveCount,
  write: IncrementalWrite,
  prev: Snapshot,
  paging: SharedPaging,
): LiveCount {
  return runSync(liveAfterSteps(count, write, prev, paging));
}

// liveAfterSteps is liveAfter with the orphaned-leaf reads on the write side's awaitable page read
// (ts-runtime.md §11.1).
export function* liveAfterSteps(
  count: LiveCount,
  write: IncrementalWrite,
  prev: Snapshot,
  paging: SharedPaging,
): Steps<LiveCount> {
  const orphaned = yield* orphanedTreePagesSteps(
    prev,
    write.kept,
    write.sharedChains,
    paging,
    paging.cap(),
  );
  const live =
    count.live +
    write.pages.length +
    write.retained -
    orphaned -
    (yield* orphanedGistPagesSteps(prev, write.kept));
  if (live < 0 || live > 0xffff_ffff) {
    throw engineError("data_corrupted", "live page count out of range");
  }
  return { live };
}

// liveAfterIdsSteps is liveAfterSteps that also returns the orphaned tree and overflow page ids, which
// an incremental commit lists in its free list (incremental-reclaim.md §3.1, incr_reclaim.ts).
export function* liveAfterIdsSteps(
  count: LiveCount,
  write: IncrementalWrite,
  prev: Snapshot,
  paging: SharedPaging,
): Steps<{ live: LiveCount; ids: number[] }> {
  const ids = yield* orphanedPageIdsSteps(prev, write, paging);
  const live = count.live + write.pages.length + write.retained - ids.length;
  if (live < 0 || live > 0xffff_ffff) {
    throw engineError("data_corrupted", "live page count out of range");
  }
  return { live: { live }, ids };
}

// orphanedPageIdsSteps lists the pages of prev that write orphans (incremental-reclaim.md §3.1 items 1
// and 3): its B-tree nodes outside the subtrees write shares with it, the overflow chains of the
// orphaned leaves except those a rewritten record kept, and its GiST pages outside retained subtrees.
// Unsorted.
export function* orphanedPageIdsSteps(
  prev: Snapshot,
  write: IncrementalWrite,
  paging: SharedPaging,
): Steps<number[]> {
  const ids: number[] = [];
  yield* orphanedTreePageIdsSteps(prev, write.kept, write.sharedChains, paging, paging.cap(), ids);
  yield* orphanedGistPagesSteps(prev, write.kept, ids);
  return ids;
}

// orphanedTreePageIdsSteps is orphanedTreePages listing the pages into out instead of counting them.
// An orphaned leaf's overflow chains are followed page by page (chainPages reads each page's header).
function* orphanedTreePageIdsSteps(
  prev: Snapshot,
  kept: Set<number>,
  shared: Set<number>,
  paging: SharedPaging,
  cap: Cap,
  out: number[],
): Steps<void> {
  for (const st of prev.stores.values()) {
    const colTypes = st.columnTypes();
    const spill = anySpillable(colTypes) ? colTypes : null;
    yield* orphanedNodeIdsSteps(st.treeRoot(), kept, shared, paging, spill, cap, out);
  }
  for (const ist of prev.indexStores.values()) {
    yield* orphanedNodeIdsSteps(ist.treeRoot(), kept, shared, paging, null, cap, out);
  }
}

function* orphanedNodeIdsSteps(
  n: PNode | null,
  kept: Set<number>,
  shared: Set<number>,
  paging: SharedPaging,
  colTypes: ColType[] | null,
  cap: Cap,
  out: number[],
): Steps<void> {
  if (n === null || n.page === 0 || kept.has(n.page)) return;
  if (n.children.length === 0) {
    yield* orphanedLeafIdsSteps(n.page, n.tag ?? NO_TAG, shared, paging, colTypes, cap, out);
    return;
  }
  out.push(n.page);
  for (const c of n.children) {
    if (c.node !== null)
      yield* orphanedNodeIdsSteps(c.node, kept, shared, paging, colTypes, cap, out);
    else if (!kept.has(c.page))
      yield* orphanedLeafIdsSteps(c.page, c.tag ?? NO_TAG, shared, paging, colTypes, cap, out);
  }
}

// orphanedLeafIdsSteps lists one orphaned leaf page plus the overflow pages its external values own.
function* orphanedLeafIdsSteps(
  pageIdx: number,
  tag: Uint8Array,
  shared: Set<number>,
  paging: SharedPaging,
  colTypes: ColType[] | null,
  cap: Cap,
  out: number[],
): Steps<void> {
  out.push(pageIdx);
  if (colTypes === null) return;
  const pg = parsePage(yield* paging.readBodyPageSteps(pageIdx, tag));
  if (pg.pageType !== PAGE_LEAF) throw engineError("data_corrupted", "expected a B-tree leaf page");
  const n = pg.itemCount;
  const dirs = parsePaxLeaf(pg.payload, n, colTypes);
  for (let c = 0; c < colTypes.length; c++) {
    if (fixedValueWidth(colTypes[c]!) !== null) continue;
    const tyref: TypeRef = { cols: colTypes, idx: c };
    const sp: Span = { buf: pg.payload, start: 0, end: 0 };
    for (let i = 0; i < n; i++) {
      if (!paxChainSpan(pg.payload, dirs, c, i, sp)) continue;
      const v = readValueLazy(tyref, sp.buf, sp.start, sp.end, null, cap.tag);
      if (v.kind !== "unfetched") continue;
      if (v.ref.form !== TAG_EXTERNAL && v.ref.form !== TAG_EXTERNAL_COMP) continue;
      if (shared.has(v.ref.firstPage)) continue; // kept by a rewritten record (large-values.md §15)
      const pages = yield* chainPagesSteps(
        v.ref.firstPage,
        v.ref.firstTag ?? NO_TAG,
        v.ref.storedLen,
        (p, t) => paging.readBodyPageSteps(p, t),
        cap.tag,
      );
      out.push(...pages);
    }
  }
}

// orphanedTreePages counts the B-tree pages of prev (table data trees and B-tree/GIN index trees) that
// the new snapshot no longer references, plus the overflow pages their leaves own (spec/design/
// memory.md §8.7). A subtree whose root page is in kept is shared and skipped whole: a persisted node
// is immutable, so everything under it is shared too. An orphaned leaf orphans every chain it points
// at except the ones a rewritten record kept (shared, large-values.md §15) — a chain is referenced by
// exactly one record of a snapshot, so a kept chain's only old referrer is in an orphaned leaf — and
// each chain's page count follows from its external pointer's stored length. The walk reads only
// orphaned leaves of tables with spillable columns.
function* orphanedTreePagesSteps(
  prev: Snapshot,
  kept: Set<number>,
  shared: Set<number>,
  paging: SharedPaging,
  cap: Cap,
): Steps<number> {
  let count = 0;
  for (const st of prev.stores.values()) {
    const colTypes = st.columnTypes();
    const spill = anySpillable(colTypes) ? colTypes : null;
    count += yield* orphanedNodePagesSteps(st.treeRoot(), kept, shared, paging, spill, cap);
  }
  // GiST stores have no B-tree pages. Their disk roots are walked separately.
  for (const ist of prev.indexStores.values()) {
    count += yield* orphanedNodePagesSteps(ist.treeRoot(), kept, shared, paging, null, cap);
  }
  return count;
}

function* orphanedNodePagesSteps(
  n: PNode | null,
  kept: Set<number>,
  shared: Set<number>,
  paging: SharedPaging,
  colTypes: ColType[] | null,
  cap: Cap,
): Steps<number> {
  if (n === null || n.page === 0 || kept.has(n.page)) return 0;
  if (n.children.length === 0)
    return yield* orphanedLeafPagesSteps(n.page, n.tag ?? NO_TAG, shared, paging, colTypes, cap);
  let count = 1;
  for (const c of n.children) {
    if (c.node !== null)
      count += yield* orphanedNodePagesSteps(c.node, kept, shared, paging, colTypes, cap);
    else if (!kept.has(c.page))
      count += yield* orphanedLeafPagesSteps(
        c.page,
        c.tag ?? NO_TAG,
        shared,
        paging,
        colTypes,
        cap,
      );
  }
  return count;
}

// orphanedLeafPagesSteps is one orphaned leaf page plus the overflow pages its external values own.
function* orphanedLeafPagesSteps(
  pageIdx: number,
  tag: Uint8Array,
  shared: Set<number>,
  paging: SharedPaging,
  colTypes: ColType[] | null,
  cap: Cap,
): Steps<number> {
  if (colTypes === null) return 1;
  const pg = parsePage(yield* paging.readBodyPageSteps(pageIdx, tag));
  if (pg.pageType !== PAGE_LEAF) throw engineError("data_corrupted", "expected a B-tree leaf page");
  const n = pg.itemCount;
  const dirs = parsePaxLeaf(pg.payload, n, colTypes);
  let count = 1;
  for (let c = 0; c < colTypes.length; c++) {
    if (fixedValueWidth(colTypes[c]!) !== null) continue;
    const tyref: TypeRef = { cols: colTypes, idx: c };
    const sp: Span = { buf: pg.payload, start: 0, end: 0 };
    for (let i = 0; i < n; i++) {
      if (!paxChainSpan(pg.payload, dirs, c, i, sp)) continue;
      // Only the pointer's stored length matters; the resolution handle is deliberately dead.
      const v = readValueLazy(tyref, sp.buf, sp.start, sp.end, null, cap.tag);
      if (v.kind !== "unfetched") continue;
      if (v.ref.form !== TAG_EXTERNAL && v.ref.form !== TAG_EXTERNAL_COMP) continue;
      if (shared.has(v.ref.firstPage)) continue; // kept by a rewritten record (large-values.md §15)
      count += Math.ceil(v.ref.storedLen / capChain(cap));
    }
  }
  return count;
}

// verifyLivePages, when enabled, makes every file commit recount its live pages by a reachability
// walk and throw if the incremental count differs (test tooling: the conformance harness's disk pass
// and per-core tests — the analogue of Rust's tooling::VERIFY_LIVE_PAGES).
export const verifyLivePages = { enabled: false };

// verifyLiveCount recounts live by reachability and compares it with the incremental count
// (verifyLivePages). Runs after the commit's body pages are written, so the walk reads the new
// catalog. Use the planned GiST roots because the snapshot still holds the previous roots.
export function* verifyLiveCountSteps(
  snap: Snapshot,
  paging: SharedPaging,
  write: IncrementalWrite,
  live: LiveCount,
): Steps<void> {
  if (!verifyLivePages.enabled) return;
  const walked = (yield* reachablePagesSteps(
    snap,
    paging,
    write.rootPage,
    write.rootTag,
    write.diskGist,
  )).size;
  if (walked !== live.live) {
    throw new Error(
      `incremental live page count ${live.live} diverged from the reachability walk ${walked}`,
    );
  }
}

// PageAlloc hands out page indices for an incremental commit: the free-list first (lowest index, the
// pages a prior root abandoned — spec/fileformat/format.md *Reclamation*), then fresh indices at the
// high-water once the free-list is exhausted. The free-list is pre-sorted ascending, so lowest-first
// allocation is deterministic and the bytes stay cross-core identical. Reusing a free page is
// torn-write-safe: it left the free-list only here, becoming part of the new committed version, so it
// is reachable from no fallback snapshot.
export class PageAlloc {
  private free: number[];
  cursor = 0;
  next: number;
  // reuse gates whether this commit draws from the free-list. false ⇒ allocate high-water only, leaving
  // the whole free-list unconsumed (cursor stays 0, so remaining() carries it all through for
  // persistence): the reader-liveness watermark defers reusing a page a still-open reader on an older
  // snapshot could observe (transactions.md §8 — the free-list generation gate). Reconstruct-on-open and
  // the single-handle case leave it true (oldest_live == committed ⇒ no page is still observed), so the
  // on-disk byte layout is unchanged whenever no reader pins an older version.
  private reuse: boolean;
  // allowed, when set, restricts reuse to these free pages — while a relaxed batch is pending, only the
  // pages already free at the floor (spec/design/validated-cow.md §4 rule 3). A free page it passes
  // over stays on the list (skipped). null allows every free page.
  private allowed: Set<number> | null;
  private skipped: number[] = [];

  constructor(free: number[], next: number, reuse = true, allowed: Set<number> | null = null) {
    this.free = free;
    this.next = next;
    this.reuse = reuse;
    this.allowed = allowed;
  }

  take(): number {
    while (this.reuse && this.cursor < this.free.length) {
      const p = this.free[this.cursor++]!;
      if (this.allowed === null || this.allowed.has(p)) return p;
      this.skipped.push(p);
    }
    if (this.next >= 0xffff_ffff)
      throw engineError("program_limit_exceeded", "database page limit exceeded");
    return this.next++;
  }

  // peek is the page take would return next, consuming nothing.
  peek(): number {
    if (this.reuse) {
      for (let i = this.cursor; i < this.free.length; i++) {
        const p = this.free[i]!;
        if (this.allowed === null || this.allowed.has(p)) return p;
      }
    }
    return this.next;
  }

  // remaining is the free list this commit did not consume: the skipped pages, then the rest (both
  // ascending, every skipped page below the rest).
  remaining(): number[] {
    return [...this.skipped, ...this.free.slice(this.cursor)];
  }
}

// incrementalImage assembles the dirty body pages for an incremental commit, appending page
// allocation from startPage (the on-disk high-water) — the write path's counterpart to the
// whole-image toImage (spec/fileformat/format.md, *Allocation & incremental commit*). Only dirty nodes
// are emitted (clean subtrees keep their pages — the incremental win); the catalog tree is edited for
// the entries that changed (a moved root is its table's state entry) and its dirty nodes are written
// like any tree's. The dirty nodes' set-once page ids are assigned here. The page size was validated
// at file creation, so no size check is repeated.
export function incrementalImage(
  snap: Snapshot,
  pageSize: number,
  startPage: number,
  free: number[],
  paging: SharedPaging | null,
  reuse = true,
  allowed: Set<number> | null = null,
  chains: Map<number, Uint8Array> | null = null,
  defer: DeferInput | null = null,
  cat: CatPlan = NO_CAT_PLAN,
): IncrementalWrite {
  return runSync(
    incrementalPassSteps(
      snap,
      pageSize,
      startPage,
      free,
      paging,
      reuse,
      allowed,
      chains,
      defer,
      cat,
    ),
  );
}

// A pass awaits catalog leaf reads and GiST candidate verification when
// the storage stack is asynchronous.
function* incrementalPassSteps(
  snap: Snapshot,
  pageSize: number,
  startPage: number,
  free: number[],
  paging: SharedPaging | null,
  reuse: boolean,
  allowed: Set<number> | null,
  chains: Map<number, Uint8Array> | null,
  defer: DeferInput | null,
  cat: CatPlan,
): Steps<IncrementalWrite> {
  const pages: { index: number; bytes: Uint8Array }[] = [];
  const retained: number[] = [];
  try {
    return yield* serializeIncrementalSteps(
      snap,
      pageSize,
      startPage,
      free,
      paging,
      reuse,
      allowed,
      chains,
      pages,
      defer,
      retained,
      cat,
    );
  } catch (e) {
    // A pass stopped for a missing chain is retried: undo its page assignments, a retained interior's
    // included (deferred-interior.md §9.9).
    if (e instanceof ChainMiss) unassignPartialPages(snap, pages, retained);
    throw e;
  }
}

// incrementalImageSteps is incrementalImage on the write side of ts-runtime.md §11.1. Over a
// synchronous storage stack it is incrementalImage. Over an asynchronous one serialization stays
// synchronous and reads deferred chains from a commit-local cache; each missing chain is awaited whole,
// then the pure, unmetered pass runs again (no SQL, entropy, cost, or staged write repeats). The
// catalog tree's edit awaits the catalog leaves it reads inside the pass, and is not repeated by a
// later pass: the edited tree already holds the catalog, so that pass finds nothing to put.
// serializationRetries counts serialization passes repeated for a missing chain (incrementalImageSteps)
// — test tooling, like persist.ts tempSpills, so a workload meant to exercise the chain cache cannot
// pass without doing so.
export const serializationRetries = { count: 0 };

export function* incrementalImageSteps(
  snap: Snapshot,
  pageSize: number,
  startPage: number,
  free: number[],
  paging: SharedPaging | null,
  reuse = true,
  allowed: Set<number> | null = null,
  defer: DeferInput | null = null,
  cat: CatPlan = NO_CAT_PLAN,
): Steps<IncrementalWrite> {
  if (paging === null || !paging.writeSideAsync())
    return incrementalImage(
      snap,
      pageSize,
      startPage,
      free,
      paging,
      reuse,
      allowed,
      null,
      defer,
      cat,
    );
  const chains = new Map<number, Uint8Array>();
  const awaited = new Set<number>();
  // An asynchronous codec seals through a session: a pass that left seals to await is undone and
  // repeated once they resolve (crypto.ts SealSession).
  const codec = paging.codec();
  const session = codec?.beginSession() ?? null;
  try {
    for (;;) {
      session?.beginPass();
      let write: IncrementalWrite;
      try {
        write = yield* incrementalPassSteps(
          snap,
          pageSize,
          startPage,
          free,
          paging,
          reuse,
          allowed,
          chains,
          defer,
          cat,
        );
      } catch (e) {
        if (!(e instanceof ChainMiss)) throw e;
        // Every page of an awaited chain is cached, so the same chain cannot miss twice.
        if (awaited.has(e.first)) throw new Error("serialization missed a cached overflow chain");
        awaited.add(e.first);
        serializationRetries.count++;
        yield* readOverflowChainSteps(
          e.first,
          e.firstTag,
          e.length,
          function* (p, tag) {
            const bytes = yield* paging.readBodyPageSteps(p, tag);
            chains.set(p, bytes);
            return bytes;
          },
          paging.cap().tag,
          [],
        );
        continue;
      }
      if (session === null || !session.pending()) return write;
      unassignPages(snap, write.pages, write.retainedIds);
      yield* session.resolveSteps();
    }
  } finally {
    if (session !== null) codec!.endSession();
  }
}

function* serializeIncrementalSteps(
  snap: Snapshot,
  pageSize: number,
  startPage: number,
  free: number[],
  paging: SharedPaging | null,
  reuse: boolean,
  allowed: Set<number> | null,
  chains: Map<number, Uint8Array> | null,
  pages: { index: number; bytes: Uint8Array }[],
  defer: DeferInput | null,
  retainedOut: number[],
  cat: CatPlan,
): Steps<IncrementalWrite> {
  const ps = pageSize;
  // Each pass starts from the plan: a pass that is undone and repeated must not keep the entries or
  // retained pages an earlier one recorded.
  const pass = defer === null ? null : beginPass(defer.plan);
  if (pass !== null) pass.retainedIds = retainedOut;
  const seal = Sealer.of(ps, paging).stamped(snap.txid); // snap.txid is the txid this commit publishes
  const cap = seal.cap;
  // Every check that can refuse the commit runs before the first page is sealed, so a refusal draws
  // no nonce (encrypted.md §8).
  checkCatalogTextLengths(snap);

  const keys = [...snap.tables.keys()].sort(compareTextC);

  // Allocate from the free-list first (reclaiming dead pages), then extend the file — unless the
  // watermark defers reuse (reuse false), in which case only the high-water is drawn and the whole
  // free-list carries through unconsumed for persistence (PageAlloc.reuse, transactions.md §8).
  const alloc = new PageAlloc(free, startPage, reuse, allowed);

  const kept = new Set<number>();
  const shared = new Set<number>();
  const diskGist = new Map<string, DiskGist>();
  const rootDataPage: TreeRef[] = new Array(keys.length).fill(NO_TREE);
  const indexRoots: TreeRef[][] = keys.map(() => []);
  const indexColTypes: ColType[] = [];
  for (let ti = 0; ti < keys.length; ti++) {
    const store = snap.stores.get(keys[ti]!)!;
    const root = store.treeRoot();
    if (root !== null) {
      rootDataPage[ti] = serializeDirty(
        root,
        store.columnTypes(),
        store.leafKeyLen(),
        store.writerCompressMemo(),
        seal,
        alloc,
        pages,
        kept,
        shared,
        paging,
        chains,
        pass,
      );
    }
    // The commit encoding is the last plan of the writer's rows, so its compression memo goes.
    store.dropCompressMemo();
    // The table's index trees follow its data tree, in catalog (name) order — only their
    // dirty nodes are written, like any tree (spec/fileformat/format.md "Allocation &
    // incremental commit").
    for (const idx of snap.tables.get(keys[ti]!)!.indexes) {
      let ir = NO_TREE;
      if (idx.kind === "gist") {
        const ops = gistIndexOps(snap.tables.get(keys[ti]!)!, idx);
        ir = yield* serializeGistIndexSteps(
          snap.indexStore(idx.name),
          ops,
          seal,
          () => alloc.take(),
          (index, bytes) => pages.push({ index, bytes }),
          paging !== null ? { paging, kept } : undefined,
        );
        if (paging !== null && ir.page !== 0)
          diskGist.set(idx.name, { root: ir, ops, paging, pageCount: alloc.next });
      } else {
        const iroot = snap.indexStore(idx.name).treeRoot();
        if (iroot !== null) {
          ir = serializeDirty(
            iroot,
            indexColTypes,
            0,
            null,
            seal,
            alloc,
            pages,
            kept,
            shared,
            paging,
            chains,
            pass,
          );
        }
      }
      indexRoots[ti]!.push(ir);
    }
  }

  // The catalog tree (format.md *Catalog*, *Commit*): edit it now that the other trees' roots are
  // known, then write its dirty nodes like any tree's.
  const store = catStore(snap, cap);
  const sync = yield* syncCatalogSteps(
    snap,
    store,
    snap.catSync,
    keys,
    rootDataPage,
    indexRoots,
    cap,
  );
  // Recorded before anything can stop the pass: a repeated pass finds the tree edited and sees no
  // growth.
  snap.catGrew = snap.catGrew || sync.grew;
  if (cat.mustWrite && pages.length === 0 && (store.treeRoot()?.page ?? 0) !== 0) {
    // A commit that must write a page and has none puts the database entry (catalog-tree.md §3.3).
    yield* catTouchSteps(store);
  }
  yield* catMigrateSteps(store, catMigrateTarget(cat.migrate, alloc));
  if (pass !== null) planCatalog(pass, store.treeRoot());
  let root = NO_TREE;
  const croot = store.treeRoot();
  if (croot !== null) {
    root = serializeDirty(
      croot,
      CAT_COL_TYPES,
      0,
      store.writerCompressMemo(),
      seal,
      alloc,
      pages,
      kept,
      shared,
      paging,
      chains,
      pass,
    );
  }
  store.dropCompressMemo();
  sync.root = root.page; // the tree's content is named by the page its root was just written to
  snap.catSync = sync;
  return {
    pages,
    rootPage: root.page,
    rootTag: root.tag,
    pageCount: alloc.next,
    freeRemaining: alloc.remaining(),
    kept,
    sharedChains: shared,
    diskGist,
    catGrew: snap.catGrew,
    retained: pass?.retained ?? 0,
    retainedIds: pass?.retainedIds ?? [],
    remap: pass?.remap ?? null,
  };
}

// serializeDirty assigns a page to one dirty node (and its dirty descendants) post-order, appending
// each as a full pageSize page to `pages`, and returns the pointer to this node's page. A clean node
// (already persisted, page !== 0) short-circuits: its whole subtree is on disk unchanged
// (copy-on-write only rebuilds the modified path), so nothing is written and its existing page (and
// tag) is returned. The node's set-once page id and tag are stored here. Page indices come from the
// allocator (free-list first, then the high-water). Mirrors serializeNode for the byte layout; a
// leaf's fresh overflow chains are sealed before the leaf (encrypted.md §7). Every clean node and
// OnDisk child it meets is added to kept (the shared boundary the live-page delta skips — memory.md
// §8.7).
function serializeDirty(
  n: PNode,
  colTypes: ColType[],
  keyLen: number,
  memo: CompressMemo | null,
  seal: Sealer,
  alloc: PageAlloc,
  pages: { index: number; bytes: Uint8Array }[],
  kept: Set<number>,
  shared: Set<number>,
  paging: SharedPaging | null,
  chains: Map<number, Uint8Array> | null,
  pass: DeferPass | null,
): TreeRef {
  if (n.page !== 0) {
    kept.add(n.page);
    return { page: n.page, tag: n.tag ?? NO_TAG };
  }
  const childPages: TreeRef[] = [];
  const moved: number[] = [];
  for (const c of n.children) {
    // A resident child recurses (dirty descendants get pages); an OnDisk child is a clean leaf already
    // durable at its page — keep it, write nothing (the incremental-commit win).
    if (c.node === null) {
      kept.add(c.page);
      childPages.push({ page: c.page, tag: c.tag ?? NO_TAG });
    } else {
      if (c.node.page === 0) moved.push(childPages.length);
      childPages.push(
        serializeDirty(
          c.node,
          colTypes,
          keyLen,
          memo,
          seal,
          alloc,
          pages,
          kept,
          shared,
          paging,
          chains,
          pass,
        ),
      );
    }
  }
  // Deferral (deferred-interior.md §9.4): an interior the plan retains keeps its page; each child
  // that moved off the page its slot resolved to takes an entry keyed by this page and that slot,
  // overwriting any earlier one.
  const origin = n.origin?.page ?? 0;
  if (pass !== null && n.children.length > 0 && origin !== 0 && pass.retain.has(origin)) {
    for (const i of moved) {
      const c = n.children[i]!.node!;
      if (childPages[i]!.page !== (c.origin?.page ?? 0)) pass.remap.set(origin, i, childPages[i]!);
    }
    // planDeferral counted exactly the entries this adds, so this is a logic error.
    if (pass.remap.size > pass.capacity) throw new Error("deferral plan overran the remap list");
    n.page = origin; // its page and, in an encrypted file, that page's tag
    n.tag = seal.codec === null ? undefined : n.origin!.tag;
    pass.retained++;
    pass.retainedIds.push(origin);
    return { page: origin, tag: n.origin!.tag ?? NO_TAG };
  }
  // Encode a leaf's records, spilling over-large values to overflow pages drawn from the same
  // allocator (free-list first, then high-water — large-values.md §12) and sealed into pages ahead of
  // the leaf. A dirty leaf may carry rows the lazy load left deferred (a sibling row's mutation
  // dirtied them), and an UPDATE's new row carries its unassigned large values deferred: each is
  // written from its stored bytes, and a deferred external value keeps its existing chain
  // (large-values.md §15) — no chain read, no decompression, no chain write. An INTERIOR node is the
  // record-free keys+children skeleton (v24) — no values, no chains.
  const take = (): number => alloc.take();
  let pageType = PAGE_LEAF;
  let payload: Uint8Array;
  if (n.children.length > 0) {
    pageType = PAGE_INTERIOR;
    payload = encodeInterior(n.keys, childPages, seal.cap);
  } else {
    const src = new ChainSource(paging, true, chains);
    payload =
      n.lazyBase !== undefined
        ? encodeLazyLeaf(n, colTypes, keyLen, seal, take, pages, src, memo)
        : encodeLeafPax(colTypes, keyLen, n.keys, n.vals, seal, take, pages, src, memo);
    for (const p of src.shared) shared.add(p);
  }
  if (payload.length > seal.cap.c) {
    throw engineError(
      "feature_not_supported",
      "a record larger than the per-row limit is not supported",
    );
  }
  const index = alloc.take();
  const { bytes, tag } = seal.page(index, pageType, 0, nodeLen(n), 0, NO_TAG, payload);
  n.page = index;
  n.tag = seal.codec === null ? undefined : tag;
  pages.push({ index, bytes });
  return { page: index, tag };
}

// loadEngine reconstructs a database from an on-disk image (inverse of toImage).
// Throws a structured data_corrupted (XX001) error for malformed input.
//
// B3 (bplus-reshape.md): the image becomes the engine's byte store — a MemoryBlockStore read
// through the SAME demand-paged loader, pager, and Packed leaf path as a file (one read path; the
// eager whole-image readTree loader is gone). The pool is PINNED (unbounded): an in-memory database
// is resident by definition (§5), so cacheBytes bounds only file-backed eviction and the observable
// default is unchanged.
// environment is the Environment the database resolves its referenced collations against and runs
// with (spec/design/environment.md); absent ⇒ a fresh empty one (§7).
export function loadEngine(
  image: Uint8Array,
  environment: Environment = new Environment(),
): Engine {
  if (image.length < 12) {
    throw engineError("data_corrupted", "image smaller than a meta header");
  }
  const dv = new DataView(image.buffer, image.byteOffset, image.byteLength);
  const pageSize = dv.getUint32(8, false);
  if (!pageSizeValid(pageSize) || image.length < pageSize * 2) {
    throw engineError("data_corrupted", "invalid page size");
  }
  const pager = Pager.fromStore(new MemoryBlockStore(image));
  const codec = runSync(unlockPagerSteps(pager, undefined, environment));
  return loadEnginePaged(new SharedPaging(pager, Number.MAX_SAFE_INTEGER, codec), environment);
}

// unlockPagerSteps learns from the meta slots whether the file is encrypted and, if it is, unlocks it
// with credential (spec/fileformat/encrypted.md §5, §9): the codec its paging context seals and opens
// pages with (null for a plaintext file). A plaintext file opened with a credential is 28P03, an
// encrypted one without 28P02, a credential that does not unwrap the data key 28P01. A host with no
// cryptography backend (the browser/OPFS worker) cannot open an encrypted file at all: 0A000 (§10).
// adoptHeldCodecSteps prepares pager to open with a page client's held codec (encrypted.md §14): the
// file must be encrypted (28P04 when it no longer is — checked first, since a file decrypted since may
// be smaller than an encrypted one can be), and the codec adopts its selected key-block copy, so a
// later credential change or backup starts from the file's current generation. The load then
// authenticates the meta under the held key (XX001 when it does not).
export function* adoptHeldCodecSteps(pager: Pager, codec: PageCodec): Steps<void> {
  const slot0 = yield* pager.readPageSteps(0);
  const slot1 = yield* pager.readPageSteps(1);
  const held = fileSuite(slot0, slot1);
  if (held === null) {
    throw engineError("data_corrupted", "no complete valid meta page");
  }
  if (held === 0) {
    throw engineError("stale_key", "the database is no longer encrypted; reopen it");
  }
  if (pager.pageSize < ENCRYPTED_MIN_PAGE_SIZE || pager.physicalPages() < FIRST_BODY_ENCRYPTED) {
    throw engineError("data_corrupted", "encrypted file too small for its key block");
  }
  const page2 = yield* pager.readPageSteps(2);
  const page3 = yield* pager.readPageSteps(3);
  codec.setKeyBlock(selectedKeyPage(page2, page3).slice(0, KEY_BLOCK_LEN));
}

// heldKeyStaleSteps reports whether a held key authenticates neither meta slot of the file under pager
// that parses: the promoting client's test that the owner rekeyed the file before it left (encrypted.md
// §14). False when no slot parses, so damage stays XX001.
export function* heldKeyStaleSteps(pager: Pager, codec: PageCodec): Steps<boolean> {
  let parsed = false;
  for (const slot of [0, 1]) {
    let raw: Uint8Array;
    let chain: { index: number; bytes: Uint8Array }[];
    try {
      raw = yield* pager.readPageSteps(slot);
      const meta = parseCommitMeta(raw, pager.pageSize, 0xffff_ffff);
      if (meta === null) continue;
      chain = yield* manifestChainSteps(meta, (p) => pager.readPageSteps(p));
    } catch {
      continue;
    }
    parsed = true;
    try {
      codec.verifyMeta(slot, raw, chain);
      return false;
    } catch {
      // Not under this slot's index.
    }
  }
  return parsed;
}

export function* unlockPagerSteps(
  pager: Pager,
  credential: Credential | undefined,
  environment: Environment,
): Steps<PageCodec | null> {
  if (pager.physicalPages() < 2) {
    // Too short for two meta slots: slot selection reports the corruption.
    if (credential === undefined) return null;
    throw engineError("data_corrupted", "no complete valid meta page");
  }
  const slot0 = yield* pager.readPageSteps(0);
  const slot1 = yield* pager.readPageSteps(1);
  const suite = fileSuite(slot0, slot1);
  // Neither slot is CRC-valid: the file declares no variant, so the credential is neither applicable
  // nor inapplicable. Slot selection reports the corruption (XX001).
  if (suite === null) return null;
  if (suite === 0) {
    if (credential !== undefined) {
      throw engineError(
        "credential_not_applicable",
        "a credential was given for a database that is not encrypted",
      );
    }
    return null;
  }
  if (!cryptoAvailable()) {
    throw engineError(
      "feature_not_supported",
      "encrypted databases are not supported on this host",
    );
  }
  if (credential === undefined) {
    throw engineError("credential_required", "the database is encrypted; a credential is required");
  }
  if (pager.pageSize < ENCRYPTED_MIN_PAGE_SIZE || pager.physicalPages() < 4) {
    throw engineError("data_corrupted", "encrypted file too small for its key block");
  }
  const page2 = yield* pager.readPageSteps(2);
  const page3 = yield* pager.readPageSteps(3);
  return yield* unlockCodecSteps(page2, page3, credential, environment.keyStream());
}

// newTempStorage builds a fresh per-domain storage Engine for a TEMP snapshot (temp-tables.md §6,
// bplus-reshape.md): a private in-RAM MemoryBlockStore read/written through the SAME pager + packed-leaf
// path as an in-memory database, with a PINNED (unbounded) pool — a temp domain is resident by
// definition (§5) — whose commits list their copy-on-write orphans on the in-RAM free list
// (incremental-reclaim.md §10), so they are reclaimed rather than leaked. It seeds the store
// with the empty from-scratch image exactly as an in-memory database does (loadEngine), so its pageCount
// starts past the meta slots. Zero file writes: this byte store is entirely separate from the main
// database file. Only its storage fields (paging/pageCount/freePages and the reclamation state) are
// used — its committed snapshot is unused, like the shared core's storage Engine (shared.ts).
// environment is the owning handle's (a temp domain uses its handle's environment — environment.md §3).
export function newTempStorage(pageSize: number, environment: Environment): Engine {
  const st = loadEngine(toImage(new Snapshot(environment, 0n), pageSize, 0n), environment);
  recordInitialPages(st);
  return st;
}

// recordInitialPages records the body pages of the empty image fresh scratch domain st was seeded with
// (incremental-reclaim.md §10). The domain's first snapshot is built empty, not loaded from this image,
// so its first commit orphans the image's body pages (the empty catalog tree) rather than finding them
// by a walk.
function recordInitialPages(st: Engine): void {
  const initial: number[] = [];
  for (let page = capFirstBody(st.paging!.cap()); page < st.pageCount; page++) initial.push(page);
  st.initial = initial;
  st.live = { live: initial.length };
}

// newScratchStorage builds a rebuild's scratch domain (DEK rotation and conversion, spec/fileformat/
// encrypted.md §12): a temp domain (newTempStorage) in the target layout, sealed under the throwaway
// codec when the target is encrypted.
export function newScratchStorage(
  pageSize: number,
  codec: PageCodec | null,
  environment: Environment,
): Engine {
  const image = toImage(new Snapshot(environment, 0n), pageSize, 0n, codec);
  const pager = Pager.fromStore(MemoryBlockStore.owning(image));
  const st = loadEnginePaged(new SharedPaging(pager, Number.MAX_SAFE_INTEGER, codec), environment);
  recordInitialPages(st);
  return st;
}

// newAttachedStorage builds a fresh, empty in-RAM storage Engine for a host-attached DATABASE-scoped
// in-memory database (spec/design/attached-databases.md §6) — the same recipe as newTempStorage (a
// MemoryBlockStore seeded with the empty from-scratch image, a pinned/unbounded pool, each commit's
// orphans listed), differing only in that its root is DATABASE-scoped (published into the core's
// attached roots and pinned by the cross-session watermark) rather than session-private. In Slice 1b
// every attachment is in-memory; a file-backed attachment (Slice 2) would open a FileBlockStore here.
export function newAttachedStorage(pageSize: number, environment: Environment): Engine {
  return newTempStorage(pageSize, environment);
}

// anySpillable reports whether any column type can spill out-of-line (large-values.md §12).
// anySpillableMasked is anySpillable restricted to the columns a query's touched set selects —
// the gate for the masked scan-units walk (cost.md §3 "The touched set"): if no TOUCHED column
// can spill, the whole walk yields zero and is skipped.
export function anySpillableMasked(colTypes: ColType[], mask: boolean[]): boolean {
  return colTypes.some((ty, i) => mask[i]! && isSpillable(ty));
}

export function anySpillable(colTypes: ColType[]): boolean {
  return colTypes.some(isSpillable);
}

// collectLeafOverflow walks a table's on-disk B+tree, reading each leaf and adding the overflow chain
// pages its records reference to `reached` (large-values.md §12). Only LEAVES own chains in v24 (an
// interior node is a record-free separator skeleton). Used only for tables with spillable columns
// during the paged-open free-list reconstruction; it decodes each leaf lazily and follows its chains
// by HEADERS only (chainPages — large-values.md §14), so opening a file never materializes or
// decompresses a large value. Only variable-width (spillable) columns can own a chain, so
// fixed-width regions are skipped entirely.
// collectLeafOverflowWith is the reachability walk's leaf-overflow collection over a page reader (a
// backup's walk, spec/design/page-service.md §9, reads through it too).
export function collectLeafOverflowWith(
  read: (page: number, tag: Uint8Array) => Uint8Array,
  pageIdx: number,
  colTypes: ColType[],
  reached: Set<number>,
  seen: Set<number>,
  depth: number,
  rootTag: Uint8Array = NO_TAG,
  tagLen = 0,
  remap: RemapState = new RemapState(),
): void {
  runSync(
    collectLeafOverflowSteps(
      (p, t) => ioSteps(() => read(p, t)),
      pageIdx,
      rootTag,
      tagLen,
      colTypes,
      reached,
      seen,
      depth,
      remap,
    ),
  );
}

// PageFetch reads the body page a (page, tag) pointer names — opened when the file is encrypted.
export type PageFetch = (page: number, tag: Uint8Array) => Steps<Uint8Array>;

function* collectLeafOverflowSteps(
  read: PageFetch,
  pageIdx: number,
  pageTag: Uint8Array,
  tagLen: number,
  colTypes: ColType[],
  reached: Set<number>,
  seen: Set<number>,
  depth: number,
  remap: RemapState,
): Steps<void> {
  if (seen.has(pageIdx)) throw engineError("data_corrupted", "B-tree page reached twice");
  seen.add(pageIdx);
  if (depth > MAX_TREE_DEPTH)
    throw engineError("data_corrupted", "B-tree deeper than any valid tree");
  const pg = parsePage(yield* read(pageIdx, pageTag));
  if (pg.pageType === PAGE_LEAF) {
    const fetch = read;
    const n = pg.itemCount;
    const dirs = parsePaxLeaf(pg.payload, n, colTypes);
    for (let c = 0; c < colTypes.length; c++) {
      if (fixedValueWidth(colTypes[c]!) !== null) continue;
      const tyref: TypeRef = { cols: colTypes, idx: c };
      const sp: Span = { buf: pg.payload, start: 0, end: 0 };
      for (let i = 0; i < n; i++) {
        if (!paxChainSpan(pg.payload, dirs, c, i, sp)) continue;
        // The value is discarded right after markChains (only its chain pages matter), so the
        // resolution handle is deliberately dead (null paging).
        const v = readValueLazy(tyref, sp.buf, sp.start, sp.end, null, tagLen);
        yield* markChainsSteps([v], fetch, tagLen, reached);
      }
    }
    return;
  }
  if (pg.pageType === PAGE_INTERIOR) {
    const ptr = 4 + tagLen;
    if ((ptr + 4) * pg.itemCount + ptr > pg.payload.length)
      throw engineError("data_corrupted", "B-tree interior item count overruns page");
    const cur = { pos: 0 };
    const cps: { page: number; tag: Uint8Array }[] = [];
    for (let i = 0; i < pg.itemCount + 1; i++) cps.push(readPointer(pg.payload, cur, tagLen));
    remap.resolve(pageIdx, cps); // Deferral (deferred-interior.md §9.3)
    for (const cp of cps)
      yield* collectLeafOverflowSteps(
        read,
        cp.page,
        cp.tag,
        tagLen,
        colTypes,
        reached,
        seen,
        depth + 1,
        remap,
      );
    return;
  }
  throw engineError("data_corrupted", "expected a B-tree node page");
}

// reachablePages collects every live catalog, tree and overflow page.
// Read GiST roots from the plan during a file commit, from the committed
// stores during a post-commit or forced in-memory compaction.
export function reachablePages(
  snap: Snapshot,
  paging: SharedPaging,
  catRoot: number,
  catTag: Uint8Array = NO_TAG,
): Set<number> {
  return runSync(reachablePagesSteps(snap, paging, catRoot, catTag));
}

// reachablePagesSteps is reachablePages over the write side's awaitable page read (ts-runtime.md
// §11.1): each page is awaited before the next pointer is followed.
export function* reachablePagesSteps(
  snap: Snapshot,
  paging: SharedPaging,
  _catRoot: number,
  _catTag: Uint8Array = NO_TAG,
  plannedGist?: ReadonlyMap<string, DiskGist>,
): Steps<Set<number>> {
  const reached = new Set<number>();
  const tagLen = paging.cap().tag;
  // The catalog tree is one of snap.stores, so the walk below covers its nodes and its entries'
  // overflow chains.
  // Table data trees + their live overflow chains.
  for (const st of snap.stores.values()) {
    const root = st.treeRoot();
    collectTreePages(root, reached);
    if (root !== null && root.page !== 0 && anySpillable(st.columnTypes())) {
      yield* collectLeafOverflowSteps(
        (p, t) => paging.readBodyPageSteps(p, t),
        root.page,
        root.tag ?? NO_TAG,
        tagLen,
        st.columnTypes(),
        reached,
        new Set<number>(),
        1,
        paging.remap(), // the committed generation's list (deferred-interior.md §9.3)
      );
    }
  }
  // Secondary/unique index trees (empty-payload, never spillable).
  for (const ist of snap.indexStores.values()) {
    collectTreePages(ist.treeRoot(), reached);
    if (!plannedGist && ist.diskGist !== null) yield* walkDiskGistSteps(ist.diskGist, {}, reached);
  }
  if (plannedGist)
    for (const tree of plannedGist.values()) yield* walkDiskGistSteps(tree, {}, reached);
  return reached;
}

// prefetchSnapshotSteps reads every on-disk page of snap's B+trees, GiST trees and the live
// overflow chains of its table leaves, through paging's awaitable read and keeps them opened in paging
// (SharedPaging.prefetchSteps), so the synchronous from-scratch serializer and a rekey's rebuild run
// without a read under an asynchronous codec or device (a storage rewrite on the OPFS host,
// spec/design/hosts.md §5.1). It holds the database's tree pages in memory until endPrefetch.
export function* prefetchSnapshotSteps(snap: Snapshot, paging: SharedPaging): Steps<void> {
  const tagLen = paging.cap().tag;
  const read: PageFetch = (p, t) => paging.prefetchSteps(p, t);
  const stores = [...snap.stores.values(), ...snap.indexStores.values()];
  for (const st of stores) {
    if (st.diskGist !== null) yield* walkDiskGistSteps(st.diskGist, { prefetch: true });
    const root = st.treeRoot();
    if (root === null || root.page === 0) continue;
    yield* prefetchTreeSteps(
      read,
      root.page,
      root.tag ?? NO_TAG,
      tagLen,
      new Set<number>(),
      1,
      paging.remap(),
    );
  }
  for (const st of snap.stores.values()) {
    const root = st.treeRoot();
    if (root === null || root.page === 0 || !anySpillable(st.columnTypes())) continue;
    yield* collectLeafOverflowSteps(
      read,
      root.page,
      root.tag ?? NO_TAG,
      tagLen,
      st.columnTypes(),
      new Set<number>(),
      new Set<number>(),
      1,
      paging.remap(),
    );
  }
}

// prefetchTreeSteps reads the B+tree node page pageIdx and, below an interior page, every child.
function* prefetchTreeSteps(
  read: PageFetch,
  pageIdx: number,
  pageTag: Uint8Array,
  tagLen: number,
  seen: Set<number>,
  depth: number,
  remap: RemapState,
): Steps<void> {
  if (seen.has(pageIdx)) throw engineError("data_corrupted", "B-tree page reached twice");
  seen.add(pageIdx);
  if (depth > MAX_TREE_DEPTH)
    throw engineError("data_corrupted", "B-tree deeper than any valid tree");
  const pg = parsePage(yield* read(pageIdx, pageTag));
  if (pg.pageType === PAGE_LEAF) return;
  if (pg.pageType !== PAGE_INTERIOR)
    throw engineError("data_corrupted", "expected a B-tree node page");
  const ptr = 4 + tagLen;
  if ((ptr + 4) * pg.itemCount + ptr > pg.payload.length)
    throw engineError("data_corrupted", "B-tree interior item count overruns page");
  const cur = { pos: 0 };
  const cps: { page: number; tag: Uint8Array }[] = [];
  for (let i = 0; i < pg.itemCount + 1; i++) cps.push(readPointer(pg.payload, cur, tagLen));
  remap.resolve(pageIdx, cps); // Deferral (deferred-interior.md §9.3)
  for (const cp of cps)
    yield* prefetchTreeSteps(read, cp.page, cp.tag, tagLen, seen, depth + 1, remap);
}

// unassignPages undoes incrementalImage's page assignment for a plan that will not be written, so the
// snapshot can be planned again (memory.md §8.3). pages is the discarded plan's writes.
//
// retained is the pages a deferring plan's retained interiors kept (deferred-interior.md §9.9): such a
// node is a dirty copy that took its origin's page, so undoing the plan returns it to dirty and visits
// the subtree below it, whose pages were assigned too.
export function unassignPages(
  snap: Snapshot,
  pages: { index: number; bytes: Uint8Array }[],
  retained: number[] = [],
): void {
  const assigned = new Set<number>(retained);
  for (const pg of pages) assigned.add(pg.index);
  for (const st of snap.stores.values()) unassignTreePages(st.treeRoot(), assigned);
  for (const ist of snap.indexStores.values()) unassignTreePages(ist.treeRoot(), assigned);
}

// unassignPartialPages undoes the assignments of a pass that stopped part way (ChainMiss). Assignment
// is post-order, so a dirty parent may still be page 0 above assigned children: unlike unassignPages it
// descends through unassigned nodes too.
function unassignPartialPages(
  snap: Snapshot,
  pages: { index: number; bytes: Uint8Array }[],
  retained: number[],
): void {
  const assigned = new Set<number>(retained);
  for (const pg of pages) assigned.add(pg.index);
  const visit = (n: PNode | null): void => {
    if (n === null) return;
    if (n.page !== 0) {
      if (!assigned.has(n.page)) return; // clean before the pass: its subtree is untouched
      n.page = 0;
      n.tag = undefined;
    }
    for (const c of n.children) if (c.node !== null) visit(c.node);
  };
  for (const st of snap.stores.values()) visit(st.treeRoot());
  for (const ist of snap.indexStores.values()) visit(ist.treeRoot());
}

// unassignTreePages clears the page ids a discarded plan assigned: a node whose id is in assigned was
// dirty before the plan, so it returns to page 0 and its resident children are visited; a node with
// any other id is clean and its subtree untouched.
function unassignTreePages(n: PNode | null, assigned: Set<number>): void {
  if (n === null || n.page === 0 || !assigned.has(n.page)) return;
  n.page = 0;
  n.tag = undefined;
  for (const c of n.children) if (c.node !== null) unassignTreePages(c.node, assigned);
}

// collectTreePages adds every node page of a resident B+tree to reached: an interior/leaf node's own
// set-once page, and each OnDisk child leaf's page (walked without faulting it — the page id is on the
// child ref). A page-0 node is a dirty node not yet persisted (never on a committed tree at compaction
// time); it is skipped so page 0 (a meta slot) is never marked.
export function collectTreePages(n: PNode | null, reached: Set<number>): void {
  if (n === null) return;
  if (n.page !== 0) reached.add(n.page);
  for (const c of n.children) {
    if (c.node === null)
      reached.add(c.page); // an OnDisk leaf: page id known without a fault
    else collectTreePages(c.node, reached);
  }
}

// readFreeList reads a persisted free-list (v25) by following the page_type 7 chain from head (meta
// offset 28) through the pager, collecting every free page index. head === 0 is an empty free-list. The
// inverse of the serialization in serializeFreeList; replaces the v24 reconstruct-on-open reachability
// walk (spec/fileformat/format.md *Reclamation*). chainOut, when given, receives the chain's own page
// ids in chain order (incremental-reclaim.md §3.1: the next commit orphans them).
function* readFreeListSteps(
  paging: SharedPaging,
  head: number,
  headTag: Uint8Array,
  pageCount: number,
  protectedPages: Set<number>,
  chainOut: number[] | null = null,
): Steps<number[]> {
  const free: number[] = [];
  const chain = new Set<number>();
  const cap = paging.cap();
  const first = capFirstBody(cap);
  let previous = first - 1;
  let tag = headTag;
  for (let p = head; p !== 0; ) {
    if (p < first || p >= pageCount || chain.has(p))
      throw engineError("data_corrupted", "invalid free-list chain");
    chain.add(p);
    chainOut?.push(p);
    const pg = parsePage(yield* paging.readBodyPageSteps(p, tag));
    if (pg.pageType !== PAGE_FREELIST)
      throw engineError("data_corrupted", "expected a free-list page");
    const link = chainContent(pg, cap.tag);
    if (pg.itemCount > Math.floor(link.content.length / 4))
      throw engineError("data_corrupted", "invalid free-list item count");
    const cur = { pos: 0 };
    for (let i = 0; i < pg.itemCount; i++) {
      const id = readU32(link.content, cur);
      if (id <= previous || id >= pageCount || protectedPages.has(id))
        throw engineError("data_corrupted", "invalid or protected free page");
      free.push(id);
      previous = id;
    }
    p = link.next;
    tag = link.nextTag;
  }
  for (const id of free)
    if (chain.has(id)) throw engineError("data_corrupted", "free-list page frees itself");
  return free;
}

// readFloorFreeSteps reads the free list of the floor — the newest durable meta (validated-cow.md §4)
// — from that meta's slot: the reuse restriction of a batch this engine did not start, which a
// page-service client's relaxed commit opened (page-service.md §6). The floor's free-list pages are
// never rewritten while the batch is pending (rule 3), so they still hold its list.
export function* readFloorFreeSteps(paging: SharedPaging): Steps<number[]> {
  const block = yield* paging.readPageSteps(paging.floorMetaSlot());
  const mt = parseCommitMeta(block, paging.pageSize(), 0xffff_ffff);
  if (mt === null || mt.txid !== paging.floorMetaTxid()) {
    throw engineError("data_corrupted", "the floor's meta slot does not hold the floor");
  }
  return yield* readFreeListSteps(paging, mt.freeListHead, mt.freeListTag, mt.pageCount, new Set());
}

// serializeFreeList serializes the full free-list `persist` (ascending — the pages dead at the new
// committed snapshot, including this commit's fresh orphans) into a page_type 7 chain (v25 —
// spec/fileformat/format.md *Free-list page*), and returns the chain pages, its head (0 when empty), the
// list actually persisted (persist minus the pages the chain occupies), and the new high-water.
//
// The chain's own pages are drawn from `safe` — the subset dead at the FALLBACK (prior) snapshot too
// (freeRemaining), so overwriting them this commit is torn-write-safe — NOT from the high-water, so
// persisting never grows the file. The high-water is extended only if `safe` is exhausted (rare: a large
// delete on a tight file). A free-list page is consumed here, so it never appears in the list it carries.
function serializeFreeList(
  persist: number[],
  safe: number[],
  seal: Sealer,
  next: number,
): {
  pages: { index: number; bytes: Uint8Array }[];
  head: number;
  headTag: Uint8Array;
  persisted: number[];
  newNext: number;
} {
  // Nothing worth persisting when it would take the whole list to hold itself (empty, or a lone page):
  // leave the residue in RAM, reclaimed at the next compaction (a bounded transient leak).
  if (persist.length < 2)
    return { pages: [], head: 0, headTag: NO_TAG, persisted: persist.slice(), newNext: next };
  const per = Math.max(1, Math.floor(capChain(seal.cap) / 4));
  // Draw free-list pages (from `safe`, then the high-water) until they hold every entry that then
  // remains. Each page drawn from `safe` also removes itself from what must be held (it is in persist),
  // so the loop converges; a high-water page adds a slot without shrinking the content.
  const flIds: number[] = [];
  let si = 0;
  let hw = next;
  let safeDrawn = 0;
  for (;;) {
    const content = persist.length - safeDrawn;
    if (Math.ceil(content / per) <= flIds.length) break;
    if (si < safe.length) {
      flIds.push(safe[si++]!);
      safeDrawn++;
    } else {
      if (hw >= 0xffff_ffff)
        throw engineError("program_limit_exceeded", "database page limit exceeded");
      flIds.push(hw++);
    }
  }
  const drawn = new Set(flIds.slice(0, safeDrawn));
  const persisted = persist.filter((p) => !drawn.has(p));
  // The chain is sealed last page first (encrypted.md §7), then listed in chain order.
  const pages: { index: number; bytes: Uint8Array }[] = [];
  let nextPage = 0;
  let nextTag = NO_TAG;
  for (let ci = flIds.length - 1; ci >= 0; ci--) {
    const lo = Math.min(ci * per, persisted.length);
    const hi = Math.min((ci + 1) * per, persisted.length);
    const chunk = persisted.slice(lo, hi);
    const payload = new Uint8Array(chunk.length * 4);
    const dv = new DataView(payload.buffer);
    for (let j = 0; j < chunk.length; j++) dv.setUint32(j * 4, chunk[j]!, false);
    const { bytes, tag } = seal.page(
      flIds[ci]!,
      PAGE_FREELIST,
      0,
      chunk.length,
      nextPage,
      nextTag,
      payload,
    );
    pages.push({ index: flIds[ci]!, bytes });
    nextPage = flIds[ci]!;
    nextTag = tag;
  }
  pages.reverse();
  return { pages, head: nextPage, headTag: nextTag, persisted, newNext: hw };
}

// The periodic reclamation trigger (format.md *Reclamation*; the constants are shared data,
// memory.md §8.4): the pages below the high-water that are not on the free list — live pages plus
// dead ones no list holds yet — exceed compact_min_pages and compact_growth × the live count at the
// last reclamation. The high-water alone never shrinks, so it cannot be the measure: once a file
// crossed 2× live it would stay there and every later commit would walk.
export function reclaimDue(pageCount: number, free: number, liveAtCompaction: number): boolean {
  const unlisted = pageCount - free;
  return unlisted > COMPACT_MIN_PAGES && unlisted > COMPACT_GROWTH * liveAtCompaction;
}

// trailingRun splits the sorted safe free pages at the start of their trailing run below the high-water:
// every page in [start, high) is in safe (format.md *Trailing truncation*). start === high when page
// high − 1 is not safe.
export function trailingRun(safe: number[], high: number): { below: number[]; start: number } {
  let start = high;
  let n = safe.length;
  while (n > 0 && safe[n - 1] === start - 1) {
    n--;
    start--;
  }
  return { below: safe.slice(0, n), start };
}

// planFreeList is the v25 durable-commit free-list plan, shared by the file commit paths (persist.ts
// persistImpl / commitDurableAttachment and the bare-engine file.ts persist). It runs IN-COMMIT (after
// the tree + catalog are written to the pager, before the meta), so the list it persists includes THIS
// commit's fresh orphans — without that, a short open→commit→close session would leak them forever (open
// no longer reconstructs the free-list, v25). COMPACT (periodic — high-water past ~2× the last live
// count, and no reader pins an older version): the persisted list is [2, pageCount) − reached.
// CARRY (otherwise): the persisted list is freeRemaining. Either way the chain pages come from freeRemaining. Returns the chain pages, head,
// the new free-list, the new high-water, and the live count to remember (unchanged when not compacting).
// incr is an incremental commit's plan (incremental-reclaim.md §3.2, incr_reclaim.ts): its orphans join
// the persisted list but never the safe pages this commit may draw from, and its leak trigger replaces
// the compact_growth rule.
export function* planFreeListSteps(
  snap: Snapshot,
  paging: SharedPaging,
  write: IncrementalWrite,
  liveAtCompaction: number,
  genTxid: bigint,
  ps: number,
  canReclaim: boolean,
  canReuse: boolean,
  pending: { index: number }[] = [],
  allowed: Set<number> | null = null,
  truncate = false,
  incr: IncrPlan | null = null,
): Steps<FreeListPlan> {
  const { freeRemaining, pageCount } = write;
  // liveAtCompaction=0 is the shared-mode orphan sentinel: a co-resident commit deliberately
  // persisted no reusable free list, so the first proven-alone commit must reconstruct regardless
  // of the ordinary periodic threshold.
  const due =
    incr !== null ? incr.due : reclaimDue(pageCount, freeRemaining.length, liveAtCompaction);
  const compact = canReclaim && (liveAtCompaction === 0 || due);
  let persistList = freeRemaining;
  if (incr !== null && !compact) persistList = mergeSorted(freeRemaining.slice(), incr.listed);
  let newLive = liveAtCompaction;
  let newGen = genTxid;
  if (compact) {
    reclaimWalks.count++;
    const reached = yield* reachablePagesSteps(
      snap,
      paging,
      write.rootPage,
      write.rootTag,
      write.diskGist,
    );
    newLive = reached.size;
    // A relaxed batch's pending pages are manifest dependencies the rebuilt list must exclude, though
    // they are not live (validated-cow.md §4 rule 4).
    for (const e of pending) reached.add(e.index);
    const free: number[] = [];
    for (let p = capFirstBody(paging.cap()); p < pageCount; p++) if (!reached.has(p)) free.push(p);
    persistList = free;
    newGen = snap.txid; // the recomputed list is proven dead at snap.txid (the §8 reuse gate)
  }
  // The free-list CHAIN pages overwrite in place, so they may only land on pages no live reader can
  // observe. freeRemaining is dead at the FALLBACK snapshot (torn-write-safe), but a reader pinned OLDER
  // than the free-list generation may still reference one of those pages (transactions.md §8) — the same
  // hazard as data-page reuse. When the watermark defers reuse the chain must grow the high-water instead
  // (empty `safe`), exactly as the data allocator does.
  // A pending batch reuses only pages free at its floor (validated-cow.md §4 rule 3).
  let safe = !canReuse
    ? []
    : allowed === null
      ? freeRemaining
      : freeRemaining.filter((p) => allowed.has(p));
  // Trailing truncation (format.md *Trailing truncation*): the safe pages that run up to the high-water
  // leave both lists, and the high-water starts below them. Only the file's owner (or an alone process)
  // truncates, and only against a durable floor (nothing pending, validated-cow.md §4); a page client's
  // delta never shrinks the high-water.
  let base = pageCount;
  if (truncate) {
    const run = trailingRun(safe, pageCount);
    if (run.start < pageCount) {
      safe = run.below;
      base = run.start;
      const k = run.start;
      persistList = persistList.filter((p) => p < k);
    }
  }
  // Joint allocation is monotone: reserve descriptor overflow pages first, then encode the free
  // list with those reservations removed. Growing the reservation can shrink the free-list chain,
  // so a final descriptor may have empty tail pages; never release/reallocate them in this trial.
  const seal = Sealer.of(ps, paging).stamped(snap.txid);
  const encrypted = capEncrypted(seal.cap);
  let manifestCount = 0;
  for (;;) {
    const reused = Math.min(manifestCount, safe.length);
    const manifestIds = safe.slice(0, reused);
    let next = base;
    for (let i = reused; i < manifestCount; i++) {
      if (next >= 0xffff_ffff)
        throw engineError("program_limit_exceeded", "database page limit exceeded");
      manifestIds.push(next++);
    }
    const reserved = new Set(manifestIds);
    // An asynchronous codec seals the chain through a session (crypto.ts SealSession).
    const s = yield* sealPassesSteps(seal.codec, () =>
      serializeFreeList(
        persistList.filter((p) => !reserved.has(p)),
        safe.slice(reused),
        seal,
        next,
      ),
    );
    const required = Math.ceil(
      Math.max(
        0,
        pending.length +
          write.pages.length +
          s.pages.length -
          manifestInlineCapacity(ps, encrypted),
      ) / manifestOverflowCapacity(ps),
    );
    if (required > manifestCount) {
      manifestCount = required;
      continue;
    }
    return {
      pages: s.pages,
      head: s.head,
      headTag: s.headTag,
      persisted: s.persisted,
      newPageCount: s.newNext,
      newLive,
      newGen,
      manifestIds,
      rebuilt: compact,
    };
  }
}

// reclaimWalks counts the reachability rebuilds of the free list, file and in-memory (test
// observability).
export const reclaimWalks = { count: 0 };

// FreeListPlan is a commit's free-list plan (planFreeListSteps).
export type FreeListPlan = {
  pages: { index: number; bytes: Uint8Array }[];
  head: number;
  // headTag is the free-list head's tag in an encrypted file (NO_TAG in plaintext).
  headTag: Uint8Array;
  persisted: number[];
  newPageCount: number;
  newLive: number;
  newGen: bigint;
  manifestIds: number[];
  // rebuilt is whether the commit rebuilt the free list by a reachability walk.
  rebuilt: boolean;
};

// loadEnginePaged opens a file-backed database demand-paged (spec/design/pager.md, P6.4b): it loads
// only the interior B-tree skeleton resident, leaving each leaf an OnDisk page faulted through the
// bounded buffer pool on access — so the resident set is bounded by the pool, not the file size. The
// inverse of an incremental commit, reading pages through the pager instead of a whole image. (This
// slice reads every leaf page once to count its rows for length; an O(skeleton) open needs a
// per-subtree row count in the format — a deferred follow-on, pager.md §6. Memory is already bounded.)
// environment is the handle's Environment: the file's referenced collations resolve against it
// (environment.md §3); absent ⇒ a fresh empty one (§7).
export function loadEnginePaged(
  paging: SharedPaging,
  environment: Environment = new Environment(),
): Engine {
  return loadEnginePagedAt(paging, environment, {});
}

// loadEnginePagedSteps is loadEnginePaged with every recovery read on the write side's awaitable page
// read (ts-runtime.md §11.1): an asynchronous open drives it with runAsync.
export function loadEnginePagedSteps(
  paging: SharedPaging,
  environment: Environment = new Environment(),
): Steps<Engine> {
  return loadEnginePagedAtSteps(paging, environment, {});
}

// LoadAt adjusts loadEnginePagedAt for a backup's walk (spec/design/page-service.md §9): meta names
// the version to load instead of the one recovery selects, and gist sees every GiST R-tree page the
// load reads. A load at a given meta leaves the engine's free list empty (an older version's free
// list may name pages a newer commit reused, which the pager's current recovery dependencies would
// misreport as corrupt) and leaves the pager's adopted commit untouched.
export type LoadAt = { meta?: CommitMeta; gist?: (page: number) => void };

export function loadEnginePagedAt(
  paging: SharedPaging,
  environment: Environment,
  at: LoadAt,
): Engine {
  return runSync(loadEnginePagedAtSteps(paging, environment, at));
}

export function* loadEnginePagedAtSteps(
  paging: SharedPaging,
  environment: Environment,
  at: LoadAt,
): Steps<Engine> {
  const pageSize = paging.pageSize();
  if (!pageSizeValid(pageSize)) {
    throw engineError("data_corrupted", "invalid page size");
  }
  if (at.meta !== undefined)
    return yield* loadAtMetaSteps(paging, environment, at.meta, null, new Set(), at);

  // Select the live meta from slots 0 and 1 (highest valid txid; the lone valid slot on a torn write),
  // read as individual blocks through the pager.
  const physicalPages = paging.physicalPages();
  const blocks = [yield* paging.readPageSteps(0), yield* paging.readPageSteps(1)];
  const codec = paging.codec();
  const candidates = blocks
    .map((bytes, slot) => ({ bytes, slot, meta: parseCommitMeta(bytes, pageSize, physicalPages) }))
    .filter(
      (candidate): candidate is { bytes: Uint8Array; slot: number; meta: CommitMeta } =>
        // A slot of the other variant is not a candidate of this file (encrypted.md §6; the unlock
        // already refused files whose valid slots disagree).
        candidate.meta !== null && (candidate.meta.suite !== 0) === (codec !== null),
    )
    .sort((a, b) => (a.meta.txid > b.meta.txid ? -1 : a.meta.txid < b.meta.txid ? 1 : 0));
  let selected: { bytes: Uint8Array; slot: number; meta: CommitMeta } | undefined;
  let protectedPages = new Set<number>();
  for (const candidate of candidates) {
    // The stamp window's floor is the other slot when it parses and is older (manifest-crc32.md
    // §2.1); otherwise it is unknown and the CRC is the only check.
    const sibling = parseCommitMeta(blocks[candidate.slot ^ 1]!, pageSize, physicalPages);
    const stamps =
      sibling !== null && sibling.txid < candidate.meta.txid
        ? { floor: sibling.txid, newest: candidate.meta.txid }
        : NO_STAMP_WINDOW;
    const validated =
      paging.cachedValidation(candidate.bytes) ??
      (yield* validateCommitMetaSteps(
        candidate.meta,
        pageSize,
        (p) => paging.readPageSteps(p),
        (indices) => paging.readWindowSteps(indices),
        stamps,
      ));
    if (validated !== null) {
      // An encrypted meta is authenticated after keyless selection; a CRC-valid meta that fails its
      // tag was tampered with — XX001, never a fallback (encrypted.md §6).
      if (codec !== null) {
        const chain = yield* manifestChainSteps(candidate.meta, (p) => paging.readPageSteps(p));
        try {
          yield* codec.verifyMetaSteps(candidate.slot, candidate.bytes, chain);
        } catch (error) {
          // A page client is served the meta without its slot; it authenticates under either slot
          // index (encrypted.md §14).
          if (!paging.trustsMeta()) throw error;
          yield* codec.verifyMetaSteps(candidate.slot ^ 1, candidate.bytes, chain);
        }
      }
      paging.cacheValidation(candidate.bytes, validated);
      selected = candidate;
      protectedPages = validated;
      break;
    }
  }
  if (selected === undefined) throw engineError("data_corrupted", "no valid meta page");
  const other = candidates.find(
    (candidate) => candidate.slot !== selected.slot && candidate.meta.txid === selected.meta.txid,
  );
  // A matching header alone cannot make the sibling the durability floor: its manifest must
  // also validate. Preserve the selected generation's protected pages and propagate host errors.
  const bothSlots =
    other !== undefined &&
    (paging.cachedValidation(other.bytes) ??
      (yield* validateCommitMetaSteps(
        other.meta,
        pageSize,
        (p) => paging.readPageSteps(p),
        (indices) => paging.readWindowSteps(indices),
      ))) !== null;
  const adopt = {
    bytes: selected.bytes,
    slot: selected.slot,
    bothSlots,
  };
  return yield* loadAtMetaSteps(paging, environment, selected.meta, adopt, protectedPages, at);
}

// loadAtMeta loads the catalog and interior skeleton the meta mt publishes. adopt is the selected
// meta slot (its bytes, its slot, and whether both fully validated slots carry its txid; null for a
// backup's load at a given meta, which reads no free list and adopts nothing into the pager).
function* loadAtMetaSteps(
  paging: SharedPaging,
  environment: Environment,
  mt: CommitMeta,
  adopt: { bytes: Uint8Array; slot: number; bothSlots: boolean } | null,
  protectedPages: Set<number>,
  at: LoadAt,
): Steps<Engine> {
  const pageSize = paging.pageSize();
  const cap = paging.cap();

  // Deferral (deferred-interior.md §9): the loaded generation's remap list redirects child pointers as
  // the skeleton is read. A selected generation becomes the committed one. A load at a given meta (a
  // backup's walk, adopt null) reads through that meta's list and leaves the committed state alone.
  const remap = mt.remap;
  if (adopt !== null) paging.setRemap(remap);
  const snap = new Snapshot(environment, mt.txid);
  // Every persisted host type reference binds to this environment's registration (host-types.md §9).
  const hostReg = environment.hostFunctions();
  // Bound before any store is registered, so every store takes this file's capacities (Snapshot
  // capFor); stores created in a LATER session bind this same pager at creation.
  snap.storePaging = paging;
  const statisticsExpected = new Map<string, readonly [number, number, number]>();
  const loadedViews: ViewDef[] = [];
  // v25: the free-list is read from the persisted chain (below), not reconstructed by a reachability
  // walk — so the catalog + skeleton load no longer tracks a reached set. The live-page count comes
  // from the meta (v34). Opening retains only the GiST root references.
  const live: LiveCount = { live: mt.livePages };
  // typesChecked records that every composite type registered so far has passed
  // validateCompositeTypes. A table resolves its column types as it is registered, so the types it
  // reaches must be known-present and acyclic first (composite.md §3).
  let typesChecked = true;
  // The domain entries (v58) read so far, erased together before the first entry after them.
  let pendingDomains: DomainType[] = [];
  // Index stores are keyed by index name alone, so a name may appear once across all tables.
  const indexNames = new Set<string>();
  // The catalog tree is read whole and handed to the entry loop below as one run of entries, each
  // body given back the fields its key carries (loadCatalogTreeSteps); a table's roots and row count
  // come from its state entry.
  const treeCat = yield* loadCatalogTreeSteps(
    paging,
    { page: mt.rootPage, tag: mt.rootTag },
    remap,
  );
  const payload = treeCat.payload;
  // The type directory (group 10) is resolved against the registry first: it sorts last, but every
  // table definition, composite type and domain references it (format.md *Load*). Those entries are
  // decoded before any is built, so the availability their references decide (a typmod, a class
  // rule's class) is final when the first table takes its column types.
  const dirLoad = TypeDirLoad.load(treeCat.directory, hostReg);
  const predecoded: (Table | CompositeType | DomainType | null)[] = [];
  for (let i = 0, start = 0; i < treeCat.items; i++) {
    const p = { pos: start + 1 };
    const kind = payload[start];
    start = treeCat.ends[i]!;
    let obj: Table | CompositeType | DomainType | null = null;
    if (kind === 0) obj = decodeTableEntry(payload, p, dirLoad);
    else if (kind === 1) obj = decodeCompositeTypeEntry(payload, p, dirLoad);
    else if (kind === 7) obj = decodeDomainEntry(payload, p, dirLoad);
    if (obj !== null && p.pos !== start)
      throw engineError(
        "data_corrupted",
        "a catalog entry's body is not the length its fields give",
      );
    predecoded.push(obj);
  }
  dirLoad.finish();
  const cur = { pos: 0 };
  for (let i = 0; i < treeCat.items; i++) {
    // Each body is consumed whole by its entry's decoder (format.md *Catalog*).
    if (i > 0 && cur.pos !== treeCat.ends[i - 1])
      throw engineError(
        "data_corrupted",
        "a catalog entry's body is not the length its fields give",
      );
    // Each catalog entry is kind-tagged (v9/v12): 1 = a composite-type entry (registered now; its
    // nested refs are validated after the full walk), 2 = a sequence entry (v12; self-contained,
    // registered directly — no two-pass), 0 = a table entry.
    const kind = readU8(payload, cur);
    if (kind === 7) {
      // A domain entry (v58): collected, then erased together once every domain is read (they lead
      // the stream after the enums, before any type or table names one).
      const d = predecoded[i] as DomainType;
      cur.pos = treeCat.ends[i]!;
      bindTypeHosts(hostReg, d.type);
      pendingDomains.push(d);
      continue;
    }
    if (kind !== 6 && pendingDomains.length > 0) {
      resolveLoadedDomains(snap, pendingDomains);
      pendingDomains = [];
    }
    if (kind === 6) {
      // An enum-type entry (v57): self-contained; loaded before every other entry, so each table
      // and composite field that names one resolves it.
      snap.putEnum(decodeEnumTypeEntry(payload, cur));
      continue;
    }
    if (kind === 1) {
      let ct = predecoded[i] as CompositeType;
      cur.pos = treeCat.ends[i]!;
      for (const f of ct.fields) bindTypeHosts(hostReg, f.type);
      if (snap.domain(ct.name) !== undefined) {
        throw engineError("data_corrupted", `type ${ct.name} is both a composite and a domain`);
      }
      ct = eraseLoadedFields(snap, ct);
      if (snap.enumType(ct.name) !== undefined) {
        throw engineError("data_corrupted", `type ${ct.name} is both a composite and an enum type`);
      }
      snap.putType(ct);
      typesChecked = false;
      continue;
    }
    if (kind === 2) {
      snap.putSequence(decodeSequenceEntry(payload, cur));
      continue;
    }
    if (kind === 3) {
      // A collation snapshot (v17): the baked .coll artifact + an is_default flag
      // (spec/design/collation.md §5); the default restores the per-database default.
      const { coll, isDefault } = decodeCollationEntry(payload, cur, environment);
      if (isDefault) snap.defaultCollation = coll.name;
      snap.collations.set(coll.name, coll);
      continue;
    }
    if (kind === 4) {
      decodeStatisticsEntry(payload, cur, snap, statisticsExpected);
      continue;
    }
    if (kind === 5) {
      // A view entry (v38): parsed now, validated once every table and view is registered (its
      // dependencies may name later entries).
      loadedViews.push(decodeViewEntry(payload, cur));
      continue;
    }
    if (kind !== 0) throw engineError("data_corrupted", "unknown catalog entry kind");
    const table = predecoded[i] as Table;
    cur.pos = treeCat.ends[i]!;
    for (const c of table.columns) {
      bindTypeHosts(hostReg, c.type);
      if (c.type.kind === "host" && c.default !== null) {
        c.default = bindHostDefault(typeHostEntry(c.type), c.default);
      }
    }
    eraseLoadedColumns(snap, table);
    // The table's roots and row count are its state entry's (format.md *Table state entry*).
    const st = treeCat.state.get(table.name);
    if (st === undefined || st.indexRoots.length !== table.indexes.length)
      throw engineError("data_corrupted", "table " + table.name + " has no matching state entry");
    const { root, rowCount, indexRoots } = st;
    // Every record stores at least one byte in some leaf — a key-directory entry, or a nonempty
    // stored key in a fixed-key tree (format.md "Leaf node") — so no table holds more rows than
    // the file has room for. Checking keeps a corrupt count from sizing work later.
    if (rowCount > BigInt(mt.pageCount) * BigInt(cap.c))
      throw engineError("data_corrupted", "table row count exceeds the file");
    if (!typesChecked) {
      snap.validateCompositeTypes();
      typesChecked = true;
    }
    for (const c of table.columns) {
      const r = compositeRefName(c.type);
      if (r !== null && snap.compositeType(r) === undefined)
        throw engineError(
          "data_corrupted",
          "table " + table.name + " references unknown type " + r,
        );
      const er = enumRefName(c.type);
      if (er !== null && snap.enumType(er) === undefined)
        throw engineError(
          "data_corrupted",
          "table " + table.name + " references unknown enum type " + er,
        );
    }
    if (snap.tables.has(table.name))
      throw engineError("data_corrupted", "duplicate table name " + table.name);
    for (const idx of table.indexes) {
      if (indexNames.has(idx.name))
        throw engineError("data_corrupted", "duplicate index name " + idx.name);
      indexNames.add(idx.name);
      if (idx.kind === "gist") bindGistOpclasses(table, idx);
    }
    const hasPK = pkIndices(table).length > 0;
    snap.putTable(table, pageSize);
    const store = snap.stores.get(table.name)!;
    store.attachPaging(paging);
    // The store resolved each column's ColType from the (types-first) catalog at putTable
    // (spec/design/composite.md §3).
    const colTypes = store.columnTypes();
    if (root.page !== 0) {
      // Reads only the interior spine — leaves stay OnDisk; the exact row count was restored from
      // the v28 catalog entry (spec/design/storage.md §6).
      const skeleton = yield* readSkeletonSteps(paging, root, colTypes, remap);
      store.setSkeleton(skeleton, rowCount);
      if (!hasPK) {
        // Rowids increase in key order. Deletes can leave gaps, so read
        // the last key instead of deriving it from the row count.
        let leaf = skeleton;
        while (leaf.children.length) {
          const child = leaf.children[leaf.children.length - 1]!;
          leaf =
            child.node ??
            (paging.writeSideAsync()
              ? yield* paging.faultLeafSteps(child.page, colTypes, child.tag ?? NO_TAG)
              : paging.faultLeaf(child.page, colTypes, child.tag ?? NO_TAG));
        }
        if (nodeLen(leaf) === 0)
          throw engineError("data_corrupted", "non-empty table tree holds no rows");
        // A rowid key is exactly an encoded i64, and the next rowid must still be one.
        const last = keyAt(leaf, nodeLen(leaf) - 1);
        const rowid = last.length === 8 ? decodeInt("i64", last) : null;
        if (rowid === null || rowid >= 0x7fff_ffff_ffff_ffffn)
          throw engineError("data_corrupted", "table rowid key out of range");
        store.bumpRowidTo(rowid + 1n);
      }
    }
    // The table's index trees (v5): zero-column demand-paged stores of entry keys
    // (spec/design/indexes.md §3); no spillable columns, so no overflow collection is
    // ever needed.
    for (let k = 0; k < table.indexes.length; k++) {
      const istore = TableStore.index(cap, table.indexes[k]!.kind);
      const iroot = indexRoots[k]!;
      if (iroot.page !== 0 && table.indexes[k]!.kind === "gist") {
        const idx = table.indexes[k]!;
        const tree = {
          root: iroot,
          ops: gistIndexOps(table, idx),
          paging,
          pageCount: mt.pageCount,
        };
        istore.installDiskGist(tree);
        // Physical backups and page-replay simulation request a complete inventory.
        if (at.gist !== undefined) yield* walkDiskGistSteps(tree, { page: at.gist });
        snap.indexStores.set(idx.name, istore);
        snap.gistRoots.set(idx.name, iroot);
        continue;
      }
      istore.attachPaging(paging);
      if (iroot.page !== 0) {
        istore.setSkeleton(yield* readSkeletonSteps(paging, iroot, [], remap), null);
      }
      snap.putIndexStore(table.indexes[k]!.name, istore);
    }
  }
  if (cur.pos !== payload.length)
    throw engineError("data_corrupted", "trailing bytes in the catalog tree's entries");
  if (treeCat.state.size !== snap.tables.size)
    throw engineError("data_corrupted", "a table state entry names no table");

  for (const [groupKey, counts] of statisticsExpected) {
    const separator = groupKey.lastIndexOf("\0");
    const tableKey = groupKey.slice(0, separator);
    const column = Number(groupKey.slice(separator + 1));
    const statistics = snap.columnStatistics(tableKey, column);
    if (
      statistics === undefined ||
      statistics.mcv.length !== counts[0] ||
      statistics.histogram.length !== counts[1] ||
      (statistics.terms?.entries.length ?? 0) !== counts[2]
    ) {
      throw engineError("data_corrupted", "incomplete statistics entry group");
    }
  }

  // Two-pass: validate the composite-type catalog (existence + acyclicity) — XX001 on a bad
  // reference (spec/design/composite.md §3).
  if (pendingDomains.length > 0) resolveLoadedDomains(snap, pendingDomains);
  snap.validateCompositeTypes();
  // Function definitions (v76), once every type a signature may name is in place and before any
  // stored expression that may call one is resolved.
  installLoadedFunctions(snap, treeCat.functions);
  // Operator, aggregate and cast definitions (v77), after the functions they name.
  installLoadedDefinitions(snap, treeCat.definitions);
  validateLoadedReferences(snap);
  // Every domain's erased base names an existing composite / enum (domain.md §7).
  for (const d of snap.domainsSorted()) {
    const r = compositeRefName(d.type);
    if (r !== null && snap.compositeType(r) === undefined) {
      throw engineError("data_corrupted", `domain ${d.name} names unknown type ${r}`);
    }
    const er = enumRefName(d.type);
    if (er !== null && snap.enumType(er) === undefined) {
      throw engineError("data_corrupted", `domain ${d.name} names unknown enum ${er}`);
    }
  }
  // Views (v38): structural checks only — the bodies are parsed, never planned (views.md §3).
  installViews(snap, loadedViews);
  // Bind eligible GiST roots to the loaded snapshot without reading their pages.
  snap.refreshGistTrees();
  adoptCatalogTree(snap, treeCat);

  const db = new Engine(environment);
  db.pageSize = pageSize;
  db.pageCount = mt.pageCount;
  // v25: load the free-list directly from the persisted chain (meta offset 28) — no reachability walk
  // (spec/fileformat/format.md *Reclamation*).
  if (adopt !== null) {
    db.freeChain = [];
    db.freePages = yield* readFreeListSteps(
      paging,
      mt.freeListHead,
      mt.freeListTag,
      mt.pageCount,
      protectedPages,
      db.freeChain,
    );
  }
  // Every persisted free page is dead at the committed version (the free-list is "as of" mt.txid), so its
  // reuse generation is mt.txid: at open oldest_live == committed and any later reader pins ≥ the committed
  // version, so reuse is safe (transactions.md §8, the free-list generation gate).
  db.freeGenTxid = mt.txid;
  // Seed the within-session compaction trigger with the live estimate (pageCount minus the free-list),
  // so the first commit after open does not compact spuriously (planFreeList).
  const estimate = mt.pageCount - db.freePages.length;
  if (estimate > 0) db.liveAtCompaction = estimate;
  db.live = live;
  if (adopt !== null) {
    // The next commit orphans this manifest-overflow chain. It enumerates
    // loaded GiST roots from live when it needs the old pages.
    const inc = newIncrState();
    inc.known = true;
    inc.manifestCount = mt.overflowCount;
    let id = mt.overflowHead;
    for (let i = 0; i < mt.overflowCount; i++) {
      const block = yield* paging.readPageSteps(id);
      inc.manifest.push(id);
      id = ((block[8]! << 24) | (block[9]! << 16) | (block[10]! << 8) | block[11]!) >>> 0;
    }
    // A reopen loses the held pages and a one-entry list: the dead pages it starts with unlisted.
    inc.tolerated = Math.max(
      0,
      mt.pageCount -
        capFirstBody(cap) -
        db.freePages.length -
        mt.livePages -
        db.freeChain.length -
        mt.overflowCount,
    );
    db.incr = inc;
  }
  db.committed = snap;
  db.paging = paging;
  // The floor slot (validated-cow.md §4): the selected slot, or txid & 1 when both slots carry it.
  if (adopt !== null) {
    paging.adoptCommit(
      mt.txid,
      metaChecksum(adopt.bytes),
      mt.dirtyCount !== 0,
      adopt.slot,
      adopt.bothSlots,
    );
  }
  return db;
}

// Restore the selected classes after domain erasure and before installing the tree. Host
// dependencies follow the key positions, including repeated columns. Native keys have no entry.
function bindGistOpclasses(table: Table, index: IndexDef): void {
  const deps = index.opclassDeps ?? [];
  let pos = 0;
  for (const key of index.keys) {
    const ty = gistKeyType(table.columns, key);
    if (ty.kind !== "host" || !ty.layout.gist) continue;
    const dep = deps[pos++];
    if (dep === undefined || ty.entry === null || !sigEqual(dep.type, ty.entry)) {
      throw engineError("data_corrupted", "GiST key has no matching host opclass dependency");
    }
    key.gistName = dep.opclass;
  }
  if (pos !== deps.length) {
    throw engineError("data_corrupted", "GiST opclass dependency has no corresponding key");
  }
}

// validateLoadedReferences checks the catalog facts that need resolved types or other entries, which
// decodeTableEntry cannot see one entry at a time: primary-key and plain B-tree index columns are
// keyable, GIN and GiST index columns have an operator class (a GIN index exactly one), a foreign key
// names a loaded parent's PK or UNIQUE column set with same-typed columns (constraints.md §6.2), and
// an exclusion constraint matches a GiST index of its own table. The engine never writes a file that
// breaks these, and the executor relies on them, so a violation is data_corrupted (storage.md §7).
// Tables are visited in name byte order so the reported violation is deterministic.
function validateLoadedReferences(snap: Snapshot): void {
  const names = [...snap.tables.keys()].sort(compareTextC);
  for (const name of names) {
    const t = snap.tables.get(name)!;
    const colTypes = snap.stores.get(name)!.columnTypes();
    for (const o of t.pk) {
      if (!colTypeKeyable(colTypes[o]!))
        throw engineError(
          "data_corrupted",
          "primary key column of table " + t.name + " is not keyable",
        );
    }
    for (const idx of t.indexes) {
      if (idx.kind === "btree") {
        for (const key of idx.keys) {
          if (key.kind === "column" && !colTypeKeyable(colTypes[key.column]!))
            throw engineError("data_corrupted", "index " + idx.name + " column is not keyable");
        }
      }
      if (idx.kind === "gist") {
        for (const key of idx.keys) {
          const ty = gistKeyType(t.columns, key);
          // A host column always decodes its bounds (u16 len ‖ bytes); whether the host provides its
          // opclass routines is a per-handle verdict (host-types.md §9).
          if (
            !(ty.kind === "range" || (ty.kind === "host" && ty.layout.gist) || isGistScalarType(ty))
          )
            throw engineError(
              "data_corrupted",
              "GiST index " + idx.name + " column has no operator class",
            );
        }
      }
      if (idx.kind !== "gin") continue;
      if (idx.keys.length === 0 || idx.keys.length > 32)
        throw engineError(
          "data_corrupted",
          "GIN index " + idx.name + " has " + idx.keys.length + " key columns",
        );
      const deps = idx.opclassDeps ?? [];
      let hostCols = 0;
      for (const key of idx.keys) {
        const ty = key.kind === "column" ? t.columns[key.column]!.type : null;
        if (ty !== null && ty.kind === "host" && !typeIsJsonb(ty)) {
          // A host type's own GIN opclass (v88): recorded as an opclass dependency, which names the
          // column's type; the class must be one an opclass may key.
          if (!hostGistClass(HOST_CLASS_OF_CODE.get(ty.layout.classCode)))
            throw engineError(
              "data_corrupted",
              "GIN index " + idx.name + " column has no operator class",
            );
          const dep = deps[hostCols];
          if (dep === undefined || ty.entry === null || !sigEqual(dep.type, ty.entry))
            throw engineError(
              "data_corrupted",
              "GIN index " + idx.name + " host column has no opclass dependency",
            );
          hostCols++;
          continue;
        }
        if (key.kind !== "column" || !termEligible(colTypes[key.column]!))
          throw engineError(
            "data_corrupted",
            "GIN index " + idx.name + " column has no operator class",
          );
      }
      if (hostCols !== deps.length)
        throw engineError(
          "data_corrupted",
          "GIN index " + idx.name + " has an opclass dependency for no column",
        );
    }
    for (const fk of t.fks) {
      const parent = snap.tables.get(fk.refTable);
      if (parent === undefined)
        throw engineError(
          "data_corrupted",
          "foreign key " + fk.name + " references a missing table",
        );
      for (let i = 0; i < fk.refColumns.length; i++) {
        const o = fk.refColumns[i]!;
        if (o >= parent.columns.length)
          throw engineError("data_corrupted", "invalid foreign-key referenced column ordinal");
        if (!fkTypesComparable(t.columns[fk.columns[i]!]!.type, parent.columns[o]!.type))
          throw engineError(
            "data_corrupted",
            "foreign key " + fk.name + " pairs columns of incomparable types",
          );
      }
      const refSet = sortedUnique(fk.refColumns);
      const matches =
        (parent.pk.length > 0 && sameSet(sortedUnique(parent.pk), refSet)) ||
        parent.indexes.some((ix) => {
          const cols = indexColumnOrdinals(ix);
          return ix.unique && cols !== null && sameSet(sortedUnique(cols), refSet);
        });
      if (!matches)
        throw engineError(
          "data_corrupted",
          "foreign key " + fk.name + " does not reference a unique key",
        );
    }
    // A whole GiST index can reference host functions in expressions (v90) and exclusion
    // operators (v87).
    for (const idx of t.indexes) {
      if (
        idx.kind !== "gist" ||
        idx.predicate !== undefined ||
        (idx.hostDeps ?? []).length === 0 ||
        idx.keys.some((k) => k.kind === "expr")
      )
        continue;
      const backs = t.exclusions.some(
        (ex) => ex.index === idx.name && ex.elements.some((el) => el.op === "host"),
      );
      if (!backs)
        throw engineError(
          "data_corrupted",
          "a non-btree index cannot have host-function dependencies",
        );
    }
    for (const ex of t.exclusions) {
      // The backing index is a GiST index (gist.md §7) or, for EXCLUDE USING btree (v45, §7.2), a
      // NON-unique ordered index whose every operator is =.
      const backing = t.indexes.find(
        (idx) =>
          idx.name === ex.index && (idx.kind === "gist" || (idx.kind === "btree" && !idx.unique)),
      );
      if (backing === undefined)
        throw engineError(
          "data_corrupted",
          "exclusion constraint " + ex.name + " has no backing GiST or btree index",
        );
      const btree = backing.kind === "btree";
      // The probe pairs each element's operator with the backing index's column bound, so the two
      // must name the same columns in order, each with the operator its type supports (gist.md §7).
      const cols = indexColumnOrdinals(backing);
      const matches =
        cols !== null &&
        cols.length === ex.elements.length &&
        ex.elements.every((el, i) => {
          const ty = t.columns[el.column]!.type;
          // v87: a host operator needs a column whose type keys its own GiST opclass, over
          // (type, type).
          if (el.op === "host") {
            return (
              el.column === cols[i] &&
              !btree &&
              ty.kind === "host" &&
              ty.layout.gist &&
              ty.entry !== null &&
              el.right !== undefined &&
              sigEqual(el.right, ty.entry)
            );
          }
          return (
            el.column === cols[i] &&
            (el.op === "overlaps" ? !btree && ty.kind === "range" : btree || isGistScalarType(ty))
          );
        });
      if (!matches)
        throw engineError(
          "data_corrupted",
          "exclusion constraint " + ex.name + " does not match its backing GiST index",
        );
    }
  }
}

// MAX_TREE_DEPTH bounds the recursion of the on-disk tree walks. A tree only grows a level when its
// root splits, so with u32 page ids a tree the engine writes stays far shallower than this; a deeper
// chain is misdirected pointers, and following it would overflow the native stack before a seen set
// caught a repeat (JS stacks are far shallower than Go's growable ones).
export const MAX_TREE_DEPTH = 256;

// readSkeleton reads a table's on-disk B-tree (rooted at root) into a demand-paged skeleton: interior
// nodes resident, every leaf left OnDisk (faulted on first access). It does not compute a row count;
// the caller installs the exact v28 catalog count alongside the skeleton (spec/design/storage.md
// §6). A table whose root is itself a single leaf has no
// interior parent to hold an OnDisk reference, so the root leaf is faulted resident
// (spec/design/pager.md §1/§4).
export function* readSkeletonSteps(
  paging: SharedPaging,
  root: TreeRef,
  colTypes: ColType[],
  remap: RemapState,
): Steps<PNode> {
  const child = (yield* readSkeletonNodeSteps(
    paging,
    root.page,
    root.tag,
    new Set<number>(),
    1,
    remap,
  )).child;
  if (child.node !== null) return child.node;
  const tag = child.tag ?? NO_TAG;
  return paging.writeSideAsync()
    ? yield* paging.faultLeafSteps(child.page, colTypes, tag)
    : paging.faultLeaf(child.page, colTypes, tag);
}

// readSkeletonNode resolves one B+tree node into a Child WITHOUT reading the leaf level. A leaf page
// yields an OnDisk child — its bytes are not read here at all; the parent hands down the page id and
// the leaf faults on first access. An interior page yields a resident child — the record-free
// separators + children skeleton (v24) — with its children resolved.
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
// rebalance code relies on. depth is this node's level from the root (MAX_TREE_DEPTH).
function* readSkeletonNodeSteps(
  paging: SharedPaging,
  pageIdx: number,
  pageTag: Uint8Array,
  seen: Set<number>,
  depth: number,
  remap: RemapState,
): Steps<{ child: Child; height: number }> {
  if (depth > MAX_TREE_DEPTH)
    throw engineError("data_corrupted", "B-tree deeper than any valid tree");
  const tagLen = paging.cap().tag;
  const nodeTag = tagLen === 0 ? undefined : pageTag;
  const pg = parsePage(yield* paging.readBodyPageSteps(pageIdx, pageTag));
  if (pg.pageType === PAGE_LEAF) {
    return { child: onDiskRef(pageIdx, nodeTag), height: 1 };
  }
  if (pg.pageType === PAGE_INTERIOR) {
    if (seen.has(pageIdx))
      throw engineError("data_corrupted", "B-tree interior page reached twice");
    seen.add(pageIdx);
    const n = pg.itemCount;
    // n+1 child pointers plus an n-entry separator directory must fit the payload; checking first
    // keeps a corrupt count from sizing the arrays below.
    const ptr = 4 + tagLen;
    if ((ptr + 4) * n + ptr > pg.payload.length)
      throw engineError("data_corrupted", "B-tree interior item count overruns page");
    const cur = { pos: 0 };
    // Child pointers precede the separator directory (format.md "Interior node").
    const childPtrs: { page: number; tag: Uint8Array }[] = [];
    for (let i = 0; i < n + 1; i++) childPtrs.push(readPointer(pg.payload, cur, tagLen));
    // Deferral (deferred-interior.md §9.3): this page's remap entries redirect its slots.
    remap.resolve(pageIdx, childPtrs);
    // v24: the record-free routing skeleton — an end-offset separator directory + key blob.
    // Separators carry no values, so no lazy decode and no chains to mark.
    const keys = readSeparators(pg.payload, cur, n);
    // Resolve the first child to classify the level, then avoid reading leaf siblings. A leaf
    // sibling that is not a leaf is caught when it faults (decodeLeafNode).
    const first = yield* readSkeletonNodeSteps(
      paging,
      childPtrs[0]!.page,
      childPtrs[0]!.tag,
      seen,
      depth + 1,
      remap,
    );
    const childrenAreLeaves = first.child.node === null;
    const children: Child[] = [first.child];
    for (let i = 1; i < childPtrs.length; i++) {
      if (childrenAreLeaves) {
        // A leaf sibling — not read at open.
        children.push(onDiskRef(childPtrs[i]!.page, tagLen === 0 ? undefined : childPtrs[i]!.tag));
        continue;
      }
      const next = yield* readSkeletonNodeSteps(
        paging,
        childPtrs[i]!.page,
        childPtrs[i]!.tag,
        seen,
        depth + 1,
        remap,
      );
      if (next.height !== first.height)
        throw engineError("data_corrupted", "B-tree leaves at unequal depths");
      children.push(next.child);
    }
    return {
      child: residentRef({ keys, vals: [], weights: [], children, page: pageIdx, tag: nodeTag }),
      height: first.height + 1,
    };
  }
  throw engineError("data_corrupted", "expected a B-tree node page");
}

// readSeparators reads a v24 interior node's separator keys: the N-entry end-offset directory then
// the key blob, cur at the directory's first byte (spec/fileformat/format.md "Interior node"). Keys
// are copied out of the borrowed page slice.
function readSeparators(payload: Uint8Array, cur: Cursor, n: number): Uint8Array[] {
  const ends: number[] = [];
  for (let i = 0; i < n; i++) ends.push(readU32(payload, cur));
  const blob = cur.pos;
  const keys: Uint8Array[] = [];
  let prev = 0;
  for (const e of ends) {
    if (e < prev || blob + e > payload.length) {
      throw engineError("data_corrupted", "interior separator directory out of range");
    }
    keys.push(payload.slice(blob + prev, blob + e));
    prev = e;
  }
  cur.pos = blob + prev;
  return keys;
}

// metaPage encodes one v34 meta slot, including inline commit-descriptor entries and a CRC32 over
// the entire page except its own field. Bootstrap images omit the descriptor and seed both slots;
// incremental durable commits publish their descriptor in the alternate slot. livePages is the exact
// live page count (spec/design/memory.md §8.7).
// tags, when set, makes it the encrypted variant's meta (spec/fileformat/encrypted.md §6): the suite
// and its reserve at offsets 6/7, the catalog root's and the free-list head's tags at 64 and 80, and
// the inline manifest from 96 — unsealed; the commit's codec seals it for the slot it is written to.
export function metaPage(
  pageSize: number,
  txid: bigint,
  root: number,
  pageCount: number,
  freeListHead: number,
  livePages: number,
  manifest?: CommitManifest,
  tags?: { root: Uint8Array; freeList: Uint8Array },
): Uint8Array {
  const p = new Uint8Array(pageSize);
  const dv = new DataView(p.buffer);
  p[0] = 0x4a; // 'J'
  p[1] = 0x45; // 'E'
  p[2] = 0x44; // 'D'
  p[3] = 0x42; // 'B'
  dv.setUint16(4, FORMAT_VERSION, false);
  if (tags !== undefined) {
    p[6] = 1; // suite: XAES-256-GCM pages (encrypted.md §1)
    p[7] = 40; // reserved_bytes: nonce ‖ tag
    p.set(tags.root, 64);
    p.set(tags.freeList, 80);
  }
  dv.setUint32(8, pageSize, false);
  dv.setBigUint64(12, txid, false);
  dv.setUint32(20, root, false);
  dv.setUint32(24, pageCount, false);
  dv.setUint32(28, freeListHead, false); // v25: the persisted free-list head (0 = empty)
  dv.setUint32(56, livePages, false); // v34: the exact live page count (memory.md §8.7)
  writeManifestMeta(p, manifest, tags !== undefined);
  return p;
}

// checkCatalogTextLengths: a table's stored expression texts — column DEFAULTs, CHECKs, expression
// index keys, partial-index predicates — carry u16 lengths, so a longer one is 0A000 (catalog
// entries may span pages, so nothing else catches it).
function checkCatalogTextLengths(snap: Snapshot): void {
  const tooLong = (t: string): boolean => t.length > 0xffff / 3 && UTF8.encode(t).length > 0xffff;
  for (const table of snap.tablesSorted()) {
    const long =
      table.columns.some((c) => c.defaultExpr !== null && tooLong(c.defaultExpr.exprText)) ||
      table.checks.some((c) => tooLong(c.exprText)) ||
      table.indexes.some(
        (ix) =>
          ix.keys.some((k) => k.kind === "expr" && tooLong(k.exprText)) ||
          (ix.predicate !== undefined && tooLong(ix.predicate.exprText)),
      );
    if (long) {
      throw engineError(
        "feature_not_supported",
        `a stored expression of table ${table.name} is longer than 65535 bytes`,
      );
    }
  }
}

// makePage is a body page's full pageSize bytes (header + payload, zero-padded). toImage
// copies it into the image; an incremental commit pwrites it directly (file.ts). Single-sources the
// page byte layout.
// Exported for the lazy-record white-box test (lazy_inline_values.test.ts); the barrel is unaffected.
export function makePage(
  ps: number,
  pageType: number,
  itemCount: number,
  nextPage: number,
  payload: Uint8Array,
  stamp = 0,
): Uint8Array {
  const p = new Uint8Array(ps);
  const dv = new DataView(p.buffer);
  p[0] = pageType;
  dv.setUint16(2, stamp, false); // the stale-page stamp (manifest-crc32.md §2.1), under the checksum
  dv.setUint32(4, itemCount, false);
  dv.setUint32(8, nextPage, false);
  p.set(payload, PAGE_HEADER);
  // The per-page checksum (v7) is computed last, over every byte but its own field at [12,16).
  dv.setUint32(12, pageCrc(p), false);
  return p;
}

// Page is a parsed page: header fields + a borrowed payload slice.
// flags is header byte 1: 0 on every page (v56; parsePage rejects anything else).
type Page = {
  pageType: number;
  flags: number;
  itemCount: number;
  nextPage: number;
  payload: Uint8Array;
};

// parsePage parses one standalone page block (header + payload). The single-block reader the
// demand-paged loader and fault path use (a page read through the pager is exactly one block).
export function parsePage(block: Uint8Array): Page {
  if (block.length < PAGE_HEADER)
    throw engineError("data_corrupted", "page shorter than its header");
  const dv = new DataView(block.buffer, block.byteOffset, block.byteLength);
  // Verify the per-page checksum (v7) before trusting any header field (format.md *Page header*).
  if (pageCrc(block) !== dv.getUint32(12, false)) {
    throw engineError("data_corrupted", "page checksum mismatch (corrupted page)");
  }
  // page_flags is reserved on every page type (format.md *Page header*, v56).
  if (block[1] !== 0) throw engineError("data_corrupted", "reserved page flags set");
  return {
    pageType: block[0]!,
    flags: block[1]!,
    itemCount: dv.getUint32(4, false),
    nextPage: dv.getUint32(8, false),
    payload: block.subarray(PAGE_HEADER),
  };
}

// decodeLeafNode decodes a single leaf page block into a resident node, for the demand-paging fault
// path (spec/design/pager.md §4; paging.ts faultLeaf). block is one page; page is its page id, stamped
// on the node so a later incremental commit keeps it clean. Weights are recomputed from the value
// codec... decoding is LAZY (large-values.md §14): an external/compressed value becomes an
// unfetched reference — no chain read, no decompression — resolved later only for the columns a
// query touches. Each weight is the bytes the record occupies on the page (exactly the writer's
// recordSize).
// One leaf column region's parsed shape (format.md "Leaf node"). All offsets index the page payload
// unless noted; value bytes are read in place where the page holds them, so the lazy decoder's
// zero-copy view still references the shared page block.
//
// A "fixed" region is a null bitmap + dense untagged slots for a plain (kind 0) region; an elided key
// column's values are bytes of the keys, and a base-plus-offsets region's (kind 1, or kind 6 with its
// exceptions' bodies stored whole) are its base plus narrow offsets (`lazy` says which, `src`/`bw`
// how). Every form is read in place (paxFixedSpan).
// A "var" region is an end-offset directory + tagged spans (NULL = a zero-length span); with `codes`
// set it is a dictionary (kind 2): the directory and spans are the entries', and value i is entry
// payload[codes + i].
// An "arr" region is packed integer arrays (kind 4): NULL-ness and span lengths come from the count
// bytes, and a value is decoded alone when read (paxArrSpan).
export type FixedRegion = {
  kind: "fixed";
  width: number;
  bitmap: number; // payload offset of the null bitmap, or -1 for a column that is never NULL (elided)
  body: number; // plain: payload offset of slot 0; bits: payload offset of the value bitmap
  // 0 plain, 1 elided (src = the column's key offset), 2 base plus offsets, kind 1 or 6 (src = the
  // base's offset), 3 bits, kind 7 (leaf_bits.ts; width 1).
  // Every form is read in place (paxFixedSpan); nothing is rebuilt.
  lazy: 0 | 1 | 2 | 3;
  src: number;
  bw: number; // kinds 1 and 6: the offset width
  // kinds 1 and 6: the base as its high and low 32 bits (high is 0 below 8 bytes), and offset 0's
  // offset.
  baseHi: number;
  baseLo: number;
  offs: number;
  // kind 6: where its exceptions are (null for kind 1 and every other form).
  pf: PforRegion | null;
};

// A kind 6 region's exceptions (leaf_pfor.ts), read in place: e exception rows (u16, ascending) at
// payload offset rows and their e bodies at bodies. Bit b of the 64-bit bucket mask (maskLo holds
// buckets 0–31, maskHi 32–63) is set when some exception row r has r >>> shift === b, so a row in a
// clear bucket is no exception without a search. A resident leaf holds one such object per kind 6
// region (PFOR_OBJECT_BYTES).
type PforRegion = {
  e: number;
  rows: number;
  bodies: number;
  maskLo: number;
  maskHi: number;
  shift: number;
};
type VarRegion = { kind: "var"; ends: number; body: number; codes: number };
type ArrRegion = {
  kind: "arr";
  w: number; // element width
  counts: number; // payload offset of the N count bytes
  total: number; // sum of non-NULL counts
  bits: number;
  data: number; // payload offset of the packed elements
  // starts[k] is the element index at which row ARR_INDEX_ROWS·k's elements start, built at the
  // parse, so a row's array is decoded alone (paxArrSpan) and nothing else is rebuilt.
  starts: Uint32Array;
};

// How many rows one entry of a packed-array region's row index covers.
const ARR_INDEX_ROWS = 16;
type RegionDir = FixedRegion | VarRegion | ArrRegion;

// A parsed PAX (column-major) leaf's directories (format.md "Leaf node").
type PaxDirs = {
  n: number;
  keyBlob: number; // payload offset where the stored keys start
  keyEnd: number; // payload offset of the N-entry key end-offset directory (absent with keyLen)
  keyLen: number; // the one length of every key (fixed_key), else 0
  // prefix is the bytes every key shares (key_prefix), else null: the key blob then holds the keys
  // without it. Keys are compared prefix-aware (paxCompareKey); a full key is built only for the
  // reader that asks for one (paxKey), never kept by the leaf.
  prefix: Uint8Array | null;
  regions: RegionDir[]; // K regions, in declaration order
  colDir: number; // payload offset of the column directory: the key section is payload[0, colDir)
  end: number; // colStart[K]: the payload's content length
};

// Read entry i from a validated big-endian u16 end-offset directory retained in the immutable page.
function paxDirEnd(payload: Uint8Array, directory: number, i: number): number {
  const p = directory + i * 2;
  return (payload[p]! << 8) | payload[p + 1]!;
}

// The byte codes of a dictionary column start here in the retained payload.
// Plain columns have no codes. Spans themselves still come from PackedLeaf.span.
export function dictionaryCodes(p: PackedLeaf, c: number): number {
  const r = (p.dirs as PaxDirs).regions[c];
  return r?.kind === "var" ? r.codes : -1;
}

function paxU16(payload: Uint8Array, cur: Cursor, end: number): number {
  if (cur.pos + 2 > end) throw engineError("data_corrupted", "PAX leaf directory overruns page");
  const v = (payload[cur.pos]! << 8) | payload[cur.pos + 1]!;
  cur.pos += 2;
  return v;
}

// Bound the directory once, then validate every end offset in place.
// Equal ends represent empty spans and are valid.
function paxDirectory(
  payload: Uint8Array,
  cur: Cursor,
  end: number,
  count: number,
  error: string,
  minSpan = 0,
): number {
  const limit = cur.pos + count * 2;
  if (limit > end) throw engineError("data_corrupted", "PAX leaf directory overruns page");
  let prev = 0;
  for (let p = cur.pos; p < limit; p += 2) {
    const next = (payload[p]! << 8) | payload[p + 1]!;
    if (next < prev) throw engineError("data_corrupted", error);
    if (next - prev < minSpan)
      throw engineError("data_corrupted", "PAX leaf key too short for its key column");
    prev = next;
  }
  cur.pos = limit;
  return prev;
}

// Immutable schema facts are shared across faults. A schema change installs
// a new column array. Never cache page-specific validation or offsets here.
type LeafColumns = {
  refs: TypeRef[];
  widths: (number | null)[];
  keyNeed: number;
  forColumns: boolean[];
  numeric: boolean[];
};
const leafColumns = new WeakMap<ColType[], LeafColumns>();

function columnsForLeaf(cols: ColType[]): LeafColumns {
  let facts = leafColumns.get(cols);
  if (facts === undefined) {
    const widths = cols.map(fixedValueWidth);
    let keyNeed = 0;
    for (let i = 0; i < cols.length; i++) {
      const ty = cols[i]!;
      if (ty.kind === "scalar" && isElided(ty) && widths[i] !== null)
        keyNeed = Math.max(keyNeed, ty.keyAt! - 1 + widths[i]!);
    }
    facts = {
      refs: cols.map((_, idx) => ({ cols, idx })),
      widths,
      keyNeed,
      forColumns: cols.map(forEligible),
      numeric: cols.map(
        (ty) =>
          ty.kind === "scalar" &&
          (ty.fixedDec !== undefined
            ? ty.fixedDec.width !== 16 && ty.fixedDec.scale >= 0
            : isInteger(ty.scalar)),
      ),
    };
    leafColumns.set(cols, facts);
  }
  return facts;
}

// parsePaxLeaf decodes a v52 PAX leaf payload's directories (format.md "Leaf node"). Column regions
// are validated contiguous, in order, and within the payload; a malformed directory, a reserved
// flags bit or region kind, a kind on a column it does not apply to, a dictionary code out of range,
// or a region whose extent disagrees with its kind is data_corrupted here, at the page parse — a
// region rebuilt lazily is still checked now. The page body is zero-padded to the page size, so the
// authoritative content end is colStart[K], not payload.length.
function parsePaxLeaf(
  payload: Uint8Array,
  n: number,
  colTypes: ColType[],
  facts = columnsForLeaf(colTypes),
): PaxDirs {
  const k = colTypes.length;
  const len = payload.length;
  const cur = { pos: 0 };
  if (len < 1) throw engineError("data_corrupted", "PAX leaf payload is empty");
  const lflags = payload[cur.pos++]!;
  if ((lflags & ~(LEAF_FLAG_FIXED_KEY | LEAF_FLAG_PREFIX)) !== 0)
    throw engineError("data_corrupted", "PAX leaf flags has a reserved bit set");
  let keyLen = 0;
  if ((lflags & LEAF_FLAG_FIXED_KEY) !== 0) {
    keyLen = paxU16(payload, cur, len);
    if (keyLen === 0) throw engineError("data_corrupted", "PAX leaf fixed key length is zero");
  }
  let prefix: Uint8Array | null = null;
  if ((lflags & LEAF_FLAG_PREFIX) !== 0) {
    const pl = paxU16(payload, cur, len);
    if (pl === 0 || cur.pos + pl > len || (keyLen > 0 && pl >= keyLen))
      throw engineError("data_corrupted", "PAX leaf key prefix length is invalid");
    prefix = payload.subarray(cur.pos, cur.pos + pl);
    cur.pos += pl;
  }
  const kp = prefix === null ? 0 : prefix.length;
  const keyEnd = cur.pos;
  let prev = 0;
  if (keyLen > 0) {
    if (keyLen < facts.keyNeed)
      throw engineError("data_corrupted", "PAX leaf key too short for its key column");
    prev = n * (keyLen - kp);
  } else {
    // Validate all elided columns during the existing directory walk.
    prev = paxDirectory(
      payload,
      cur,
      len,
      n,
      "PAX leaf key directory not ascending",
      facts.keyNeed - kp,
    );
  }
  const keyBlob = cur.pos;
  cur.pos = keyBlob + prev;
  if (cur.pos > len) throw engineError("data_corrupted", "PAX leaf key blob overruns page");
  const colDir = cur.pos;
  const colRegions = colDir + (k + 1) * 2;
  const colCur = { pos: colDir };
  let start = paxU16(payload, colCur, len);
  if (start !== colRegions)
    throw engineError("data_corrupted", "PAX leaf column directory start mismatch");
  const regions = new Array<RegionDir>(k);
  const bm = Math.ceil(n / 8);
  for (let c = 0; c < k; c++) {
    const end = paxU16(payload, colCur, len);
    if (start > end || end > len)
      throw engineError("data_corrupted", "PAX leaf column region out of range");
    const ty = colTypes[c]!;
    const width = facts.widths[c] ?? null;
    if (isElided(ty) && ty.kind === "scalar" && width !== null) {
      if (start !== end)
        throw engineError("data_corrupted", "PAX leaf key column has a stored region");
      const at = ty.keyAt! - 1;
      regions[c] = {
        kind: "fixed",
        width,
        bitmap: -1,
        body: 0,
        lazy: 1,
        src: at,
        bw: 0,
        baseHi: 0,
        baseLo: 0,
        offs: 0,
        pf: null,
      };
      continue;
    }
    if (start >= end) throw engineError("data_corrupted", "PAX leaf column region is empty");
    const rkind = payload[start]!;
    const p = start + 1;
    if (width !== null) {
      if (rkind === REGION_BITS && bitEligible(ty)) {
        // A bool column as bits (leaf_bits.ts), read in place: the null bitmap, the value bitmap.
        const bad = bitsRegionError(payload, p, end, n);
        if (bad !== null) throw engineError("data_corrupted", bad);
        regions[c] = {
          kind: "fixed",
          width,
          bitmap: p,
          body: p + bm,
          lazy: 3,
          src: 0,
          bw: 0,
          baseHi: 0,
          baseLo: 0,
          offs: 0,
          pf: null,
        };
      } else if (rkind === REGION_FOR && facts.forColumns[c]) {
        // Base plus offsets: the bitmap, the base at the column's width, the offset width, N offsets.
        const base = p + bm;
        if (base + width + 1 > end)
          throw engineError("data_corrupted", "PAX leaf narrow region overruns its extent");
        const bw = payload[base + width]!;
        if ((bw !== 0 && bw !== 1 && bw !== 2 && bw !== 4) || bw >= width)
          throw engineError("data_corrupted", "PAX leaf narrow region offset width is invalid");
        if (base + width + 1 + n * bw !== end)
          throw engineError("data_corrupted", "PAX leaf narrow region extent mismatch");
        regions[c] = {
          kind: "fixed",
          width,
          bitmap: p,
          body: 0,
          lazy: 2,
          src: base,
          bw,
          baseHi: width > 4 ? beUintN(payload, base, width - 4) : 0,
          baseLo: width > 4 ? beUintN(payload, base + width - 4, 4) : beUintN(payload, base, width),
          offs: base + width + 1,
          pf: null,
        };
      } else if (rkind === REGION_PFOR && facts.forColumns[c]) {
        // Base plus offsets with exceptions: the bitmap, the base, the offset width, the exception
        // count E, E rows (u16, ascending, present), E whole bodies, then N offsets (the exceptions'
        // zero).
        const bad = "PAX leaf narrow region with exceptions is malformed";
        const base = p + bm;
        if (base + width + 2 > end) throw engineError("data_corrupted", bad);
        const bw = payload[base + width]!;
        const e = payload[base + width + 1]!;
        const rows = base + width + 2;
        const offs = rows + e * (width + 2);
        if (
          (bw !== 0 && bw !== 1 && bw !== 2 && bw !== 4) ||
          bw >= width ||
          e < 1 ||
          e > PFOR_MAX_K ||
          offs + n * bw !== end
        )
          throw engineError("data_corrupted", bad);
        let shift = 0;
        while ((n - 1) >> shift >= 64) shift++;
        let maskLo = 0;
        let maskHi = 0;
        let prev = -1;
        for (let k = 0; k < e; k++) {
          const i = (payload[rows + 2 * k]! << 8) | payload[rows + 2 * k + 1]!;
          if (i <= prev || i >= n || (payload[p + (i >> 3)]! & (0x80 >> (i % 8))) !== 0)
            throw engineError("data_corrupted", bad);
          for (let b = 0; b < bw; b++) {
            if (payload[offs + i * bw + b] !== 0) throw engineError("data_corrupted", bad);
          }
          prev = i;
          const bucket = i >> shift;
          if (bucket < 32) maskLo |= 1 << bucket;
          else maskHi |= 1 << (bucket - 32);
        }
        regions[c] = {
          kind: "fixed",
          width,
          bitmap: p,
          body: 0,
          lazy: 2,
          src: base,
          bw,
          baseHi: width > 4 ? beUintN(payload, base, width - 4) : 0,
          baseLo: width > 4 ? beUintN(payload, base + width - 4, 4) : beUintN(payload, base, width),
          offs,
          pf: { e, rows, bodies: rows + 2 * e, maskLo, maskHi, shift },
        };
      } else if (rkind === 0) {
        const body = p + bm;
        if (body + n * width !== end)
          throw engineError("data_corrupted", "PAX leaf fixed region extent mismatch");
        regions[c] = {
          kind: "fixed",
          width,
          bitmap: p,
          body,
          lazy: 0,
          src: 0,
          bw: 0,
          baseHi: 0,
          baseLo: 0,
          offs: 0,
          pf: null,
        };
      } else {
        throw engineError("data_corrupted", "PAX leaf region kind is invalid for its column");
      }
    } else if (rkind === REGION_DICT && stringPayload(ty)) {
      // A dictionary: the entry count, the entries' end offsets and bytes, then N one-byte codes.
      const dc = { pos: p };
      const d = paxU16(payload, dc, end);
      if (d === 0 || d > 256)
        throw engineError("data_corrupted", "PAX leaf dictionary entry count is invalid");
      const ends = dc.pos;
      const vprev = paxDirectory(
        payload,
        dc,
        end,
        d,
        "PAX leaf dictionary directory not ascending",
      );
      const codes = dc.pos + vprev;
      if (codes + n !== end)
        throw engineError("data_corrupted", "PAX leaf dictionary region extent mismatch");
      for (let i = 0; i < n; i++) {
        if (payload[codes + i]! >= d)
          throw engineError("data_corrupted", "PAX leaf dictionary code out of range");
      }
      regions[c] = { kind: "var", ends, body: dc.pos, codes };
    } else if (rkind === REGION_ARR && arrElemWidth(ty) !== 0) {
      // Packed integer arrays: N count bytes, the base, the bit width, the packed elements.
      const w = arrElemWidth(ty);
      if (p + n + w + 1 > end)
        throw engineError("data_corrupted", "PAX leaf packed-array region overruns its extent");
      const starts = new Uint32Array(Math.ceil(n / ARR_INDEX_ROWS));
      let total = 0;
      for (let i = 0; i < n; i++) {
        if (i % ARR_INDEX_ROWS === 0) starts[i / ARR_INDEX_ROWS] = total;
        const cnt = payload[p + i]!;
        if (cnt !== 255) total += cnt;
      }
      const bits = payload[p + n + w]!;
      const data = p + n + w + 1;
      if (bits > 8 * w || data + Math.ceil((total * bits) / 8) !== end)
        throw engineError("data_corrupted", "PAX leaf packed-array region extent mismatch");
      regions[c] = { kind: "arr", w, counts: p, total, bits, data, starts };
    } else if (rkind === 0) {
      const vc = { pos: p };
      const vprev = paxDirectory(payload, vc, end, n, "PAX leaf value directory not ascending");
      if (vc.pos + vprev !== end)
        throw engineError("data_corrupted", "PAX leaf variable region extent mismatch");
      regions[c] = { kind: "var", ends: p, body: vc.pos, codes: -1 };
    } else {
      // Kinds 3 and 5 are reserved; any other kind, or a kind on a column it does not apply to.
      throw engineError("data_corrupted", "PAX leaf region kind is invalid for its column");
    }
    start = end;
  }
  return { n, keyBlob, keyEnd, keyLen, prefix, regions, colDir, end: start };
}

// paxSuffixLo / paxSuffixHi bound stored key i within the payload: the key, or the key without the
// leaf's shared prefix.
function paxSuffixLo(payload: Uint8Array, d: PaxDirs, i: number): number {
  if (d.keyLen > 0) return d.keyBlob + i * (d.keyLen - (d.prefix === null ? 0 : d.prefix.length));
  return d.keyBlob + (i === 0 ? 0 : paxDirEnd(payload, d.keyEnd, i - 1));
}

function paxSuffixHi(payload: Uint8Array, d: PaxDirs, i: number): number {
  if (d.keyLen > 0)
    return d.keyBlob + (i + 1) * (d.keyLen - (d.prefix === null ? 0 : d.prefix.length));
  return d.keyBlob + paxDirEnd(payload, d.keyEnd, i);
}

// paxKeyLen is key i's full length, without rebuilding it.
function paxKeyLen(payload: Uint8Array, d: PaxDirs, i: number): number {
  if (d.keyLen > 0) return d.keyLen;
  return (
    (d.prefix === null ? 0 : d.prefix.length) +
    paxSuffixHi(payload, d, i) -
    paxSuffixLo(payload, d, i)
  );
}

// Key i: a span of the payload, or — when the page stores a shared prefix — a key built for the
// caller (the leaf keeps no rebuilt keys).
function paxKey(payload: Uint8Array, d: PaxDirs, i: number): Uint8Array {
  const lo = paxSuffixLo(payload, d, i);
  const hi = paxSuffixHi(payload, d, i);
  if (lo > hi || hi > payload.length)
    throw engineError("data_corrupted", "PAX leaf key directory out of range");
  if (d.prefix === null) return payload.subarray(lo, hi);
  const kp = d.prefix.length;
  const key = new Uint8Array(kp + hi - lo);
  key.set(d.prefix, 0);
  key.set(payload.subarray(lo, hi), kp);
  return key;
}

// paxCompareKey is compareBytes(paxKey(i), probe) without building key i: the probe is compared with
// the shared prefix, then with the stored suffix, in place.
function paxCompareKey(payload: Uint8Array, d: PaxDirs, i: number, probe: Uint8Array): number {
  const prefix = d.prefix!;
  const kp = prefix.length;
  const plen = probe.length;
  const head = plen < kp ? plen : kp;
  for (let b = 0; b < head; b++) {
    const x = prefix[b]!;
    const y = probe[b]!;
    if (x !== y) return x < y ? -1 : 1;
  }
  if (plen < kp) return 1; // key i extends the probe
  const lo = paxSuffixLo(payload, d, i);
  const len = paxSuffixHi(payload, d, i) - lo;
  const rest = plen - kp;
  const m = len < rest ? len : rest;
  for (let b = 0; b < m; b++) {
    const x = payload[lo + b]!;
    const y = probe[kp + b]!;
    if (x !== y) return x < y ? -1 : 1;
  }
  return len === rest ? 0 : len < rest ? -1 : 1;
}

// paxSearchPrefixed binary-searches a prefixed leaf's keys for key: the probe is compared with the
// prefix once, then with the stored suffixes, so a lookup does not rebuild the keys.
function paxSearchPrefixed(
  payload: Uint8Array,
  d: PaxDirs,
  key: Uint8Array,
): { index: number; found: boolean } {
  const prefix = d.prefix!;
  const kp = prefix.length;
  const klen = key.length;
  const head = klen < kp ? klen : kp;
  for (let i = 0; i < head; i++) {
    const a = key[i]!;
    const b = prefix[i]!;
    // The probe differs from every key within the prefix: it sorts before all of them or after.
    if (a !== b) return { index: a < b ? 0 : d.n, found: false };
  }
  if (klen < kp) return { index: 0, found: false };
  // Each stored suffix is compared in place with the probe's bytes after the prefix.
  const restLen = klen - kp;
  const fixed = d.keyLen > 0 ? d.keyLen - kp : 0;
  // Verify a direct slot for consecutive keys before falling back to
  // binary search. Neither density nor a particular key type is required.
  if (d.n >= 8 && fixed > 0 && fixed <= 4 && fixed === restLen) {
    let delta = 0;
    for (let j = 0; j < fixed; j++) {
      delta = delta * 256 + key[kp + j]! - payload[d.keyBlob + j]!;
    }
    if (delta >= 0 && delta < d.n) {
      const at = d.keyBlob + delta * fixed;
      let j = 0;
      while (j < fixed && payload[at + j] === key[kp + j]) j++;
      if (j === fixed) return { index: delta, found: true };
    }
  }
  let lo = 0;
  let hi = d.n;
  while (lo < hi) {
    const mid = (lo + hi) >> 1;
    let at: number;
    let len: number;
    if (fixed > 0) {
      at = d.keyBlob + mid * fixed;
      len = fixed;
    } else {
      at = paxSuffixLo(payload, d, mid);
      len = paxSuffixHi(payload, d, mid) - at;
    }
    const m = len < restLen ? len : restLen;
    let cmp = 0;
    for (let i = 0; i < m; i++) {
      const a = payload[at + i]!;
      const b = key[kp + i]!;
      if (a !== b) {
        cmp = a < b ? -1 : 1;
        break;
      }
    }
    if (cmp === 0) {
      if (len === restLen) return { index: mid, found: true };
      cmp = len < restLen ? -1 : 1;
    }
    if (cmp < 0) lo = mid + 1;
    else hi = mid;
  }
  return { index: lo, found: false };
}

// paxFixedSpan sets out to fixed-width value i's untagged body, read in place: a view of the payload
// (a plain slot, or an elided key column's bytes of the key or the shared prefix), of BIT_BODIES (a
// bit region's value, leaf_bits.ts), or bytes built into
// scratch (at least 16 bytes; valid until it is next written) for a base-plus-offsets value and for an
// elided value that crosses the shared prefix's end. A NULL's span is never read.
function paxFixedSpan(
  payload: Uint8Array,
  d: PaxDirs,
  r: FixedRegion,
  i: number,
  out: Span,
  scratch: Uint8Array,
): void {
  const w = r.width;
  if (r.lazy === 0) {
    out.buf = payload;
    out.start = r.body + i * w;
    out.end = out.start + w;
    return;
  }
  if (r.lazy === 3) {
    // A bit: its one-byte body, a view of the shared constant bodies.
    const b = bitAt(payload, r.body, i);
    out.buf = BIT_BODIES;
    out.start = b;
    out.end = b + 1;
    return;
  }
  if (r.lazy === 2) {
    if (r.pf !== null) {
      const at = pfBody(payload, w, r.pf, i);
      if (at >= 0) {
        // An exception's body, stored whole.
        out.buf = payload;
        out.start = at;
        out.end = at + w;
        return;
      }
    }
    // The base plus the offset, at the column's width (the writers keep the low w bytes).
    const bw = r.bw;
    const off = bw === 0 ? 0 : beUintN(payload, r.offs + i * bw, bw);
    if (w <= 4) {
      putBEUintN(scratch, 0, w, r.baseLo + off);
    } else {
      let lo = r.baseLo + off;
      let hi = r.baseHi;
      if (lo >= 0x1_0000_0000) {
        lo -= 0x1_0000_0000;
        hi = (hi + 1) % 2 ** (8 * (w - 4));
      }
      putBEUintN(scratch, 0, w - 4, hi);
      putBEUintN(scratch, w - 4, 4, lo);
    }
    out.buf = scratch;
    out.start = 0;
    out.end = w;
    return;
  }
  fixedKeySpan(payload, paxSuffixLo(payload, d, i), d.prefix, r.src, w, out, scratch);
}

// A fixed-width body in a key. Borrow either span unless the shared
// prefix ends inside the body, in which case join just those bytes.
function fixedKeySpan(
  payload: Uint8Array,
  lo: number,
  prefix: Uint8Array | null,
  at: number,
  w: number,
  out: Span,
  scratch: Uint8Array,
): void {
  const kp = prefix?.length ?? 0;
  if (at >= kp) {
    out.buf = payload;
    out.start = lo + at - kp;
  } else if (at + w <= kp) {
    out.buf = prefix!;
    out.start = at;
  } else {
    // Joined byte by byte: no view is allocated per value.
    const head = kp - at;
    for (let b = 0; b < head; b++) scratch[b] = prefix![at + b]!;
    for (let b = head; b < w; b++) scratch[b] = payload[lo + b - head]!;
    out.buf = scratch;
    out.start = 0;
  }
  out.end = out.start + w;
}

// Borrow one secondary key at a time for an exact index fold. The caller
// validates the tags and total width before reading the operand.
export class IndexKeyReader {
  private prefix: Uint8Array = EMPTY_BYTES;
  private payload: Uint8Array = EMPTY_BYTES;
  private lo = 0;
  private readonly body: Span = { buf: this.payload, start: 0, end: 0 };

  open(n: PNode, i: number): number {
    const p = storedLeaf(n, i);
    if (!p) {
      this.payload = n.keys[i]!;
      this.lo = 0;
      this.prefix = EMPTY_BYTES;
      return this.payload.length;
    }
    const d = p.dirs as PaxDirs;
    const slot = storedIndex(n, i);
    this.payload = p.payload;
    this.prefix = d.prefix ?? EMPTY_BYTES;
    this.lo = paxSuffixLo(p.payload, d, slot);
    return this.prefix.length + paxSuffixHi(p.payload, d, slot) - this.lo;
  }

  byte(at: number): number {
    const kp = this.prefix.length;
    return at < kp ? this.prefix[at]! : this.payload[this.lo + at - kp]!;
  }

  integer(at: number, ty: ScalarType, width: number, desc: boolean): number | bigint {
    fixedKeySpan(this.payload, this.lo, this.prefix, at, width, this.body, FIXED_SPAN_SCRATCH);
    const { buf, start } = this.body;
    const x = fixedSlotNum(buf, start, width);
    // DESC stores the bitwise complement. Its inverse can cross the
    // safe-integer boundary even when the encoded value fits.
    const n = desc ? -x - 1 : x;
    if (Number.isSafeInteger(n)) return n;
    const wide = decodeIntAt(ty, buf, start);
    return desc ? ~wide : wide;
  }
}

// pfBody is the payload offset of row i's body in a kind 6 region of width w whose exceptions are
// pf, or -1 when row i is not an exception: a clear bucket answers at once, else the rows are
// searched.
function pfBody(payload: Uint8Array, w: number, pf: PforRegion, i: number): number {
  const b = i >>> pf.shift;
  if ((((b < 32 ? pf.maskLo : pf.maskHi) >>> (b & 31)) & 1) === 0) return -1;
  const rows = pf.rows;
  let lo = 0;
  let hi = pf.e;
  while (lo < hi) {
    const m = (lo + hi) >> 1;
    if (((payload[rows + 2 * m]! << 8) | payload[rows + 2 * m + 1]!) < i) lo = m + 1;
    else hi = m;
  }
  if (lo < pf.e && ((payload[rows + 2 * lo]! << 8) | payload[rows + 2 * lo + 1]!) === i) {
    return pf.bodies + lo * w;
  }
  return -1;
}

// paxForValue is present value i of a base-plus-offsets region (not one of its exceptions), built from
// its integer: the value readInlineBody decodes from the body base + offset, with no bytes written.
// A body is a sign-flipped i16 / i32 / i64 / date / timestamp / fixed-width numeric slot. null for an
// 8-byte value whose magnitude is 2^53 or more, which the caller reads through the body's bytes.
function paxForValue(ty: ColType, r: FixedRegion, payload: Uint8Array, i: number): Value | null {
  const x = paxForNum(r, payload, i);
  if (Number.isNaN(x)) return null;
  if (ty.kind === "scalar" && ty.fixedDec !== undefined) {
    const v = decimalValue(Decimal.fromUnscaledNumber(x, ty.fixedDec.scale));
    return ty.host !== undefined ? slotDecimal(ty.host, v) : v;
  }
  if (ty.kind === "scalar" && ty.host !== undefined) {
    return hostForValue(ty.host, ty.scalar === "bytes", r.width, x);
  }
  return intValue(BigInt(x));
}

// hostForValue is a host column's value from the signed integer x its base-plus-offsets slot holds: an
// integer class's as that integer, a bytes(2|4|8) class's (bytes, the use's class — layout-classes.md
// §13.7 7i) as the big-endian bytes of the slot's unsigned image (x plus the sign-flip bias —
// host-types.md §8).
function hostForValue(e: HostTypeEntry, bytes: boolean, w: number, x: number): Value {
  // An integer class's value; a built-in's stored range checked (time's, XX001).
  if (!bytes) return storedIntValueOf(e, BigInt(x));
  const body = new Uint8Array(w);
  let u = BigInt(x) + (1n << BigInt(8 * w - 1));
  for (let k = w - 1; k >= 0; k--) {
    body[k] = Number(u & 0xffn);
    u >>= 8n;
  }
  return hostValueOf(e, body);
}

// paxForNum is present value i of a base-plus-offsets region (not one of its exceptions) as the
// signed integer its body holds, or NaN for an 8-byte value whose magnitude is 2^53 or more.
function paxForNum(r: FixedRegion, payload: Uint8Array, i: number): number {
  const bw = r.bw;
  const at = r.offs + i * bw;
  const off =
    bw === 0
      ? 0
      : bw === 1
        ? payload[at]!
        : bw === 2
          ? (payload[at]! << 8) | payload[at + 1]!
          : ((payload[at]! << 24) |
              (payload[at + 1]! << 16) |
              (payload[at + 2]! << 8) |
              payload[at + 3]!) >>>
            0;
  let x: number;
  if (r.width === 4) {
    // Mod 2^32 by ToUint32 (baseLo + off is below 2^33, exact).
    x = ((r.baseLo + off) >>> 0) - 0x80000000;
  } else if (r.width === 2) {
    x = ((r.baseLo + off) & 0xffff) - 0x8000;
  } else if (r.width < 4) {
    x = ((r.baseLo + off) % 2 ** (8 * r.width)) - 2 ** (8 * r.width - 1);
  } else {
    // The low and high 32-bit halves, the carry by hand; the sign-flipped high half within ±2^21
    // keeps the value below 2^53 in magnitude, exact in a number.
    let lo = r.baseLo + off;
    let hi = r.baseHi;
    if (lo >= 0x1_0000_0000) {
      lo -= 0x1_0000_0000;
      hi = (hi + 1) % 0x1_0000_0000;
    }
    x = safeSlot64(hi, lo);
  }
  return x;
}

// Undo the sign bias before combining the two words. Number.isSafeInteger
// also rejects the one unsafe value with a signed high word of -2^21.
function safeSlot64(hi: number, lo: number): number {
  const n = (hi - 0x80000000) * 0x1_0000_0000 + lo;
  return Number.isSafeInteger(n) ? n : Number.NaN;
}

// Undo the sign bias once for the whole run. Plain words are offsets
// from the minimum signed value of their layout.
export function narrowBase(r: FixedRegion): number {
  if (r.width === 8) return safeSlot64(r.baseHi, r.baseLo);
  return (r.lazy === 0 ? 0 : r.baseLo) - (r.width === 4 ? 0x80000000 : 0x8000);
}

// fixedSlotNum is the signed integer of a sign-flipped big-endian 2/4/8-byte slot at buf[at], or NaN
// for an 8-byte value whose magnitude is 2^53 or more (readFixedDecimal's split).
function fixedSlotNum(buf: Uint8Array, at: number, w: number): number {
  if (w === 2) return ((buf[at]! << 8) | buf[at + 1]!) - 0x8000;
  const first =
    ((buf[at]! << 24) | (buf[at + 1]! << 16) | (buf[at + 2]! << 8) | buf[at + 3]!) >>> 0;
  if (w === 4) return first - 0x80000000;
  const lo =
    ((buf[at + 4]! << 24) | (buf[at + 5]! << 16) | (buf[at + 6]! << 8) | buf[at + 7]!) >>> 0;
  return safeSlot64(first, lo);
}

// The region was bound once for this window. These layouts have no
// exception directory or elided key to resolve at the selected position.
export function narrowSlot(reg: FixedRegion, payload: Uint8Array, i: number): number {
  if ((payload[reg.bitmap + (i >> 3)]! & (0x80 >> (i & 7))) !== 0) return Number.POSITIVE_INFINITY;
  return reg.lazy === 0
    ? fixedSlotNum(payload, reg.body + i * reg.width, reg.width)
    : paxForNum(reg, payload, i);
}

// FIXED_SPAN_SCRATCH holds one fixed-width value a reader decodes at once (the widest is a host
// bytes(255) slot).
const FIXED_SPAN_SCRATCH = new Uint8Array(255);

// Bit address of the first packed element of row i.
function paxArrBit(payload: Uint8Array, r: ArrRegion, i: number): number {
  const k = Math.floor(i / ARR_INDEX_ROWS);
  let start = r.starts[k]!;
  for (let j = k * ARR_INDEX_ROWS; j < i; j++) {
    const cj = payload[r.counts + j]!;
    if (cj !== 255) start += cj;
  }
  return r.data * 8 + start * r.bits;
}

// Subtract the region base at the stored width. Two unsigned halves
// keep even a 64-bit offset exact without allocating a bigint.
function paxArrMatches(
  payload: Uint8Array,
  r: ArrRegion,
  i: number,
  op: ArrayOpKind,
  terms: Uint8Array[],
  offsets: number[],
): boolean {
  const count = payload[r.counts + i]!;
  const base = r.counts + paxArrN(r);
  const hw = Math.max(0, r.w - 4);
  const baseLo = beUintN(payload, base + hw, r.w - hw);
  const baseHi = hw ? beUintN(payload, base, hw) : 0;
  const highBits = Math.max(0, r.bits - 32);
  const lowBits = r.bits - highBits;
  const start = paxArrBit(payload, r, i);
  const probe = op === "colContainsK" || (op === "overlaps" && terms.length === 1);
  for (let j = 0; j < terms.length; j++) {
    const elem = terms[j]!;
    const diff = beUintN(elem, hw, r.w - hw) - baseLo;
    const lo = r.w === 2 ? diff & 0xffff : diff >>> 0;
    const hi = hw ? (beUintN(elem, 0, hw) - baseHi - Number(diff < 0)) >>> 0 : 0;
    if (!probe) {
      offsets[2 * j] = lo;
      offsets[2 * j + 1] = hi;
      continue;
    }
    // Every term must occur for @> or a single-term &&. A duplicate
    // term may use the same position as its first occurrence.
    let found = false;
    let bit = start;
    for (let e = 0; e < count; e++, bit += r.bits) {
      if (getBitsN(payload, bit + highBits, lowBits) !== lo) continue;
      if ((highBits ? getBitsN(payload, bit, highBits) : 0) !== hi) continue;
      found = true;
      break;
    }
    if (!found) return false;
  }
  if (probe) return true;
  // Walk the packed elements just once. For <@ every stored element
  // must be among the query offsets. For && one match is enough.
  let bit = start;
  for (let e = 0; e < count; e++, bit += r.bits) {
    const lo = getBitsN(payload, bit + highBits, lowBits);
    const hi = highBits ? getBitsN(payload, bit, highBits) : 0;
    let j = 0;
    while (j < terms.length && (offsets[2 * j] !== lo || offsets[2 * j + 1] !== hi)) j++;
    if (op === "overlaps" && j < terms.length) return true;
    if (op === "kContainsCol" && j === terms.length) return false;
  }
  return op === "kContainsCol";
}

// paxArrSpan is packed-array value i in its plain tagged form (NULL = empty), decoded alone into a
// fresh buffer the caller owns: the region is never rebuilt.
function paxArrSpan(payload: Uint8Array, r: ArrRegion, i: number): Uint8Array {
  const cnt = payload[r.counts + i]!;
  if (cnt === 255) return new Uint8Array(0);
  if (cnt === 0) return new Uint8Array(3); // 0x00, ndim 0, flags 0
  const w = r.w;
  const body = new Uint8Array(11 + cnt * w);
  body[1] = 1; // tag 0x00, ndim 1, flags 0
  body[6] = cnt; // the u32 element count (at most 254)
  body[10] = 1; // the u32 lower bound 1
  let bit = paxArrBit(payload, r, i);
  let o = 11;
  if (w <= 4) {
    const nbase = beUintN(payload, r.counts + paxArrN(r), w);
    for (let e = 0; e < cnt; e++) {
      putBEUintN(body, o, w, nbase + getBitsN(payload, bit, r.bits));
      bit += r.bits;
      o += w;
    }
  } else if (r.bits <= 32) {
    // An 8-byte element whose offsets fit 32 bits: the base as high and low 32-bit halves, the carry
    // into the high half by hand, with no bigint per element.
    const at = r.counts + paxArrN(r);
    const hw = w - 4;
    const bhi = beUintN(payload, at, hw);
    const blo = beUintN(payload, at + hw, 4);
    for (let e = 0; e < cnt; e++) {
      let lo = blo + getBitsN(payload, bit, r.bits);
      let hi = bhi;
      if (lo >= 0x1_0000_0000) {
        lo -= 0x1_0000_0000;
        hi = (hi + 1) % 2 ** (8 * hw);
      }
      putBEUintN(body, o, hw, hi);
      putBEUintN(body, o + hw, 4, lo);
      bit += r.bits;
      o += w;
    }
  } else {
    const base = beUint(payload, r.counts + paxArrN(r), w);
    for (let e = 0; e < cnt; e++) {
      putBEUint(body, o, w, base + getBits(payload, bit, r.bits));
      bit += r.bits;
      o += w;
    }
  }
  return body;
}

// paxArrValue is present packed-array value i built straight from its packed elements: the value its
// plain span (paxArrSpan) decodes to, with no span built.
function paxArrValue(payload: Uint8Array, r: ArrRegion, i: number, ty: ColType): Value {
  const cnt = payload[r.counts + i]!;
  if (cnt === 0) return emptyArray();
  const w = r.w;
  let bit = paxArrBit(payload, r, i);
  const at = r.counts + paxArrN(r);
  const elements = new Array<Value>(cnt);
  if (w <= 4) {
    const nbase = beUintN(payload, at, w);
    const half = 2 ** (8 * w - 1);
    for (let e = 0; e < cnt; e++) {
      elements[e] = intValue(BigInt(nbase + getBitsN(payload, bit, r.bits) - half));
      bit += r.bits;
    }
  } else {
    // 8-byte elements: as 32-bit halves while the value fits a number exactly, else as a bigint.
    const bhi = beUintN(payload, at, 4);
    const blo = beUintN(payload, at + 4, 4);
    const base = r.bits <= 32 ? 0n : beUint(payload, at, w);
    for (let e = 0; e < cnt; e++) {
      if (r.bits <= 32) {
        let lo = blo + getBitsN(payload, bit, r.bits);
        let hi = bhi;
        if (lo >= 0x1_0000_0000) {
          lo -= 0x1_0000_0000;
          hi = (hi + 1) % 0x1_0000_0000;
        }
        const top = hi - 0x80000000;
        elements[e] = intValue(
          top >= -0x200000 && top < 0x200000
            ? BigInt(top * 0x1_0000_0000 + lo)
            : BigInt.asIntN(64, ((BigInt(hi) << 32n) | BigInt(lo)) - 0x8000_0000_0000_0000n),
        );
      } else {
        elements[e] = intValue(
          BigInt.asIntN(64, base + getBits(payload, bit, r.bits) - 0x8000_0000_0000_0000n),
        );
      }
      bit += r.bits;
    }
  }
  // An integer-class host element type wraps each integer as its host value (host-types.md §8); a
  // temporal element type (date, time, the two timestamps — integer-class built-ins with no scalar
  // member) builds a value of its own kind from the integer its body is.
  const elem = ty.kind === "array" && ty.elem.kind === "scalar" ? ty.elem : undefined;
  const host = elem?.host;
  if (host !== undefined) {
    for (let e = 0; e < cnt; e++)
      elements[e] = storedIntValueOf(host, (elements[e] as { int: bigint }).int);
  }
  return { kind: "array", dims: [cnt], lbounds: [1], elements };
}

// paxArrN is a packed-array region's record count: its counts run from the region's start to the base.
function paxArrN(r: ArrRegion): number {
  return r.data - 1 - r.w - r.counts;
}

// arrSpanLen is the plain span length of a packed-array value with count byte cnt: nothing for NULL
// (255), tag + ndim + flags for the empty array, else the one-dimension header and cnt elements.
function arrSpanLen(cnt: number, w: number): number {
  return cnt === 255 ? 0 : cnt === 0 ? 3 : 11 + cnt * w;
}

// paxBitValue is present value i of a bit region (kind 7, leaf_bits.ts) of column ty, decoded from its
// bit in place: a boolean, or a bool-class host value (readHostInline's form).
function paxBitValue(ty: ColType, r: FixedRegion, payload: Uint8Array, i: number): Value {
  const b = bitAt(payload, r.body, i) === 1;
  const host = ty.kind === "scalar" ? ty.host : undefined;
  return host !== undefined ? hostBoolValueOf(host, b) : boolValue(b);
}

// paxIsNull: whether value (record i, column c) is NULL — the region bitmap (fixed-width), the
// zero-length span (variable), or the count byte (packed arrays), with NO value decode.
function paxIsNull(payload: Uint8Array, d: PaxDirs, c: number, i: number): boolean {
  const r = d.regions[c]!;
  if (r.kind === "fixed") {
    return r.bitmap >= 0 && (payload[r.bitmap + (i >> 3)]! & (0x80 >> (i % 8))) !== 0;
  }
  if (r.kind === "arr") return payload[r.counts + i] === 255;
  const j = r.codes < 0 ? i : payload[r.codes + i]!;
  const start = j === 0 ? 0 : paxDirEnd(payload, r.ends, j - 1);
  return paxDirEnd(payload, r.ends, j) === start;
}

// paxSpan sets out to the stored bytes of value (record i, column c): a fixed-width slot (the untagged
// body) or a variable value's tagged bytes — in the page, or, for a value the page stores in another
// form, in a fresh buffer the caller keeps. Meaningless for a NULL fixed slot; a NULL variable value's
// span is empty.
function paxSpan(payload: Uint8Array, d: PaxDirs, c: number, i: number, out: Span): void {
  const r = d.regions[c]!;
  if (r.kind === "fixed") {
    // A value the page does not hold whole is built into a buffer of its own, which the caller keeps
    // (a bit is a view of the constant BIT_BODIES, which no reader writes).
    paxFixedSpan(
      payload,
      d,
      r,
      i,
      out,
      r.lazy === 0 || r.lazy === 3 ? payload : new Uint8Array(r.width),
    );
    return;
  }
  if (r.kind === "arr") {
    out.buf = paxArrSpan(payload, r, i);
    out.start = 0;
    out.end = out.buf.length;
    return;
  }
  const j = r.codes < 0 ? i : payload[r.codes + i]!;
  out.buf = payload;
  out.start = r.body + (j === 0 ? 0 : paxDirEnd(payload, r.ends, j - 1));
  out.end = r.body + paxDirEnd(payload, r.ends, j);
}

// paxChainSpan is paxSpan for a walk that looks for overflow chains: false when the value cannot own
// one — a NULL, a fixed-width slot, or a packed-array value (inline by construction), whose region
// the walk then never rebuilds.
function paxChainSpan(payload: Uint8Array, d: PaxDirs, c: number, i: number, out: Span): boolean {
  const r = d.regions[c]!;
  if (r.kind !== "var") return false;
  paxSpan(payload, d, c, i, out);
  return out.end > out.start;
}

// paxValueLen: the bytes value (record i, column c) contributes to recordSize — nothing for an elided
// key column, the slot width (fixed-width, NULL included), or the plain span length (variable; 0 for
// NULL). Derivable from the directories alone, with NO value decode (packed-leaf.md §3/§5).
function paxValueLen(payload: Uint8Array, d: PaxDirs, c: number, i: number): number {
  const r = d.regions[c]!;
  if (r.kind === "fixed") return r.lazy === 1 ? 0 : r.width;
  if (r.kind === "arr") return arrSpanLen(payload[r.counts + i]!, r.w);
  const j = r.codes < 0 ? i : payload[r.codes + i]!;
  return paxDirEnd(payload, r.ends, j) - (j === 0 ? 0 : paxDirEnd(payload, r.ends, j - 1));
}

// paxRecordWeights is the record weight (key length + Σ paxValueLen) of every record, read column by
// column from the directories.
function paxRecordWeights(payload: Uint8Array, d: PaxDirs): number[] {
  const n = d.n;
  const w = new Array<number>(n).fill(0);
  let fixed = 0;
  if (d.keyLen > 0) {
    fixed = d.keyLen;
  } else {
    const kp = d.prefix === null ? 0 : d.prefix.length;
    let lo = 0;
    for (let i = 0; i < n; i++) {
      const hi = paxDirEnd(payload, d.keyEnd, i);
      w[i] = kp + hi - lo;
      lo = hi;
    }
  }
  for (const r of d.regions) {
    if (r.kind === "fixed") {
      if (r.lazy !== 1) fixed += r.width;
    } else if (r.kind === "arr") {
      for (let i = 0; i < n; i++) w[i]! += arrSpanLen(payload[r.counts + i]!, r.w);
    } else if (r.codes >= 0) {
      for (let i = 0; i < n; i++) {
        const e = payload[r.codes + i]!;
        w[i]! += paxDirEnd(payload, r.ends, e) - (e === 0 ? 0 : paxDirEnd(payload, r.ends, e - 1));
      }
    } else {
      let lo = 0;
      for (let i = 0; i < n; i++) {
        const hi = paxDirEnd(payload, r.ends, i);
        w[i]! += hi - lo;
        lo = hi;
      }
    }
  }
  if (fixed !== 0) for (let i = 0; i < n; i++) w[i]! += fixed;
  return w;
}

// paxInlineOnly reports whether every variable-width value of the page is NULL or stored in the
// inline form a writer gives an all-inline record: tag 0x05 and the bytes for a string, tag 0x00 and
// the body for any other type, or an element of a packed-array region. Such a page holds no pointer
// to an overflow chain and no compressed block, and its records all fit RECORD_MAX all-inline.
function paxInlineOnly(payload: Uint8Array, d: PaxDirs, colTypes: ColType[]): boolean {
  for (let c = 0; c < colTypes.length; c++) {
    const r = d.regions[c]!;
    if (r.kind !== "var") continue;
    const want = stringPayload(colTypes[c]!) ? TAG_INLINE_BARE : 0x00;
    // A dictionary's directory and blob are its entries'; a plain region's are its values'.
    const entries = (r.body - r.ends) / 2;
    let lo = 0;
    for (let e = 0; e < entries; e++) {
      const hi = paxDirEnd(payload, r.ends, e);
      if (hi > lo && payload[r.body + lo] !== want) return false;
      lo = hi;
    }
  }
  return true;
}

// paxHasChains reports whether any value of the page is an external pointer: its bytes are on an
// overflow chain.
function paxHasChains(payload: Uint8Array, d: PaxDirs): boolean {
  for (const r of d.regions) {
    if (r.kind !== "var") continue;
    const entries = (r.body - r.ends) / 2;
    let lo = 0;
    for (let e = 0; e < entries; e++) {
      const hi = paxDirEnd(payload, r.ends, e);
      if (hi > lo) {
        const tag = payload[r.body + lo];
        if (tag === TAG_EXTERNAL || tag === TAG_EXTERNAL_COMP) return true;
      }
      lo = hi;
    }
  }
  return false;
}

// sameLeafShape reports whether a leaf decoded for columns a can serve columns b: the same column
// count and, per column, the same value codec (sameValueCodec). The directories were validated and
// the values are decoded against a's types, so any other pairing indexes regions or reads bodies as a
// type they are not.
export function sameLeafShape(a: ColType[], b: ColType[]): boolean {
  if (a === b) return true;
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (!sameValueCodec(a[i]!, b[i]!)) return false;
  }
  return true;
}

// sameValueCodec reports whether two resolved types store values in the same byte form: the same
// scalar (and, for a fixed-width decimal column, the same slot width and scale), or the same container
// over pairwise-same element/field codecs. Names, every other typmod, collations, and NOT NULL do not
// change the bytes, so they are ignored. Composite nesting is depth-bounded
// (composite.md §3), so the recursion is too.
function sameValueCodec(a: ColType, b: ColType): boolean {
  switch (a.kind) {
    case "scalar":
      // A fixed-width decimal's slot width and the scale it is read at are both part of the codec.
      return (
        b.kind === "scalar" &&
        a.scalar === b.scalar &&
        a.fixedDec?.width === b.fixedDec?.width &&
        a.fixedDec?.scale === b.fixedDec?.scale &&
        (a.keyAt ?? 0) === (b.keyAt ?? 0) // an elided key column has no region
      );
    case "array":
      return b.kind === "array" && sameValueCodec(a.elem, b.elem);
    case "range":
      return b.kind === "range" && sameValueCodec(a.elem, b.elem);
    case "composite":
      return (
        b.kind === "composite" &&
        a.fields.length === b.fields.length &&
        a.fields.every((f, i) => sameValueCodec(f.type, b.fields[i]!.type))
      );
    // One enum type before and after ADD VALUE: a leaf written before holds only labels both tables
    // have, and an enum value's bytes are its sort key either way.
    case "enum":
      return b.kind === "enum" && a.t.name === b.t.name;
  }
}

// An owned block may be trimmed after verification if a compact copy
// saves significant space (pager.md §3). Store-owned blocks stay shared.
export function decodeLeafNode(
  block: Uint8Array,
  page: number,
  colTypes: ColType[],
  paging: SharedPaging | null,
  tag?: Uint8Array,
  own = false,
  window?: Uint8Array,
): PNode {
  // An encrypted file's external pointers end with their chain's first-page tag (encrypted.md §2).
  const cap = paging === null ? capOf(block.length, false) : paging.cap();
  const tagLen = cap.tag;
  const pg = parsePage(block);
  if (pg.pageType !== PAGE_LEAF)
    throw engineError("data_corrupted", "demand-paged a non-leaf page");
  const n = pg.itemCount;
  // Packed form (packed-leaf.md §5): retain the page payload (a subarray view of the block — GC keeps
  // the block alive, the equivalent of Rust's Arc<[u8]>) + validated PAX directory offsets, and decode NO
  // values. parsePaxLeaf validated + parsed the directories with no value decode, so a malformed
  // directory still surfaces data_corrupted here; a malformed value body surfaces XX001 only when the
  // column is touched (§8). Keys and weights are derived from the directories alone (§3): the weight is
  // key.length + Σ_c valueLen(c, i) (the v24 recordSize), exactly what the writer split on — so a
  // resident leaf is ≈ pageSize (§9), never an inflated row vector.
  const facts = columnsForLeaf(colTypes);
  const { refs: tyrefs, widths, numeric: numCol } = facts;
  const dirs = parsePaxLeaf(pg.payload, n, colTypes, facts);
  let payload = pg.payload;
  // A borrowed read-ahead page must detach even if this leaf is dense.
  if (
    window?.buffer === block.buffer ||
    (own && (PAGE_HEADER + dirs.end) * 8 <= block.buffer.byteLength * 7)
  ) {
    // Every directory is a payload offset below the content end, so only the prefix view moves.
    const used = new Uint8Array(payload.subarray(0, dirs.end));
    if (dirs.prefix !== null) {
      const at = dirs.prefix.byteOffset - payload.byteOffset;
      dirs.prefix = used.subarray(at, at + dirs.prefix.length);
    }
    payload = used;
  }
  // Reconstruct-on-demand seam (closes over the directories + payload). NULL comes off the region
  // (bitmap / zero span) with no decode; a fixed-width slot is the untagged inline body — decoded
  // eagerly (deferring a fixed-width scalar buys nothing, lazy-record.md §6); a variable value's
  // span is its tagged codec bytes — the lazy tag path (readValueLazy is the SAME codec the eager
  // fault ran; a spillable body becomes an inline-deferred Unfetched block view), byte-identical to
  // the eager value, moved to touch-time (§8). Each deferred value is stamped with its resolution
  // handles (a per-column TypeRef over the shared colTypes + this database's paging context), so a
  // value the static touched set missed self-resolves at the evaluator's column access — the B4
  // demand-fault backstop (bplus-reshape.md §5).
  const sp: Span = { buf: payload, start: 0, end: 0 };
  const regions = dirs.regions;
  const col = (i: number, c: number): Value => {
    if (paxIsNull(payload, dirs, c, i)) return nullValue();
    const reg = regions[c]!;
    if (reg.kind === "fixed" && reg.lazy === 3) return paxBitValue(colTypes[c]!, reg, payload, i);
    if (
      reg.kind === "fixed" &&
      reg.lazy === 2 &&
      (reg.pf === null || pfBody(payload, reg.width, reg.pf, i) < 0)
    ) {
      const v = paxForValue(colTypes[c]!, reg, payload, i);
      if (v !== null) return v;
    }
    if (reg.kind === "arr") {
      // Deferred over the value's own plain span, decoded alone: its body is the span after the tag.
      const span = paxArrSpan(payload, reg, i);
      return {
        kind: "unfetched",
        ref: {
          form: 0x00,
          firstPage: 0,
          storedLen: 0,
          rawLen: 0,
          comp: span.subarray(1),
          ty: tyrefs[c]!,
          paging: null,
        },
      };
    }
    if (widths[c] !== null) {
      // Decoded at once, so the span may be built into the shared scratch.
      paxFixedSpan(payload, dirs, regions[c] as FixedRegion, i, sp, FIXED_SPAN_SCRATCH);
      return readInlineBody(colTypes[c]!, sp.buf, { pos: sp.start }, "construct");
    }
    paxSpan(payload, dirs, c, i, sp);
    return readValueLazy(tyrefs[c]!, sp.buf, sp.start, sp.end, paging, tagLen);
  };
  // The same value col + resolve produce for an inline body (readValueLazy defers the body's span
  // and resolveUnfetched re-runs this very decoder over it), without the deferred handle.
  const colNow = (i: number, c: number): Value | undefined => {
    if (paxIsNull(payload, dirs, c, i)) return nullValue();
    const ty = colTypes[c]!;
    const reg = regions[c]!;
    if (reg.kind === "fixed" && reg.lazy === 3) return paxBitValue(ty, reg, payload, i);
    if (
      reg.kind === "fixed" &&
      reg.lazy === 2 &&
      (reg.pf === null || pfBody(payload, reg.width, reg.pf, i) < 0)
    ) {
      const v = paxForValue(ty, reg, payload, i);
      if (v !== null) return v;
    }
    if (reg.kind === "arr") return paxArrValue(payload, reg, i, ty);
    if (widths[c] !== null) {
      paxFixedSpan(payload, dirs, regions[c] as FixedRegion, i, sp, FIXED_SPAN_SCRATCH);
      return readInlineBody(ty, sp.buf, { pos: sp.start }, "construct");
    }
    paxSpan(payload, dirs, c, i, sp);
    const cur = { pos: sp.start };
    if (widths[c] === null) {
      const tag = sp.buf[cur.pos];
      if (tag === TAG_INLINE_BARE && stringPayload(ty)) {
        return valueFromPayload(ty, sp.buf.subarray(sp.start + 1, sp.end));
      }
      if (tag !== 0x00 || stringPayload(ty)) return undefined;
      cur.pos++;
    }
    const v = readInlineBody(ty, sp.buf, cur, "construct");
    if (widths[c] === null) checkValueEnd(cur, sp.end);
    return v;
  };
  // A fixed-width numeric(p,s) or integer column's value as a number, read in place (PackedLeaf
  // numSlot): no Value, Decimal, bigint or limb array is built.
  // A 16-byte slot or a negative-scale slot is read as a value: its unscaled integer is not the
  // value's coefficient at its own scale as a safe integer.
  // A host column of an integer class reads its lane value here like the integer of its class.
  const numSlot = (i: number, c: number): number => {
    if (!numCol[c]) return Number.NaN;
    const reg = regions[c]!;
    if (reg.kind !== "fixed") return Number.NaN;
    if (reg.bitmap >= 0 && (payload[reg.bitmap + (i >> 3)]! & (0x80 >> (i & 7))) !== 0) {
      return Number.POSITIVE_INFINITY;
    }
    const w = reg.width;
    if (reg.lazy === 2) {
      const at = reg.pf === null ? -1 : pfBody(payload, w, reg.pf, i);
      return at < 0 ? paxForNum(reg, payload, i) : fixedSlotNum(payload, at, w);
    }
    if (reg.lazy === 0) return fixedSlotNum(payload, reg.body + i * w, w);
    if (reg.lazy !== 1) return Number.NaN;
    // An elided integer has the plain slot encoding. Only a member
    // crossing the prefix boundary needs scratch, consumed immediately.
    paxFixedSpan(payload, dirs, reg, i, sp, FIXED_SPAN_SCRATCH);
    return fixedSlotNum(sp.buf, sp.start, w);
  };
  let inline = 0; // inlineOnly's cached answer: 0 not yet known, 1 yes, 2 no
  const packed: PackedLeaf = {
    numSlot,
    narrowRegion(c) {
      const r = regions[c]!;
      if (!numCol[c] || r.kind !== "fixed" || r.bitmap < 0) return undefined;
      if (r.lazy === 0) return r.width <= 4 ? r : undefined;
      if (r.lazy !== 2 || r.pf !== null) return undefined;
      // Prove that even the largest encoded offset cannot wrap the
      // signed slot or lose precision, including a carry across words.
      const last = narrowBase(r) + (2 ** (8 * r.bw) - 1);
      const limit = r.width === 8 ? Number.MAX_SAFE_INTEGER : r.width === 4 ? 0x7fffffff : 0x7fff;
      return last <= limit ? r : undefined;
    },
    arrayCounts(c) {
      const r = regions[c]!;
      return r.kind === "arr" ? r.counts : undefined;
    },
    arrayMatches(i, c, op, terms, offsets) {
      const r = regions[c]!;
      return r.kind === "arr" && paxArrMatches(payload, r, i, op, terms, offsets);
    },
    mergeFixedNulls(c, first, end, mask) {
      const reg = regions[c];
      if (reg?.kind !== "fixed") return false;
      if (reg.bitmap < 0) return true;
      const base = first >> 3;
      const bytes = Math.ceil(end / 8) - base;
      for (let j = 0; j < bytes; j++) mask[j] = mask[j]! | payload[reg.bitmap + base + j]!;
      return true;
    },
    fixedNullCount(c, first, end) {
      const reg = regions[c]!;
      if (reg.kind !== "fixed") throw new Error("expected fixed column");
      if (reg.bitmap < 0) return 0;
      let nulls = 0;
      for (let j = first >> 3; j < Math.ceil(end / 8); j++) {
        const left = Math.max(0, first - j * 8);
        const right = Math.max(0, j * 8 + 8 - end);
        let b = payload[reg.bitmap + j]! & (255 >> left) & (255 << right);
        while (b) {
          b &= b - 1;
          nulls++;
        }
      }
      return nulls;
    },
    bindNumSlot(c: number) {
      const reg = regions[c]!;
      if (!numCol[c] || reg.kind !== "fixed") return undefined;
      if (reg.lazy === 0) {
        const { bitmap, body, width } = reg;
        return function readPlain(i: number) {
          if (bitmap >= 0 && (payload[bitmap + (i >> 3)]! & (0x80 >> (i & 7))) !== 0)
            return Number.POSITIVE_INFINITY;
          return fixedSlotNum(payload, body + i * width, width);
        };
      }
      if (reg.lazy !== 2 || reg.pf !== null) return undefined;
      const bitmap = reg.bitmap;
      return function readOffset(i: number) {
        if (bitmap >= 0 && (payload[bitmap + (i >> 3)]! & (0x80 >> (i & 7))) !== 0)
          return Number.POSITIVE_INFINITY;
        return paxForNum(reg, payload, i);
      };
    },
    bindFloatSlot(c, width, present) {
      const t = colTypes[c];
      const r = regions[c];
      if (
        t?.kind !== "scalar" ||
        t.scalar !== width ||
        r?.kind !== "fixed" ||
        r.lazy !== 0 ||
        r.bitmap < 0
      )
        return undefined;
      // parsePaxLeaf validated the bitmap and dense body. PAX offsets
      // need not be aligned, and the page is always big-endian.
      const { bitmap, body } = r;
      const view = new DataView(payload.buffer, payload.byteOffset, payload.byteLength);
      if (present)
        return width === "f32"
          ? (i) => view.getFloat32(body + i * 4, false)
          : (i) => view.getFloat64(body + i * 8, false);
      return width === "f32"
        ? (i) =>
            (payload[bitmap + (i >> 3)]! & (0x80 >> (i & 7))) !== 0
              ? null
              : view.getFloat32(body + i * 4, false)
        : (i) =>
            (payload[bitmap + (i >> 3)]! & (0x80 >> (i & 7))) !== 0
              ? null
              : view.getFloat64(body + i * 8, false);
    },
    n,
    colTypes,
    payload,
    payloadLen: dirs.end,
    isNull(i: number, c: number): boolean {
      return paxIsNull(payload, dirs, c, i);
    },
    span(i: number, c: number, out: Span): boolean {
      if (paxIsNull(payload, dirs, c, i)) return false;
      paxSpan(payload, dirs, c, i, out);
      // A span the directories place outside its buffer reads as empty, which no span reader
      // accepts (the caller falls back to the decoder, which reports the corruption).
      if (out.end > out.buf.length) out.end = out.start;
      return true;
    },
    stringOctets(i, c, units) {
      if (regions[c]!.kind !== "var") return NaN;
      paxSpan(payload, dirs, c, i, sp);
      return stringSpanOctets(sp, cap, units);
    },
    key(i: number): Uint8Array {
      return paxKey(payload, dirs, i);
    },
    compareKey:
      dirs.prefix === null
        ? undefined
        : (i: number, probe: Uint8Array): number => paxCompareKey(payload, dirs, i, probe),
    keyLen(i: number): number {
      return paxKeyLen(payload, dirs, i);
    },
    indexSuffix(i: number, width: number, minimum: number) {
      const lo = paxSuffixLo(payload, dirs, i);
      const hi = paxSuffixHi(payload, dirs, i);
      return width > 0 && hi - lo >= width && hi - lo + (dirs.prefix?.length ?? 0) >= minimum
        ? payload.subarray(hi - width, hi)
        : undefined;
    },
    keyInto(i: number, out: Uint8Array, at: number): number {
      const lo = paxSuffixLo(payload, dirs, i);
      const hi = paxSuffixHi(payload, dirs, i);
      let o = at;
      if (dirs.prefix !== null) {
        out.set(dirs.prefix, o);
        o += dirs.prefix.length;
      }
      out.set(payload.subarray(lo, hi), o);
      return o + hi - lo - at;
    },
    search:
      dirs.prefix === null
        ? undefined
        : (key: Uint8Array): { index: number; found: boolean } =>
            paxSearchPrefixed(payload, dirs, key),
    weight(i: number): number {
      let size = paxKeyLen(payload, dirs, i);
      for (let c = 0; c < colTypes.length; c++) size += paxValueLen(payload, dirs, c, i);
      return size;
    },
    recordWeights(): number[] {
      return paxRecordWeights(payload, dirs);
    },
    inlineOnly(): boolean {
      if (inline === 0) inline = paxInlineOnly(payload, dirs, colTypes) ? 1 : 2;
      return inline === 1;
    },
    hasChains(): boolean {
      return paxHasChains(payload, dirs);
    },
    dirs,
    held: leafHeldBytes(payload, dirs),
    col,
    colNow,
    row(i: number, mask?: boolean[]): Row {
      const row: Row = new Array(colTypes.length);
      for (let c = 0; c < colTypes.length; c++) row[c] = mask && !mask[c] ? nullValue() : col(i, c);
      return row;
    },
  };
  return { keys: [], vals: [], weights: [], children: [], packed, page, tag };
}

// LEAF_OBJECT_BYTES and REGION_OBJECT_BYTES estimate the heap a resident leaf's objects take beyond its
// payload in V8, which exposes no object sizes: the node, the packed leaf and its closures, the parsed
// directories, and one region descriptor per column. Measured with impl/ts/tests/zz_mem_probe.ts.
const LEAF_OBJECT_BYTES = 2432;
const REGION_OBJECT_BYTES = 96;
// PFOR_OBJECT_BYTES estimates a kind 6 region's exception descriptor (PforRegion): a small object of
// six numbers, its masks possibly boxed.
const PFOR_OBJECT_BYTES = 64;

// leafHeldBytes is what a resident leaf holds: its retained payload, its objects (estimated), each
// packed-array region's row index, and each kind 6 region's exception descriptor (estimated).
function leafHeldBytes(payload: Uint8Array, d: PaxDirs): number {
  let held =
    PAGE_HEADER + payload.byteLength + LEAF_OBJECT_BYTES + REGION_OBJECT_BYTES * d.regions.length;
  for (const r of d.regions) {
    if (r.kind === "arr") held += r.starts.byteLength;
    else if (r.kind === "fixed" && r.pf !== null) held += PFOR_OBJECT_BYTES;
  }
  return held;
}

export type Cursor = { pos: number };

// pushExprText writes a container or domain column's expression text (flags bit3) when it has one —
// its generation expression (v55, with bit7), else its expression default: u16 length + UTF-8.
function pushExprText(w: ByteWriter, col: Column): void {
  const e = col.defaultExpr ?? col.generated ?? null;
  if (e === null) return;
  const et = UTF8.encode(e.exprText);
  w.u16(et.length);
  w.bytes(et);
}

// pushGeneratedFlags writes a generated column's generated_flags byte (v84, builtin-registration.md
// §7 step 7a), after its expression text in every column layout: bit0 has_host_deps, then the v31
// dependency list; bits 1–7 reserved. Nothing for a column that is not generated.
function pushGeneratedFlags(w: ByteWriter, dir: TypeDirWriter, col: Column): void {
  const g = col.generated;
  if (!g) return;
  const deps = g.hostDeps;
  if (deps === undefined || deps.length === 0) {
    w.u8(0);
    return;
  }
  w.u8(1);
  writeHostDeps(w, dir, deps);
}

// readGeneratedFlags reads what pushGeneratedFlags wrote, setting the dependencies on gen. A reserved
// bit, or bit0 on a virtual column (which calls no host function), is XX001.
function readGeneratedFlags(
  buf: Uint8Array,
  cur: Cursor,
  ld: TypeDirLoad,
  gen: DefaultExpr,
  virtual: boolean,
): DefaultExpr {
  const gflags = readU8(buf, cur);
  if ((gflags & ~0b1) !== 0)
    throw engineError("data_corrupted", "reserved generated_flags bit set");
  if (gflags === 0) return gen;
  if (virtual) {
    throw engineError(
      "data_corrupted",
      "a virtual generated column with host-function dependencies",
    );
  }
  return { ...gen, hostDeps: readHostDeps(buf, cur, ld) };
}

// readStoredExpr reads a stored expression's text and parses it, keeping text this binary cannot
// parse (spec/design/unparsable-definitions.md).
// pushDomainColumn writes a domain column's entry (v58, format.md *Domain entry*): a Direct use is type
// code 22, the flags, the domain's name, then the expression default (or generation expression) text
// and the collation name; an element use is an array column (15) whose element descriptor is 22 + name,
// then the same text (v92 for a default) and collation name.
function pushDomainColumn(w: ByteWriter, dir: TypeDirWriter, col: Column, du: DomainUse): void {
  let flags = col.notNull ? 0b10 : 0;
  if (col.defaultExpr !== null) flags |= 0b1000;
  if (col.collation !== null) flags |= 0b100_0000;
  if (col.generated) flags |= 0b1000_1000;
  if (du.element) {
    w.u8(15);
    w.u8(flags);
    pushNamedType(w, 22, du.name);
    pushExprText(w, col);
    pushGeneratedFlags(w, dir, col);
  } else {
    w.u8(22);
    w.u8(flags);
    const n = UTF8.encode(du.name);
    w.u16(n.length);
    w.bytes(n);
    pushExprText(w, col);
    pushGeneratedFlags(w, dir, col);
  }
  if (col.collation !== null) {
    const cb = UTF8.encode(col.collation);
    w.u16(cb.length);
    w.bytes(cb);
  }
}

// decodeDomainColumn decodes a code-22 domain column (inverse of pushDomainColumn's Direct form). Its
// type is a placeholder until the loader erases the domain (domain.md §7). Flags: bit1, bit3 (+ text),
// bit6 (+ collation), bit7 with bit3; any other bit is XX001.
function decodeDomainColumn(buf: Uint8Array, cur: Cursor, ld: TypeDirLoad, cname: string): Column {
  const flags = readU8(buf, cur);
  if ((flags & ~0b1100_1010) !== 0) {
    throw engineError("data_corrupted", "invalid domain column flags");
  }
  const isGenerated = containerGeneratedFlag(flags);
  const name = readString(buf, cur);
  let defaultExpr: DefaultExpr | null = (flags & 0b1000) !== 0 ? readStoredExpr(buf, cur) : null;
  let generated: DefaultExpr | null = null;
  if (isGenerated) {
    generated = readGeneratedFlags(buf, cur, ld, defaultExpr!, false);
    defaultExpr = null;
  }
  const collation = (flags & 0b100_0000) !== 0 ? readString(buf, cur) : null;
  return {
    name: cname,
    type: scalarT("i32"),
    decimal: null,
    varcharLen: null,
    temporal: null,
    primaryKey: false,
    notNull: (flags & 0b10) !== 0,
    default: null,
    defaultExpr,
    identity: null,
    ...(generated !== null ? { generated } : {}),
    collation,
    domain: { name, element: false },
  };
}

// domainEntryBody is a domain entry's body (format.md *Domain entry*, v58): the base type reference
// (v74: a scalar base is code 26 ‖ index ‖ typmod), the flags, the NOT NULL name, default text and
// collation as flagged, then the checks in name order.
export function domainEntryBody(d: DomainType, dir: TypeDirWriter): Uint8Array {
  const w = new ByteWriter();
  const putStr = (s: string) => {
    const b = UTF8.encode(s);
    w.u16(b.length);
    w.bytes(b);
  };
  const b = d.baseDomain;
  if (b !== null && b.element) {
    w.u8(15);
    pushNamedType(w, 22, b.name);
  } else if (b !== null) {
    pushNamedType(w, 22, b.name);
  } else {
    const t = d.type;
    const tm: TypmodParts = {
      decimal: d.decimal,
      varcharLen: d.varcharLen,
      temporal: d.temporal,
    };
    if (t.kind === "scalar" || t.kind === "host") dir.typeRef(w, t, tm);
    else if (t.kind === "composite") pushNamedType(w, 14, t.name);
    else if (t.kind === "enum") pushNamedType(w, 21, t.name);
    else if (t.kind === "array") {
      w.u8(15);
      pushArrayElementType(w, dir, t.elem, tm);
    } else if (t.kind === "range") {
      w.u8(17);
      pushRangeElementType(w, dir, t.elem);
    } else {
      throw new Error("a domain is never over an anonymous record");
    }
  }
  let flags = 0;
  if (d.notNull !== null) flags |= 0b1;
  if (d.default !== null) flags |= 0b10;
  if (d.collation !== null) flags |= 0b100;
  w.u8(flags);
  if (d.notNull !== null) putStr(d.notNull);
  if (d.default !== null) putStr(d.default.exprText);
  if (d.collation !== null) putStr(d.collation);
  w.u16(d.checks.length);
  for (const c of d.checks) {
    putStr(c.name);
    // check_flags: bit0 not_valid, bit1 has_host_deps (v84, builtin-registration.md §7 step 7a), the
    // dependency list after the expression text.
    const hasDeps = c.hostDeps !== undefined && c.hostDeps.length > 0;
    w.u8((c.notValid ? 0b1 : 0) | (hasDeps ? 0b10 : 0));
    putStr(c.exprText);
    if (hasDeps) writeHostDeps(w, dir, c.hostDeps!);
  }
  return w.toBytes();
}

// decodeDomainEntry decodes a domain entry (the loader's kind-7 stream entry: the name, then the body).
// The erased base of a domain over a domain is a placeholder until resolveLoadedDomains fills it in.
function decodeDomainEntry(buf: Uint8Array, cur: Cursor, ld: TypeDirLoad): DomainType {
  const name = readString(buf, cur);
  const code = readU8(buf, cur);
  let baseDomain: DomainUse | null = null;
  let decimal: DecimalTypmod | null = null;
  let varcharLen: number | null = null;
  let temporal: TemporalTypmod | null = null;
  let type: Type;
  if (code === 22) {
    baseDomain = { name: readString(buf, cur), element: false };
    type = scalarT("i32");
  } else if (code === 14) type = compositeT(readString(buf, cur));
  else if (code === 21) type = enumT(readString(buf, cur));
  else if (code === 15) {
    const d = readArrayElementDecl(buf, cur, ld);
    if (d.domain !== null) {
      baseDomain = { name: d.domain, element: true };
      type = scalarT("i32");
    } else {
      decimal = d.tm.decimal;
      varcharLen = d.tm.varcharLen;
      temporal = d.tm.temporal;
      type = arrayT(d.elem);
    }
  } else if (code === 17) type = rangeT(readRangeElementType(buf, cur, ld));
  else if (code === TYPE_REF_SCALAR) {
    const r = ld.readType(buf, cur);
    type = r.type;
    ({ decimal, varcharLen, temporal } = r.tm);
  } else {
    throw engineError("data_corrupted", "unknown domain base type code");
  }
  const flags = readU8(buf, cur);
  if ((flags & ~0b111) !== 0) throw engineError("data_corrupted", "reserved domain flag set");
  const notNull = (flags & 0b1) !== 0 ? readString(buf, cur) : null;
  const def = (flags & 0b10) !== 0 ? readStoredExpr(buf, cur) : null;
  const collation = (flags & 0b100) !== 0 ? readString(buf, cur) : null;
  const count = readU16(buf, cur);
  const checks: DomainCheck[] = [];
  for (let i = 0; i < count; i++) {
    const cname = readString(buf, cur);
    const cflags = readU8(buf, cur);
    if ((cflags & ~0b11) !== 0)
      throw engineError("data_corrupted", "reserved domain check flag set");
    const e = readStoredExpr(buf, cur);
    const hostDeps = (cflags & 0b10) !== 0 ? readHostDeps(buf, cur, ld) : undefined;
    if (checks.length > 0 && compareTextC(checks[checks.length - 1]!.name, cname) >= 0) {
      throw engineError("data_corrupted", "domain check names are not strictly ascending");
    }
    if (notNull === cname) {
      throw engineError("data_corrupted", "a domain check has the NOT NULL constraint's name");
    }
    checks.push({
      name: cname,
      exprText: e.exprText,
      expr: e.expr,
      ...(e.unparsed ? { unparsed: true as const } : {}),
      notValid: (cflags & 0b1) !== 0,
      ...(hostDeps !== undefined ? { hostDeps } : {}),
    });
  }
  return {
    name,
    type,
    decimal,
    varcharLen,
    temporal,
    baseDomain,
    collation,
    notNull,
    default: def,
    checks,
  };
}

// resolveLoadedDomains erases every loaded domain's base (domain.md §7): follow each chain of domain
// bases to its innermost non-domain type, in dependency order. A dangling base name, a cycle, an
// element use of a domain over an array, a collation on a non-collatable base, or a name shared with
// an enum is XX001. The resolved domains are registered in `snap`.
function resolveLoadedDomains(snap: Snapshot, pending: DomainType[]): void {
  const raw = new Map<string, DomainType>();
  for (const d of pending) {
    if (snap.enumType(d.name) !== undefined) {
      throw engineError("data_corrupted", `type ${d.name} is both an enum and a domain`);
    }
    raw.set(d.name, d);
  }
  const names = [...raw.keys()].sort(compareTextC);
  const done = new Map<string, DomainType>();
  const erase = (name: string, depth: number): void => {
    if (done.has(name)) return;
    if (depth > raw.size) throw engineError("data_corrupted", "a cycle of domain bases");
    const r = raw.get(name);
    if (r === undefined) {
      throw engineError("data_corrupted", `domain base ${name} names no domain`);
    }
    let d: DomainType = r;
    const u = d.baseDomain;
    if (u !== null) {
      erase(u.name, depth + 1);
      const b = done.get(u.name)!;
      // An array of a domain takes the base's typmod as its element typmod (v59).
      if (u.element && b.type.kind === "array") {
        throw engineError("data_corrupted", "an array of a domain over an array");
      }
      d = {
        ...d,
        type: u.element ? arrayT(b.type) : b.type,
        decimal: b.decimal,
        varcharLen: b.varcharLen,
        temporal: b.temporal,
      };
    }
    if (d.collation !== null && !typeIsCollatable(d.type)) {
      throw engineError("data_corrupted", "a collation on a domain whose base is not collatable");
    }
    done.set(name, d);
  };
  for (const n of names) erase(n, 0);
  for (const n of names) snap.putDomain(done.get(n)!);
}

// eraseLoadedDecl erases a loaded declaration's domain use (domain.md §7): a column's or field's
// placeholder type becomes the domain's erased base and typmods. A name that is no domain, or an
// element use of a domain over an array, is XX001.
function eraseLoadedDecl(
  snap: Snapshot,
  du: DomainUse,
): {
  type: Type;
  decimal: DecimalTypmod | null;
  varcharLen: number | null;
  temporal: TemporalTypmod | null;
} {
  const d = snap.domain(du.name);
  if (d === undefined) {
    throw engineError("data_corrupted", `type code 22 names no domain ${du.name}`);
  }
  if (du.element) {
    // The base's typmod is the array's element typmod (v59, array.md §13).
    if (d.type.kind === "array") {
      throw engineError("data_corrupted", "an array of a domain over an array");
    }
    return {
      type: arrayT(d.type),
      decimal: d.decimal,
      varcharLen: d.varcharLen,
      temporal: d.temporal,
    };
  }
  return { type: d.type, decimal: d.decimal, varcharLen: d.varcharLen, temporal: d.temporal };
}

// eraseLoadedFields erases the domain uses of a loaded composite type's fields.
function eraseLoadedFields(snap: Snapshot, ct: CompositeType): CompositeType {
  if (!ct.fields.some((f) => f.domain != null)) return ct;
  return {
    ...ct,
    fields: ct.fields.map((f) =>
      f.domain != null ? { ...f, ...eraseLoadedDecl(snap, f.domain) } : f,
    ),
  };
}

// eraseLoadedColumns erases the domain uses of a loaded table's columns; a column collation on a base
// that is not collatable is XX001.
function eraseLoadedColumns(snap: Snapshot, t: Table): void {
  for (let i = 0; i < t.columns.length; i++) {
    const c = t.columns[i]!;
    if (c.domain == null) continue;
    const e = eraseLoadedDecl(snap, c.domain);
    if (c.collation !== null && !typeIsCollatable(e.type)) {
      throw engineError(
        "data_corrupted",
        "has_collation set on a domain column whose base is not text",
      );
    }
    t.columns[i] = { ...c, ...e };
  }
}

function readStoredExpr(buf: Uint8Array, cur: Cursor): DefaultExpr {
  const exprText = readString(buf, cur);
  return { exprText, ...parseStoredExpression(exprText) };
}

// readHostDefault reads a host column's constant default (host-types.md §8): its class's value
// codec, decoded to the class's built-in carrier value (an integer, a boolean, or the body as a
// bytea) until bindHostDefault tags it with the bound type. A bytes(n) body is n bytes, never
// compressed.
function readHostDefault(layout: HostLayout, buf: Uint8Array, cur: Cursor): Value {
  if (HOST_CLASS_OF_CODE.get(layout.classCode) !== "bytes") {
    const st = hostLayoutCarrier(layout);
    return readValue({ kind: "scalar", scalar: st }, buf, cur, null, []);
  }
  const tag = readU8(buf, cur);
  if (tag === 0x01) return nullValue();
  if (tag === 0x00) return byteaValue(take(buf, cur, layout.width).slice());
  throw engineError("data_corrupted", "invalid host column default tag");
}

// bindHostDefault tags readHostDefault's carrier value with the column's bound host type.
function bindHostDefault(e: HostTypeEntry, v: Value): Value {
  if (v.kind === "int") return storedIntValueOf(e, v.int);
  // A float, decimal, interval or jsonb class's value, carrying a host type.
  if (e.carriesClass && isCarriedValue(v)) return hostClassValueOf(e, v);
  if (v.kind === "bool") return hostBoolValueOf(e, v.value);
  // The body as read (a bytea value), under the bound type.
  if (v.kind === "host" && v.body !== undefined) return hostValueOf(e, v.body);
  return v;
}

// containerGeneratedFlag applies the v55 is_generated flag rules for a container column
// (generated-columns.md §9): bit7 requires bit3, and bits 2, 4 and 5 are never set on such a
// column; returns whether it is set.
function containerGeneratedFlag(flags: number): boolean {
  if ((flags & 0b11_0100) !== 0) {
    throw engineError("data_corrupted", "invalid container column flags");
  }
  const g = (flags & 0b1000_0000) !== 0;
  if (g && (flags & 0b1000) === 0) {
    throw engineError("data_corrupted", "is_generated set without default_is_expr");
  }
  return g;
}

// decodeTableEntry decodes one table definition as tableEntryBytes writes it: the name, then the
// definition entry's body, giving the Table with its pk list, checks and index definitions. The roots
// and the row count come from the table's state entry (catalog_tree.ts decodeCatState).
function decodeTableEntry(buf: Uint8Array, cur: Cursor, ld: TypeDirLoad): Table {
  const name = readString(buf, cur);
  const colCount = readU16(buf, cur);
  const columns: Column[] = [];
  for (let i = 0; i < colCount; i++) {
    const cname = readString(buf, cur);
    const tc = readU8(buf, cur);
    if (tc === 22) {
      columns.push(decodeDomainColumn(buf, cur, ld, cname));
      continue;
    }
    if (tc === 14 || tc === 21) {
      // An enum column (v57, type code 21) takes the composite column's layout and flag rules
      // (spec/design/enum.md §4).
      // A composite column (v9): flags, then the type name (spec/fileformat/format.md), then (v44,
      // flags bit3) the expression DEFAULT's text. Only bit1 (not_null), bit3 (default_is_expr) and
      // bit7 (is_generated, with bit3) may be set — a composite never has a constant default, an
      // identity, a collation or a virtual generation.
      const cflags = readU8(buf, cur);
      if ((cflags & 0b01) !== 0) {
        throw engineError("data_corrupted", "reserved column flag bit0 set");
      }
      if ((cflags & ~0b1000_1011) !== 0) {
        throw engineError("data_corrupted", "invalid composite column flags");
      }
      const cGenerated = containerGeneratedFlag(cflags);
      const tname = readString(buf, cur);
      let cDefaultExpr: DefaultExpr | null = null;
      if ((cflags & 0b1000) !== 0) {
        // Text this binary cannot parse is kept, unparsed (spec/design/unparsable-definitions.md).
        cDefaultExpr = readStoredExpr(buf, cur);
      }
      let cGen: DefaultExpr | null = null;
      if (cGenerated) {
        cGen = readGeneratedFlags(buf, cur, ld, cDefaultExpr!, false);
        cDefaultExpr = null;
      }
      columns.push({
        name: cname,
        type: tc === 21 ? enumT(tname) : compositeT(tname),
        decimal: null,
        varcharLen: null,
        temporal: null,
        primaryKey: false,
        notNull: (cflags & 0b10) !== 0,
        default: null,
        defaultExpr: cDefaultExpr,
        identity: null,
        ...(cGen !== null ? { generated: cGen } : {}),
        collation: null,
      });
      continue;
    }
    if (tc === 15) {
      // An array column (v10): flags, then the element type descriptor (array.md §3).
      const cflags = readU8(buf, cur);
      // bit0 generated_virtual (v62) only with bit7 is_generated.
      if ((cflags & 0b1000_0001) === 0b1) {
        throw engineError("data_corrupted", "generated_virtual set without is_generated");
      }
      const aGenerated = containerGeneratedFlag(cflags);
      const { elem, domain: elemDomain, tm: elemTm } = readArrayElementDecl(buf, cur, ld);
      // bit3 (v55 with bit7, v92 without) puts the generation or default text next.
      const aExpr = (cflags & 0b1000) !== 0 ? readStoredExpr(buf, cur) : null;
      const aGen = aGenerated
        ? readGeneratedFlags(buf, cur, ld, aExpr!, (cflags & 0b1) !== 0)
        : null;
      // bit6 has_collation (v36): a text[] column's non-C collation name follows the element
      // descriptor; the bit on any other element type is corrupt (spec/design/array.md §3). An array
      // of a domain is checked when the loader erases it (domain.md §7).
      let collation: string | null = null;
      if ((cflags & 0b100_0000) !== 0) {
        if (elemDomain === null && (elem.kind !== "scalar" || !isTextLike(elem.scalar))) {
          throw engineError("data_corrupted", "has_collation set on a non-text array column");
        }
        collation = readString(buf, cur);
      }
      columns.push({
        name: cname,
        type: arrayT(elem),
        decimal: elemTm.decimal,
        varcharLen: elemTm.varcharLen,
        temporal: elemTm.temporal,
        primaryKey: false,
        notNull: (cflags & 0b10) !== 0,
        default: null,
        defaultExpr: aGen === null ? aExpr : null,
        identity: null,
        ...(aGen !== null ? { generated: aGen } : {}),
        ...((cflags & 0b1) !== 0 ? { generatedVirtual: true } : {}),
        collation,
        ...(elemDomain !== null ? { domain: { name: elemDomain, element: true } } : {}),
      });
      continue;
    }
    if (tc === 17) {
      // A range column (v16): flags, then the element type descriptor — one scalar code
      // (spec/design/ranges.md §3), then (bit3) the generation or default text.
      const cflags = readU8(buf, cur);
      // bit0 generated_virtual (v62) only with bit7 is_generated.
      if ((cflags & 0b1000_0001) === 0b1) {
        throw engineError("data_corrupted", "generated_virtual set without is_generated");
      }
      const rGenerated = containerGeneratedFlag(cflags);
      if ((cflags & 0b100_0000) !== 0) {
        throw engineError("data_corrupted", "invalid range column flags");
      }
      const elem = readRangeElementType(buf, cur, ld);
      const rExpr = (cflags & 0b1000) !== 0 ? readStoredExpr(buf, cur) : null;
      const rGen = rGenerated
        ? readGeneratedFlags(buf, cur, ld, rExpr!, (cflags & 0b1) !== 0)
        : null;
      columns.push({
        name: cname,
        type: rangeT(elem),
        decimal: null,
        varcharLen: null,
        temporal: null,
        primaryKey: false,
        notNull: (cflags & 0b10) !== 0,
        default: null,
        defaultExpr: rGen === null ? rExpr : null,
        identity: null,
        ...(rGen !== null ? { generated: rGen } : {}),
        ...((cflags & 0b1) !== 0 ? { generatedVirtual: true } : {}),
        collation: null,
      });
      continue;
    }
    if (tc !== TYPE_REF_SCALAR) {
      throw engineError("data_corrupted", "unknown type code");
    }
    // A scalar column (v74): flags, then the rest of its type reference — u16 directory index ‖ i32
    // typmod (format.md *Type reference*).
    const flags = readU8(buf, cur);
    const { type: ty, tm } = ld.readType(buf, cur);
    // A host column's use of a registered type (a non-empty component): no identity and no collation
    // (host-types.md §8).
    const hostCol = ty.kind === "host" && !typePreloaded(ty) && ty.componentId !== "";
    if (hostCol && (flags & 0b111_0000) !== 0) {
      throw engineError("data_corrupted", "invalid host column flags");
    }
    // bit0 was the primary_key flag through v4; v5 retired it (the pk list below is the
    // authority) and reserves it as must-be-zero. bit6 = has_collation (v17); bit7 is
    // is_generated (v55): always with bit3, never with bit2 or bit4 (generated-columns.md §9). v62
    // gives bit0 back as generated_virtual, valid only with bit7.
    if ((flags & 0b1000_0001) === 0b1) {
      throw engineError("data_corrupted", "generated_virtual set without is_generated");
    }
    const isGenerated = (flags & 0b1000_0000) !== 0;
    if (isGenerated && ((flags & 0b1000) === 0 || (flags & 0b1_0100) !== 0)) {
      throw engineError("data_corrupted", "invalid is_generated column flags");
    }
    // bit4 is_identity + bit5 identity_always (v15) — identity_always is meaningful only with
    // is_identity (spec/design/sequences.md §13).
    if ((flags & 0b11_0000) === 0b10_0000) {
      throw engineError("data_corrupted", "identity_always set without is_identity");
    }
    const identity: IdentityKind | null =
      (flags & 0b1_0000) !== 0 ? ((flags & 0b10_0000) !== 0 ? "always" : "byDefault") : null;
    // The default follows the type reference (format.md): a CONSTANT default (flags bit2) is a value via
    // the same value codec rows use — never externalized, so no overflow reader is needed (a
    // 0x02 tag here would be a corrupt catalog). An EXPRESSION default (flags bit3, v8) is
    // instead the expr-text (u16 length + UTF-8), re-parsed with the ordinary expression parser
    // (kept unparsed if it fails, like a stored check). The two bits are mutually exclusive — both set is
    // a corrupt catalog.
    if ((flags & 0b1100) === 0b1100) {
      throw engineError("data_corrupted", "column has both a constant and an expression default");
    }
    // A host column's constant default is in its use's class codec (host-types.md §8); any other
    // is its scalar's value.
    let colDefault: Value | null = null;
    if ((flags & 0b100) !== 0) {
      colDefault =
        ty.kind === "host" && !typePreloaded(ty)
          ? readHostDefault(ty.layout, buf, cur)
          : // A preloaded type's default is in its entry's codec (uuid's 16 raw bytes).
            readValue(
              ty.kind === "host" ? hostColType(typeHostEntry(ty)) : scalarColType(typeScalar(ty)),
              buf,
              cur,
              null,
              [],
            );
    }
    let colDefaultExpr: DefaultExpr | null = null;
    if ((flags & 0b1000) !== 0) {
      // Text this binary cannot parse is kept, unparsed (spec/design/unparsable-definitions.md).
      colDefaultExpr = readStoredExpr(buf, cur);
    }
    let colGenerated: DefaultExpr | null = null;
    if (isGenerated) {
      colGenerated = readGeneratedFlags(buf, cur, ld, colDefaultExpr!, (flags & 0b1) !== 0);
      colDefaultExpr = null;
    }
    // The effective collation (v17, flags bit6) — appended last; a non-collated column has the bit
    // clear and reads nothing (spec/design/collation.md §5).
    const collation = (flags & 0b100_0000) !== 0 ? readString(buf, cur) : null;
    columns.push({
      name: cname,
      type: ty,
      decimal: tm.decimal,
      varcharLen: tm.varcharLen,
      temporal: tm.temporal,
      primaryKey: false, // set from the pk list below
      notNull: (flags & 0b10) !== 0,
      default: colDefault,
      defaultExpr: colDefaultExpr,
      identity,
      ...(colGenerated !== null ? { generated: colGenerated } : {}),
      ...((flags & 0b1) !== 0 ? { generatedVirtual: true } : {}),
      collation,
    });
  }
  // The primary key (v5): member ordinals in KEY order. Each must name a real column,
  // once; membership sets the per-column convenience flag.
  const pkCount = readU16(buf, cur);
  const pk: number[] = [];
  for (let i = 0; i < pkCount; i++) {
    const ord = readU16(buf, cur);
    if (ord >= columns.length || pk.includes(ord)) {
      throw engineError("data_corrupted", "invalid primary key ordinal");
    }
    columns[ord]!.primaryKey = true;
    pk.push(ord);
  }
  // CHECK constraints (v4): the stored expression text re-parses with the ordinary
  // expression parser — it was written by the token renderer, so this cannot fail for a
  // file the engine wrote; failure means the file lied (XX001, constraints.md §4.5).
  const checkCount = readU16(buf, cur);
  const checks: CheckConstraint[] = [];
  for (let i = 0; i < checkCount; i++) {
    const checkName = readString(buf, cur);
    const exprText = readString(buf, cur);
    const parsed = parseStoredExpression(exprText);
    // v35: check_flags (bit0 has_host_deps; reserved bits are XX001), then the dependency list.
    const cflags = readU8(buf, cur);
    if ((cflags & ~1) !== 0) {
      throw engineError("data_corrupted", "a check_flags reserved bit is set");
    }
    const checkDeps = (cflags & 1) !== 0 ? readHostDeps(buf, cur, ld) : undefined;
    checks.push({ name: checkName, exprText, ...parsed, hostDeps: checkDeps });
  }
  // Secondary indexes (v5): name + key-column ordinals + the v6 flags byte (bit0
  // unique; the rest reserved-zero) + root page, in the catalog's (name byte order
  // ascending) order — a reader trusts the order. Duplicate ordinals within one index
  // are legal (indexes.md §1).
  const indexCount = readU16(buf, cur);
  const indexes: IndexDef[] = [];
  for (let i = 0; i < indexCount; i++) {
    const iname = readString(buf, cur);
    const kc = readU16(buf, cur);
    if (kc === 0) throw engineError("data_corrupted", "index with no key columns");
    const keys: IndexKey[] = [];
    for (let j = 0; j < kc; j++) {
      const ord = readU16(buf, cur);
      if (ord === 0xffff) {
        // An expression key (v26): the sentinel, then the canonical text; re-parse it. Text this
        // binary cannot parse is kept, unparsed (spec/design/unparsable-definitions.md §3.4).
        const exprText = readString(buf, cur);
        keys.push({ kind: "expr", exprText, ...parseStoredExpression(exprText) });
      } else {
        if (ord >= columns.length) {
          throw engineError("data_corrupted", "invalid index column ordinal");
        }
        keys.push({ kind: "column", column: ord });
      }
    }
    const iflags = readU8(buf, cur);
    // bit0 unique (v6), bit1 has_predicate (v27 — a partial index, indexes.md §9), bit2 has_host_deps
    // (v31 — a host-function index dependency, extensibility.md §8.1); the rest reserved.
    if ((iflags & ~0b111_1111) !== 0) {
      throw engineError("data_corrupted", "reserved index flag set");
    }
    // bit5 is_constraint (v50): only a unique index backs a UNIQUE constraint.
    if ((iflags & 0b10_0000) !== 0 && (iflags & 0b01) === 0) {
      throw engineError("data_corrupted", "a constraint index must be unique");
    }
    const ikind = readU8(buf, cur); // v13: index_kind byte (0 = btree, 1 = GIN); v20: 2 = GiST
    if (ikind > 2) throw engineError("data_corrupted", "unsupported index kind");
    // bit6 has_opclass_deps (v86): only a GiST index (v88: or a GIN index) keys a host opclass.
    if ((iflags & 0b100_0000) !== 0 && ikind !== 2 && ikind !== 1) {
      throw engineError("data_corrupted", "a non-GiST index with host opclass dependencies");
    }
    const hasExpr = keys.some((k) => k.kind === "expr");
    if (ikind === 1 && hasExpr) {
      throw engineError("data_corrupted", "a GIN index cannot have an expression key");
    }
    if (ikind === 2) {
      if (iflags & 1) throw engineError("data_corrupted", "a GiST index cannot be unique");
      for (const key of keys) {
        if (key.kind === "column") continue;
        const code = readU8(buf, cur);
        if (code === 17) key.gistType = rangeT(readRangeElementType(buf, cur, ld));
        else if (code === TYPE_REF_SCALAR) key.gistType = ld.readType(buf, cur, false).type;
        else throw engineError("data_corrupted", "invalid GiST expression result type");
      }
    }
    const hasPredicate = (iflags & 0b10) !== 0;
    // A partial index is B-tree (indexes.md §9) or the GiST index of a partial exclusion constraint
    // (v45, gist.md §7.1 — checked against the exclusion list once the table is decoded): bit1 with a
    // GIN kind is corrupt.
    if (hasPredicate && ikind === 1) {
      throw engineError("data_corrupted", "a gin index cannot be partial");
    }
    // v27: the partial-index predicate canonical text follows index_kind (bit1 set) — re-parse
    // it; text this binary cannot parse is kept, unparsed (unparsable-definitions.md).
    let predicate: { exprText: string; expr: Expr; unparsed?: true } | undefined;
    if (hasPredicate) {
      const exprText = readString(buf, cur);
      predicate = { exprText, ...parseStoredExpression(exprText) };
    }
    // v31: the host-function dependency list follows the predicate (bit2 set) — extensibility.md
    // §8.1. Expressions and predicates can reference host functions.
    const hasHostDeps = (iflags & 0b100) !== 0;
    // Only a btree index or a GiST index carries one: a partial one's predicate (a partial
    // exclusion, v45), or (v87) the host operators of the exclusion it backs, checked with the table.
    if (hasHostDeps && ikind !== 0 && ikind !== 2) {
      throw engineError(
        "data_corrupted",
        "a non-btree index cannot have host-function dependencies",
      );
    }
    let hostDeps: HostFuncDep[] | undefined;
    if (hasHostDeps) hostDeps = readHostDeps(buf, cur, ld);
    let timezoneDeps: TimeZoneDeps | undefined;
    if ((iflags & 8) !== 0) {
      if (ikind !== 0 && !(ikind === 2 && (hasPredicate || hasExpr)))
        throw engineError("data_corrupted", "a non-btree index cannot have timezone dependencies");
      const dynamic = readU8(buf, cur);
      const count = readU16(buf, cur);
      if (dynamic > 1 || (dynamic === 0 && count === 0))
        throw engineError("data_corrupted", "invalid timezone dependency header");
      timezoneDeps = { dynamic: dynamic === 1, zones: [] };
      for (let d = 0; d < count; d++) {
        const name = readString(buf, cur);
        const version = readString(buf, cur);
        const checksum = readU32(buf, cur);
        const prev = timezoneDeps.zones.at(-1);
        if (
          name === "" ||
          version === "" ||
          (prev !== undefined && compareTextC(prev.name, name) >= 0)
        ) {
          throw engineError("data_corrupted", "invalid timezone dependency order or name/version");
        }
        timezoneDeps.zones.push({ name, version, checksum });
      }
    }
    // v46: bit4 has_key_options — one option byte per key element (bit0 desc, bit1 nulls_first; the
    // rest reserved), B-tree only, and never all-default (the writer omits that list).
    let orders: KeyOrder[] | undefined;
    if ((iflags & 0b1_0000) !== 0) {
      if (ikind !== 0)
        throw engineError("data_corrupted", "a non-btree index cannot have key options");
      orders = [];
      for (let j = 0; j < keys.length; j++) {
        const o = keyOrderFromByte(readU8(buf, cur));
        if (o === null) throw engineError("data_corrupted", "reserved index key option bit set");
        orders.push(o);
      }
      if (orders.every(keyOrderIsDefault))
        throw engineError("data_corrupted", "index key options are all default");
    }
    // v86: bit6 has_opclass_deps — u16 count (≥ 1, ≤ the key count) ‖ per dependency a type
    // reference (no typmod) ‖ u16 opclass name ‖ u16 component ‖ u32 version.
    let opclassDeps: HostOpclassDep[] | undefined;
    if ((iflags & 0b100_0000) !== 0) {
      const n = readU16(buf, cur);
      if (n === 0 || n > keys.length) {
        throw engineError("data_corrupted", "invalid host opclass dependency count");
      }
      opclassDeps = [];
      for (let d = 0; d < n; d++) {
        const type = ld.readSig(buf, cur);
        const opclass = readString(buf, cur);
        const componentId = readString(buf, cur);
        const version = readU32(buf, cur);
        if (!sigIsRegistered(type) || opclass === "" || componentId === "") {
          throw engineError("data_corrupted", "invalid host opclass dependency");
        }
        opclassDeps.push({ type, opclass, componentId, version });
      }
    }
    indexes.push({
      name: iname,
      keys,
      unique: (iflags & 0b01) !== 0,
      constraint: (iflags & 0b10_0000) !== 0,
      kind: ikind === 2 ? "gist" : ikind === 1 ? "gin" : "btree",
      predicate,
      hostDeps,
      timezoneDeps,
      orders,
      ...(opclassDeps !== undefined ? { opclassDeps } : {}),
    });
  }
  // Foreign keys (v11): name + local ordinals + referenced table + referenced ordinals + the
  // actions byte, in the catalog's (name byte order ascending) order — a reader trusts the
  // order. The local ordinals index THIS table; the referenced ordinals index the PARENT (whose
  // entry may be decoded later, so they are not cross-checked here — the writer keeps them
  // valid; a structurally impossible FK is rejected below).
  const fkCount = readU16(buf, cur);
  const fks: ForeignKey[] = [];
  for (let i = 0; i < fkCount; i++) {
    const fname = readString(buf, cur);
    const lc = readU16(buf, cur);
    if (lc === 0) throw engineError("data_corrupted", "foreign key with no columns");
    const cols: number[] = [];
    for (let j = 0; j < lc; j++) {
      const ord = readU16(buf, cur);
      if (ord >= columns.length) {
        throw engineError("data_corrupted", "invalid foreign-key column ordinal");
      }
      cols.push(ord);
    }
    const refTable = readString(buf, cur);
    const rc = readU16(buf, cur);
    if (rc !== lc) {
      throw engineError(
        "data_corrupted",
        "foreign-key referencing/referenced column count mismatch",
      );
    }
    const refCols: number[] = [];
    for (let j = 0; j < rc; j++) refCols.push(readU16(buf, cur));
    const actions = readU8(buf, cur);
    if ((actions & 0b1000_0000) !== 0) {
      throw engineError("data_corrupted", "reserved foreign-key action bit set");
    }
    fks.push({
      name: fname,
      columns: cols,
      refTable,
      refColumns: refCols,
      matchFull: (actions & 0b100_0000) !== 0,
      onDelete: fkActionFromCode(actions & 0b111),
      onUpdate: fkActionFromCode((actions >> 3) & 0b111),
    });
  }
  // EXCLUDE constraints (v21): name + backing GiST index name + the (column ordinal, operator)
  // element vector, in name order (spec/design/gist.md §7/§8).
  const excCount = readU16(buf, cur);
  const exclusions: ExclusionConstraint[] = [];
  for (let i = 0; i < excCount; i++) {
    const ename = readString(buf, cur);
    const iname = readString(buf, cur);
    const ec = readU16(buf, cur);
    if (ec === 0) throw engineError("data_corrupted", "exclusion constraint with no elements");
    const elements: ExclusionElement[] = [];
    for (let j = 0; j < ec; j++) {
      const ord = readU16(buf, cur);
      if (ord >= columns.length) {
        throw engineError("data_corrupted", "invalid exclusion-constraint column ordinal");
      }
      const opb = readU8(buf, cur);
      if (opb > 2)
        throw engineError("data_corrupted", "unsupported exclusion-constraint operator code");
      if (opb === 2) {
        // v87: u16 symbol ‖ the right operand's type reference.
        const symbol = readString(buf, cur);
        if (symbol === "") {
          throw engineError(
            "data_corrupted",
            "an exclusion-constraint host operator with no symbol",
          );
        }
        const right = ld.readSig(buf, cur);
        elements.push({ column: ord, op: "host", symbol, right });
        continue;
      }
      elements.push({ column: ord, op: opb === 1 ? "equal" : "overlaps" });
    }
    exclusions.push({ name: ename, index: iname, elements });
  }
  return { name, columns, pk, checks, indexes, fks, exclusions };
}

// checkValueEnd refuses a value whose body was read past its own end. The walk over a body reads from
// the whole page, so a corrupt length in it could otherwise take bytes of the next value.
function checkValueEnd(cur: Cursor, end: number): void {
  if (cur.pos > end) throw engineError("data_corrupted", "a value runs past its end");
}

// readValueLazy reads one value lazily (spec/design/large-values.md §14): inline-plain and NULL
// decode as today, but an external/compressed form becomes an unfetched reference holding exactly
// the record's pointer fields — no chain read, no decompression. The scan layer resolves the
// references for the columns a query touches (resolveUnfetched); a commit writes the rest from
// their stored bytes, keeping their chains (large-values.md §15); a value the static touched set missed
// self-resolves from the tyref + paging handles stamped here (resolveUnfetchedSelf — the B4
// demand-fault backstop, bplus-reshape.md §5). paging may be null for a DEAD handle (the open-time
// reachability walk discards the value right after chain-marking).
function readValueLazy(
  tyref: TypeRef,
  buf: Uint8Array,
  start: number,
  end: number,
  paging: SharedPaging | null,
  tagLen: number,
): Value {
  const ty = tyref.cols[tyref.idx]!;
  const cur = { pos: start };
  const tag = readU8(buf, cur);
  // An inline-plain text / bytea / json value (format.md "Leaf node", v52): the tag 0x05 and the
  // content, the rest of the span. Deferred like the 0x00 form, as a view of the page: an
  // inline-deferred string's bytes are its content alone.
  if (tag === TAG_INLINE_BARE) {
    if (!stringPayload(ty))
      throw engineError("data_corrupted", "bare inline form on a non-string column");
    if (end > buf.length) throw engineError("data_corrupted", "PAX leaf value offset out of range");
    return {
      kind: "unfetched",
      ref: {
        form: 0x00,
        firstPage: 0,
        storedLen: 0,
        rawLen: 0,
        comp: buf.subarray(cur.pos, end),
        ty: tyref,
        paging: null,
      },
    };
  }
  // A present inline value (lazy-record.md §12, L3): a variable-length / structured body (the
  // isSpillable set — §6) is DEFERRED as an unfetched (form 0x00) referencing the shared page block —
  // FORM (a), zero-copy (§5a): keep the span as a SUBARRAY view of the faulted page block instead of
  // copying it. A Uint8Array subarray shares (and keeps alive under GC) the page block's ArrayBuffer,
  // so the leaf's one page block stays resident and is shared by every deferred value in it (the
  // scan-emit clone is then a view copy, never a byte copy) — resident leaf memory tracks ≈ pageSize,
  // the honest buffer-pool bound (§9). The block is read fresh per fault (BlockStore.readAt) and
  // never mutated after decode (copy-on-write commits write new pages), so the view is stable. A
  // fixed-width scalar is decoded eagerly (deferring it buys nothing — §6). resolveUnfetched
  // reconstructs a touched one from the span, byte-identically (readInlineBody in construct mode).
  if (tag === 0x00) {
    // A leaf stores an inline string as tag 0x05 and its bytes.
    if (stringPayload(ty))
      throw engineError(
        "data_corrupted",
        "length-prefixed inline form on a string column of a leaf",
      );
    if (isSpillable(ty)) {
      const body = inlineBodySpan(ty, buf, cur);
      checkValueEnd(cur, end);
      return {
        kind: "unfetched",
        ref: {
          form: 0x00,
          firstPage: 0,
          storedLen: 0,
          rawLen: 0,
          comp: body,
          ty: tyref,
          paging: null,
        },
      };
    }
    const v = readInlineBody(ty, buf, cur, "construct");
    checkValueEnd(cur, end);
    return v;
  }
  if (tag === 0x01) return nullValue();
  if (tag === TAG_EXTERNAL) {
    const first = readU32(buf, cur);
    const len = readU32(buf, cur);
    const firstTag = tagLen === 0 ? undefined : take(buf, cur, tagLen).slice();
    return {
      kind: "unfetched",
      ref: {
        form: TAG_EXTERNAL,
        firstPage: first,
        firstTag,
        storedLen: len,
        rawLen: 0,
        comp: undefined,
        ty: tyref,
        paging,
      },
    };
  }
  if (tag === TAG_INLINE_COMP) {
    const rawLen = readU32(buf, cur);
    const compLen = readU16(buf, cur);
    // As for inline strings, the immutable page owns the bytes. Keep
    // a view so a metadata read never copies the compressed payload.
    const comp = take(buf, cur, compLen);
    return {
      kind: "unfetched",
      ref: {
        form: TAG_INLINE_COMP,
        firstPage: 0,
        storedLen: 0,
        rawLen,
        comp,
        ty: tyref,
        paging: null,
      },
    };
  }
  if (tag === TAG_EXTERNAL_COMP) {
    const first = readU32(buf, cur);
    const stored = readU32(buf, cur);
    const rawLen = readU32(buf, cur);
    const firstTag = tagLen === 0 ? undefined : take(buf, cur, tagLen).slice();
    return {
      kind: "unfetched",
      ref: {
        form: TAG_EXTERNAL_COMP,
        firstPage: first,
        firstTag,
        storedLen: stored,
        rawLen,
        comp: undefined,
        ty: tyref,
        paging,
      },
    };
  }
  throw engineError("data_corrupted", "invalid value presence tag");
}

// resolveUnfetched materializes an unfetched reference into its plain Value
// (spec/design/large-values.md §14): gather the overflow chain through `fetch` for an external
// form, decompress a compressed one, and reconstruct by column type. Decompression errors are
// data_corrupted, surfaced only when the value is actually touched.
// fetch reads the body page a (page, tag) pointer names; tagLen is the chain pages' successor-tag
// width (encrypted.md §2; 0 in a plaintext file).
export function resolveUnfetched(
  ty: ColType,
  ref: Unfetched,
  fetch: (page: number, tag: Uint8Array) => Uint8Array,
  tagLen = 0,
): Value {
  return runSync(
    resolveUnfetchedSteps(ty, ref, (page, tag) => ioSteps(() => fetch(page, tag)), tagLen),
  );
}

export function* resolveUnfetchedSteps(
  ty: ColType,
  ref: Unfetched,
  fetch: PageFetch,
  tagLen = 0,
): Steps<Value> {
  const sink: number[] = [];
  if (ref.form === 0x00) {
    // Inline-deferred (lazy-record.md §5b, L2): the bytes are already owned — no chain read, no
    // decompression. Re-run the decoder over the captured span in construct mode.
    // A text / bytea / json value's deferred bytes are its content alone (it is stored bare).
    if (stringPayload(ty)) return valueFromPayload(ty, ref.comp!);
    return readInlineBody(ty, ref.comp!, { pos: 0 }, "construct");
  }
  if (ref.form === TAG_EXTERNAL) {
    return valueFromPayload(
      ty,
      yield* readOverflowChainSteps(
        ref.firstPage,
        ref.firstTag ?? NO_TAG,
        ref.storedLen,
        fetch,
        tagLen,
        sink,
      ),
    );
  }
  if (ref.form === TAG_INLINE_COMP) {
    return valueFromPayload(ty, lz4Decompress(ref.comp!, ref.rawLen));
  }
  if (ref.form === TAG_EXTERNAL_COMP) {
    const comp = yield* readOverflowChainSteps(
      ref.firstPage,
      ref.firstTag ?? NO_TAG,
      ref.storedLen,
      fetch,
      tagLen,
      sink,
    );
    // Plain text consumes the validated block synchronously and owns its
    // decoded string. Never expose scratch to a carrier or host decoder.
    const scratch =
      ty.kind === "scalar" && !ty.host && isTextLike(ty.scalar) && ref.rawLen <= DECODE_PREALLOC_CAP
        ? ref.paging?.textScratch?.()
        : undefined;
    return valueFromPayload(ty, lz4Decompress(comp, ref.rawLen, scratch));
  }
  throw engineError("data_corrupted", "invalid unfetched value form");
}

// A direct unpadded text length still consumes the entire value (§21).
// Fetch the chain once even if a non-ASCII literal requires expansion.
export function* textCharactersSteps(ref: Unfetched): Steps<number> {
  if (isSentinelTypeRef(ref.ty)) {
    throw new Error("BUG: unfetched large value escaped the storage layer (spill pass-through)");
  }
  let bytes: Uint8Array;
  if (ref.form === TAG_EXTERNAL || ref.form === TAG_EXTERNAL_COMP) {
    const paging = ref.paging;
    if (!paging) throw new Error("a deferred external value carries no paging handle");
    bytes = yield* readOverflowChainSteps(
      ref.firstPage,
      ref.firstTag ?? NO_TAG,
      ref.storedLen,
      (p, tag) => paging.readBodySteps(p, tag, "overflow"),
      paging.cap().tag,
      [],
    );
  } else if (ref.form === 0x00 || ref.form === TAG_INLINE_COMP) {
    bytes = ref.comp!;
  } else {
    throw engineError("data_corrupted", "invalid unfetched value form");
  }
  if (ref.form === TAG_INLINE_COMP || ref.form === TAG_EXTERNAL_COMP) {
    if (lz4Ascii(bytes, ref.rawLen)) return ref.rawLen;
    const scratch = ref.rawLen <= DECODE_PREALLOC_CAP ? ref.paging?.textScratch?.() : undefined;
    const run = { start: 0, offset: 0, length: 0 };
    bytes = lz4Decompress(bytes, ref.rawLen, scratch, run);
    // The source and the copies all start with the same byte. If it's
    // a continuation byte, validate the complete decoded string below.
    if (run.length > 0 && (bytes[run.start]! & 0xc0) !== 0x80) {
      // Validate one source period and count every complete copy. A
      // partial period and the following bytes can share a scalar.
      const source = run.start - run.offset;
      const copies = Math.floor(run.length / run.offset);
      const before = utf8CodePoints(bytes, 0, source);
      const period = utf8CodePoints(bytes, source, run.start);
      const tail = utf8CodePoints(bytes, run.start + copies * run.offset, bytes.length);
      if (before >= 0 && period >= 0 && tail >= 0) return before + period * (1 + copies) + tail;
      throw engineError("data_corrupted", "non-UTF-8 text value");
    }
  }
  return codePointCount(decodeStoredText(bytes));
}

// resolveUnfetchedSelf resolves a deferred value FROM ITS OWN CARRIED HANDLES — the B4 demand-fault
// backstop (spec/design/bplus-reshape.md §5/§6): the evaluator's column access calls this when the
// static touched set missed a value, so a prediction miss is a deterministic on-demand fetch —
// never a NULL-fold, never wrong rows. The fetch is deliberately UNMETERED (metering it would make
// cost depend on prediction quality rather than the spec'd static set — §6); the touched set stays
// the cost basis + prefetch hint. A spill-run-file reload carries sentinel handles (spill.ts — it
// rides the sort output unread by contract), so touching one stays the loud pre-B4 poison.
export function resolveUnfetchedSelf(ref: Unfetched): Value {
  return runSync(resolveUnfetchedSelfSteps(ref));
}

export function* resolveUnfetchedSelfSteps(ref: Unfetched): Steps<Value> {
  if (isSentinelTypeRef(ref.ty)) {
    throw new Error("BUG: unfetched large value escaped the storage layer (spill pass-through)");
  }
  const ty = ref.ty.cols[ref.ty.idx]!;
  if (ref.form === 0x00 || ref.form === TAG_INLINE_COMP) {
    // Inline forms own their bytes — no pager involved.
    const fetch = (_page: number): Uint8Array => {
      throw new Error("an inline deferred value reads no overflow pages");
    };
    return yield* resolveUnfetchedSteps(ty, ref, (page) => ioSteps(() => fetch(page)), 0);
  }
  // A deferred external value is reachable only through a snapshot whose stores hold the paging
  // context, so a dead handle here is an internal wiring bug (the reachability walk's values never
  // escape chain-marking).
  const paging = ref.paging;
  if (paging === null) {
    throw new Error("a deferred external value carries no paging handle");
  }
  return yield* resolveUnfetchedSteps(
    ty,
    ref,
    (p, tag) => paging.readBodySteps(p, tag, "overflow"),
    paging.cap().tag,
  );
}

// chainPages returns the page indices of the overflow chain carrying `length` payload bytes from
// `first`, following next_page hops and reading HEADERS only — no payload assembly, no
// decompression (spec/design/large-values.md §14). The open-time reachability walk marks live
// chains with this, so opening a file never materializes its large values.
export function chainPages(
  first: number,
  length: number,
  fetch: (page: number, tag: Uint8Array) => Uint8Array,
  firstTag: Uint8Array = NO_TAG,
  tagLen = 0,
): number[] {
  return runSync(
    chainPagesSteps(
      first,
      firstTag,
      length,
      (page, tag) => ioSteps(() => fetch(page, tag)),
      tagLen,
    ),
  );
}

function* chainPagesSteps(
  first: number,
  firstTag: Uint8Array,
  length: number,
  fetch: PageFetch,
  tagLen: number,
): Steps<number[]> {
  const out: number[] = [];
  const seen = new Set<number>();
  let gathered = 0;
  let p = first;
  let tag = firstTag;
  while (gathered < length) {
    if (p === 0)
      throw engineError("data_corrupted", "overflow chain ended before the value length");
    if (seen.has(p)) throw engineError("data_corrupted", "overflow chain revisits a page");
    seen.add(p);
    out.push(p);
    const pg = parsePage(yield* fetch(p, tag));
    if (pg.pageType !== PAGE_OVERFLOW)
      throw engineError("data_corrupted", "expected an overflow page");
    const link = chainContent(pg, tagLen);
    const n = pg.itemCount;
    if (n === 0 || n > link.content.length || gathered + n > length) {
      throw engineError("data_corrupted", "overflow page slab out of range");
    }
    gathered += n;
    p = link.next;
    tag = link.nextTag;
  }
  return out;
}

// markChains adds the overflow chain pages a lazily-decoded row references to `reached` (the
// free-list reachability walk), via the header-only chainPages hop.
function* markChainsSteps(
  row: Row,
  fetch: PageFetch,
  tagLen: number,
  reached: Set<number>,
): Steps<void> {
  for (const v of row) {
    // Inline forms (0x00 inline-deferred, 0x03 inline-compressed) live in the record — no chain.
    if (v.kind !== "unfetched" || v.ref.form === 0x00 || v.ref.form === TAG_INLINE_COMP) continue;
    const pages = yield* chainPagesSteps(
      v.ref.firstPage,
      v.ref.firstTag ?? NO_TAG,
      v.ref.storedLen,
      fetch,
      tagLen,
    );
    for (const p of pages) reached.add(p);
  }
}

// readValue reads one value via the value codec (inverse of encodeValue). The presence tag is read
// first: 0x00 an inline body, 0x01 NULL, 0x02 an external pointer (u32 first_page + u32 len) whose
// payload is gathered from the overflow chain via `fetch` and reconstructed by type (large-values.md
// §12). Pages visited while following a chain are pushed to `ovfOut` for the free-list walk.
function readValue(
  ty: ColType,
  buf: Uint8Array,
  cur: Cursor,
  fetch: ((page: number) => Uint8Array) | null,
  ovfOut: number[],
): Value {
  const tag = readU8(buf, cur);
  if (tag === 0x00) return readInlineBody(ty, buf, cur, "construct");
  if (tag === 0x01) return nullValue();
  if (tag === TAG_EXTERNAL) {
    const first = readU32(buf, cur);
    const len = readU32(buf, cur);
    if (fetch === null)
      throw engineError("data_corrupted", "external value with no overflow reader");
    return valueFromPayload(ty, readOverflowChain(first, NO_TAG, len, fetch, 0, ovfOut));
  }
  if (tag === TAG_INLINE_COMP) {
    const rawLen = readU32(buf, cur);
    const compLen = readU16(buf, cur);
    const comp = take(buf, cur, compLen);
    return valueFromPayload(ty, lz4Decompress(comp, rawLen));
  }
  if (tag === TAG_EXTERNAL_COMP) {
    const first = readU32(buf, cur);
    const stored = readU32(buf, cur);
    const rawLen = readU32(buf, cur);
    if (fetch === null)
      throw engineError("data_corrupted", "external value with no overflow reader");
    const comp = readOverflowChain(first, NO_TAG, stored, fetch, 0, ovfOut);
    return valueFromPayload(ty, lz4Decompress(comp, rawLen));
  }
  throw engineError("data_corrupted", "invalid value presence tag");
}

// DecodeMode selects whether the value decoder CONSTRUCTS each leaf Value ("construct") or merely
// ADVANCES the cursor past its body ("skip") — spec/design/lazy-record.md §6. Both modes run the
// identical cursor-advancing reads (the same length / tag / count reads and the same recursion), so a
// skip walk finds every column boundary identically to a construct decode by construction: the
// zero-drift property the lazy-record reshape rests on. "skip" omits only the expensive leaf
// construction (the UTF-8 decode, the Decimal, the JsonNode / Value[] tree) and the content
// validation bundled with it; fixed-width scalars are cheap and stay eager either way (§6). A
// "skip"-mode return is an unobserved placeholder — callers use only the advanced cursor (see
// inlineBodySpan). A plain string-literal union (no enum), so it erases under type-stripping.
type DecodeMode = "construct" | "skip";

// readInlineBody reads the present-value body (after a 0x00 tag) for any ColType: a scalar via
// readInlineScalar, or a composite via readCompositeBody (spec/design/composite.md §4). mode selects
// construct vs. skip (DecodeMode).
export function readInlineBody(ty: ColType, buf: Uint8Array, cur: Cursor, mode: DecodeMode): Value {
  if (ty.kind === "composite") return readCompositeBody(ty, buf, cur, mode);
  if (ty.kind === "enum") return readEnumBody(ty.t, buf, cur, mode);
  if (ty.kind === "array") return readArrayBody(ty, buf, cur, mode);
  if (ty.kind === "range") return readRangeBody(ty.elem, buf, cur, mode);
  if (ty.fixedDec !== undefined) {
    // A fixed-width decimal slot (format.md v51; a decimal_io host column's from v89, wrapped in its
    // type).
    const v = readFixedDecimal(ty.fixedDec, buf, cur, mode);
    return ty.host !== undefined ? slotDecimal(ty.host, v) : v;
  }
  if (ty.host !== undefined)
    return readHostInline(ty.host, ty.scalar, ty.hostWidth!, buf, cur, mode);
  return readInlineScalar(ty.scalar, buf, cur, mode);
}

// readHostInline decodes a host value's present inline body by the class its use stores in
// (host-types.md §8; the use's carrier scalar and bytes width, layout-classes.md §13.7 7i): an integer
// class's as the integer of its width, the bool class's as a boolean's byte, a bytes(n) class's as its
// n raw bytes, a varbytes class's as a bytea body; each carrying the type in its registered form.
function readHostInline(
  e: HostTypeEntry,
  carrier: ScalarType,
  width: number,
  buf: Uint8Array,
  cur: Cursor,
  mode: DecodeMode,
): Value {
  // The preloaded bytea (layout-classes.md §13.7): its length-prefixed body under its entry.
  if (e === BYTEA_HOST) return readByteaBody(buf, cur, mode);
  if (carrier === "i16" || carrier === "i32" || carrier === "i64") {
    // An integer class's value, a built-in's stored range checked (time's, XX001).
    return storedIntValueOf(e, readIntBody(carrier, buf, cur));
  }
  if (carrier === "boolean") {
    // A bool class's one-byte body, as a boolean's (host-types.md §8).
    const v = readInlineScalar("boolean", buf, cur, mode);
    return v.kind === "bool" ? hostBoolValueOf(e, v.value) : v;
  }
  if (carrier === "bytes") {
    const b = take(buf, cur, width);
    if (mode === "skip") return nullValue();
    return hostValueOf(e, b.slice());
  }
  // The jsonb class's tagged-node tree, the interval class's three fields, a float's bits or a
  // decimal's body: the built-in's inline value ({kind: "jsonb"}, {kind: "interval"}, …), as the
  // class's carrier reads it (builtin-registration.md §3.6 item 5), a host type's carrying the type
  // (§7 step 6c item 6d).
  if (
    isJsonbCarrier(carrier) ||
    isInterval(carrier) ||
    carrier === "f32" ||
    carrier === "f64" ||
    carrier === "decimal"
  ) {
    const v = readInlineScalar(carrier, buf, cur, mode);
    if (!e.carriesClass || mode !== "construct" || v.kind === "null") return v;
    return hostClassValueOf(e, v as CarriedValue);
  }
  // A string-valued inline type's body (json's): its inline value, UTF-8 checked, read in place.
  if (e.stringInput !== null) {
    const bytes = takeVarbytes(buf, cur);
    if (mode === "skip") return nullValue(); // skip: no decode, no UTF-8 validation
    return storedHostValue(e, bytes);
  }
  // varbytes: a bytea body, under e.
  const v = readByteaBody(buf, cur, mode);
  return v.kind === "host" ? hostValueOf(e, v.body!) : v;
}

// readByteaBody decodes a present bytea body (varint length, then the bytes) as a value of the
// preloaded bytea type; NULL when mode only skips.
function readByteaBody(buf: Uint8Array, cur: Cursor, mode: DecodeMode): Value {
  const bytes = takeVarbytes(buf, cur);
  if (mode === "skip") return nullValue(); // skip: no copy
  // .slice() copies out of the page buffer so the value owns its bytes (no UTF-8 check).
  return byteaValue(bytes.slice());
}

// inlineBodySpan walks a present inline value body in "skip" mode and returns its byte span (a
// zero-copy subarray view) WITHOUT constructing the value (spec/design/lazy-record.md §6). The caller
// has already consumed the 0x00 present tag; this advances cur past the body exactly as readInlineBody
// in "construct" mode would — the same length reads, tag dispatch, and recursion — so the returned
// span equals the bytes a construct decode consumes, by construction (the zero-drift property). L2
// will use this to defer an inline value as its compact on-disk bytes; at L1 it is the seam,
// exercised by the cross-check test.
export function inlineBodySpan(ty: ColType, buf: Uint8Array, cur: Cursor): Uint8Array {
  const start = cur.pos;
  readInlineBody(ty, buf, cur, "skip");
  return buf.subarray(start, cur.pos);
}

// readEnumBody reads an enum value's present body (format.md v57): sort_key_len u8 ‖ sort key, mapped
// to the type's shared label entry. A key no label of the type has is XX001 (in both modes, like
// Rust: the lookup is the validation).
function readEnumBody(t: EnumType, buf: Uint8Array, cur: Cursor, mode: DecodeMode): Value {
  const n = readU8(buf, cur);
  const key = take(buf, cur, n);
  const entry = t.byKey(key);
  if (entry === undefined) {
    throw engineError("data_corrupted", `a stored value names no label of enum ${t.name}`);
  }
  return mode === "construct" ? { kind: "enum", e: entry } : nullValue();
}

// readRangeBody reads a range value's present BODY (after the 0x00 tag): inverse of encodeRangeBody
// (spec/design/ranges.md §4). Reads the flags byte; an EMPTY range stops there. Otherwise the
// finite lower bound (!LB_INF) then the finite upper bound (!UB_INF) are each read as the element's
// value-codec body (no presence tag). A reserved flag bit set is XX001. An infinite bound's
// inclusivity bit is canonically 0, but the body that produced the bytes already enforced that —
// rebuild the range value faithfully from the bits present.
export function readRangeBody(
  elem: ColType,
  buf: Uint8Array,
  cur: Cursor,
  mode: DecodeMode,
): Value {
  const flags = readU8(buf, cur);
  if ((flags & ~0x1f) !== 0)
    throw engineError("data_corrupted", "range flags has a reserved bit set");
  if ((flags & 0x01) !== 0) return mode === "skip" ? nullValue() : emptyRangeValue();
  const lbInf = (flags & 0x02) !== 0;
  const ubInf = (flags & 0x04) !== 0;
  // Each present bound is advanced past in both modes (the recursion is the cursor advance).
  const lower = lbInf ? null : readInlineBody(elem, buf, cur, mode);
  const upper = ubInf ? null : readInlineBody(elem, buf, cur, mode);
  if (mode === "skip") return nullValue();
  const lowerInc = (flags & 0x08) !== 0;
  const upperInc = (flags & 0x10) !== 0;
  // A writer stores only finalized ranges, whose finite bounds are ordered and, when equal, both
  // inclusive (anything else is the empty range). The range operators rely on that order.
  if (lower !== null && upper !== null) {
    const c = rangeElemCmp(lower, upper);
    if (c > 0 || (c === 0 && !(lowerInc && upperInc)))
      throw engineError("data_corrupted", "range bounds are out of order");
  }
  return rangeValue(lower, upper, lowerInc, upperInc);
}

// readArrayBody reads an array value's present BODY (after the 0x00 tag): inverse of encodeArrayBody
// (spec/design/array.md §4). Reads ndim/flags/per-dim (len, lb), then the optional null bitmap and
// the present element bodies (row-major). Accepts ndim 0 (empty) through 6 (MAXDIM); a higher ndim or
// an element-count overflow is XX001.
function readArrayBody(ty: ColType, buf: Uint8Array, cur: Cursor, mode: DecodeMode): Value {
  if (ty.kind !== "array") throw engineError("data_corrupted", "readArrayBody on a non-array type");
  const ndim = readU8(buf, cur);
  const flags = readU8(buf, cur);
  if ((flags & ~0x01) !== 0)
    throw engineError("data_corrupted", "array flags has a reserved bit set");
  if (ndim === 0) return mode === "skip" ? nullValue() : emptyArray(); // empty array
  if (ndim > 6) throw engineError("data_corrupted", "array ndim exceeds the maximum of 6");
  // dims/lbounds/bitmap are small and structural (n drives the loop, bitmap drives null handling), so
  // they are read in both modes — not the expensive leaf construction §6 skips.
  const dims: number[] = new Array(ndim);
  const lbounds: number[] = new Array(ndim);
  let n = 1;
  for (let d = 0; d < ndim; d++) {
    dims[d] = readU32(buf, cur);
    lbounds[d] = readU32(buf, cur) | 0; // lower bound (i32 two's-complement)
    // The upper bound lb + len - 1 must be an i32, as every array the engine builds is (array.md
    // §4); exact here since both operands are well inside the safe-integer range.
    const ub = lbounds[d]! + dims[d]! - 1;
    if (ub < -0x80000000 || ub > 0x7fffffff)
      throw engineError("data_corrupted", "array dimension bounds out of range");
    n *= dims[d]!;
    if (n > 0x7fffffff) throw engineError("data_corrupted", "array element count overflow");
  }
  const hasNulls = (flags & 0x01) !== 0;
  let bitmap: Uint8Array | null = null;
  if (hasNulls) bitmap = take(buf, cur, Math.ceil(n / 8));
  // Pushed, not preallocated: n is validated only as the element bodies behind it are read.
  const elements: Value[] | null = mode === "construct" ? [] : null;
  for (let i = 0; i < n; i++) {
    const isNull = hasNulls && (bitmap![i >> 3]! & (0x80 >> (i % 8))) !== 0;
    if (isNull) {
      if (elements) elements.push(nullValue());
    } else {
      const v = readInlineBody(ty.elem, buf, cur, mode); // advance in both modes
      if (elements) elements.push(v);
    }
  }
  if (!elements) return nullValue();
  return { kind: "array", dims, lbounds, elements };
}

// readCompositeBody reads a composite value's present BODY (after the 0x00 tag): the null bitmap then
// each present field's body in declaration order (inverse of encodeCompositeBody,
// spec/design/composite.md §4). A field whose bitmap bit is set is NULL and consumes no body bytes;
// otherwise its body is read recursively (no per-field presence tag).
function readCompositeBody(ty: ColType, buf: Uint8Array, cur: Cursor, mode: DecodeMode): Value {
  if (ty.kind !== "composite")
    throw engineError("data_corrupted", "readCompositeBody on a non-composite type");
  const fields = ty.fields;
  const nbytes = Math.ceil(fields.length / 8);
  const bitmap = take(buf, cur, nbytes); // structural — drives null handling
  const vals: Value[] | null = mode === "construct" ? new Array(fields.length) : null;
  for (let i = 0; i < fields.length; i++) {
    const isNull = (bitmap[i >> 3]! & (0x80 >> (i % 8))) !== 0;
    if (isNull) {
      if (vals) vals[i] = nullValue();
    } else {
      const v = readInlineBody(fields[i]!.type, buf, cur, mode); // advance in both modes
      if (vals) vals[i] = v;
    }
  }
  if (!vals) return nullValue();
  return compositeValue(vals);
}

// readInlineScalar reads the present-value body of a SCALAR (after a 0x00 tag): a fixed-width
// integer, a varint length + UTF-8 bytes for text, a single bool-byte, the decimal body, etc.
// (format.md *Value codec*).
function readInlineScalar(ty: ScalarType, buf: Uint8Array, cur: Cursor, mode: DecodeMode): Value {
  if (isTextLike(ty)) {
    const bytes = takeVarbytes(buf, cur);
    if (mode === "skip") return nullValue(); // skip: no decode, no UTF-8 validation (lazy-record.md §6)
    let str: string;
    try {
      str = UTF8_DECODE.decode(bytes);
    } catch {
      throw engineError("data_corrupted", "non-UTF-8 text value");
    }
    return isBpchar(ty) ? bpcharValue(str) : textValue(str);
  }
  if (isBool(ty)) {
    // Fixed-width (1 byte) — decoded eagerly even on the lazy path (§6); the validity check is cheap
    // and harmless in either mode.
    const b = readU8(buf, cur);
    if (b === 0x00) return boolValue(false);
    if (b === 0x01) return boolValue(true);
    throw engineError("data_corrupted", "invalid boolean value byte");
  }
  if (ty === "decimal") return decodeDecimalBody(buf, cur, mode);
  if (isVarbytesCarrier(ty)) return readByteaBody(buf, cur, mode);
  if (isJsonbCarrier(ty)) {
    // jsonb: the self-delimiting tagged-node tree (spec/design/json.md §2).
    const node = decodeJsonbBody(buf, cur, mode);
    if (mode === "skip") return nullValue(); // skip: tree walked, not built
    return jsonbValue(node);
  }
  if (isBytesCarrier(ty)) {
    // A bytes(n) use decodes through readHostInline (its entry and width are the ColType's). Must
    // branch before the integer path — decodeInt would sign-flip.
    throw new Error("BUG: a bytes(n) use decodes through readHostInline");
  }
  if (ty === "f64") {
    // 8 IEEE bytes, big-endian; bits preserved verbatim (a stored -0/NaN round-trips). DataView
    // needs the byteOffset within the page buffer (take() does not copy).
    const b = take(buf, cur, 8);
    return float64Value(new DataView(b.buffer, b.byteOffset, b.byteLength).getFloat64(0, false));
  }
  if (ty === "f32") {
    // 4 IEEE bytes, big-endian; getFloat32 yields the exact binary32 value as a JS number, so
    // float32Value's Math.fround is a no-op (the bits already are binary32).
    const b = take(buf, cur, 4);
    return float32Value(new DataView(b.buffer, b.byteOffset, b.byteLength).getFloat32(0, false));
  }
  if (isInterval(ty)) {
    // Fixed 16-byte body: i32 months + i32 days + i64 micros, big-endian (no sign-flip).
    const b = take(buf, cur, 16);
    const dv = new DataView(b.buffer, b.byteOffset, b.byteLength);
    return intervalValue({
      months: dv.getInt32(0, false),
      days: dv.getInt32(4, false),
      micros: dv.getBigInt64(8, false),
    });
  }
  return intValue(readIntBody(ty, buf, cur));
}

// readIntBody decodes a fixed-width integer body in place (decodeIntAt — no subarray view per
// value; the leaf-fault hot path).

function readIntBody(ty: ScalarType, buf: Uint8Array, cur: Cursor): bigint {
  const w = widthBytes(ty);
  if (w > buf.length - cur.pos) {
    throw engineError("data_corrupted", "unexpected end of page data");
  }
  const v = decodeIntAt(ty, buf, cur.pos);
  cur.pos += w;
  return v;
}

// decodeDecimalBody decodes a decimal value's body — flags (sign), u16 scale, u16 ndigits, then that
// many base-10^4 groups (format.md). Shared by the inline path and by external reconstruction (a
// spilled decimal's chain payload is exactly this body — large-values.md §12).
function decodeDecimalBody(buf: Uint8Array, cur: Cursor, mode: DecodeMode): Value {
  const flags = readU8(buf, cur);
  const scale = readU16(buf, cur);
  const ndigits = readU16(buf, cur);
  // The stored groups are most-significant first and the limbs least-significant first: read each
  // group straight into its limb slot (Decimal.fromCodec's result, without the reversed copy).
  const limbs: number[] | null = mode === "construct" ? new Array(ndigits) : null;
  for (let i = 0; i < ndigits; i++) {
    const g = readU16(buf, cur); // advance in both modes
    if (g > 9999) throw engineError("data_corrupted", "decimal digit group out of range");
    if (limbs) limbs[ndigits - 1 - i] = g;
  }
  if (!limbs) return nullValue(); // skip-mode placeholder (no Decimal built)
  return decimalValue(Decimal.fromLimbs((flags & 1) !== 0, scale, limbs));
}

// readOverflowChain gathers `length` bytes of an external value's payload by following its overflow
// chain from `first` (large-values.md §12): each page is page_type 4, carries itemCount payload bytes,
// and chains via nextPage (0 terminates). Every visited page is pushed to `visited` (the free-list
// reachability walk). `fetch` returns a page's full block by index.
function readOverflowChain(
  first: number,
  firstTag: Uint8Array,
  length: number,
  fetch: (page: number, tag: Uint8Array) => Uint8Array,
  tagLen: number,
  visited: number[],
): Uint8Array {
  return runSync(
    readOverflowChainSteps(
      first,
      firstTag,
      length,
      (page, tag) => ioSteps(() => fetch(page, tag)),
      tagLen,
      visited,
    ),
  );
}

// In an encrypted file (tagLen 16) each chain page leads its payload with its successor's tag, which
// the next fetch checks (encrypted.md §2).
export function* readOverflowChainSteps(
  first: number,
  firstTag: Uint8Array,
  length: number,
  fetch: PageFetch,
  tagLen: number,
  visited: number[],
): Steps<Uint8Array> {
  // The stored length is validated only as the chain delivers it, so the buffer starts at most
  // DECODE_PREALLOC_CAP and grows with the data rather than letting one corrupt field size it.
  let out = new Uint8Array(Math.min(length, DECODE_PREALLOC_CAP));
  const seen = new Set<number>();
  let got = 0;
  let p = first;
  let tag = firstTag;
  while (got < length) {
    if (p === 0)
      throw engineError("data_corrupted", "overflow chain ended before the value length");
    if (seen.has(p)) throw engineError("data_corrupted", "overflow chain revisits a page");
    seen.add(p);
    visited.push(p);
    const pg = parsePage(yield* fetch(p, tag));
    if (pg.pageType !== PAGE_OVERFLOW)
      throw engineError("data_corrupted", "expected an overflow page");
    const link = chainContent(pg, tagLen);
    const n = pg.itemCount;
    if (n === 0 || n > link.content.length || got + n > length) {
      throw engineError("data_corrupted", "overflow page slab out of range");
    }
    if (got + n > out.length) {
      const grown = new Uint8Array(Math.min(length, Math.max(2 * out.length, got + n)));
      grown.set(out.subarray(0, got));
      out = grown;
    }
    out.set(link.content.subarray(0, n), got);
    got += n;
    p = link.next;
    tag = link.nextTag;
  }
  return out;
}

// DECODE_PREALLOC_CAP bounds an allocation sized from a stored length or count. The stored value is
// only validated as the bytes behind it are read, so trusting it up front would let one corrupt field
// size an allocation of gigabytes; past the cap, buffers grow as the data actually arrives.
const DECODE_PREALLOC_CAP = 1 << 16;

// --- bounds-checked big-endian readers over a payload cursor ---

function take(buf: Uint8Array, cur: Cursor, n: number): Uint8Array {
  // Compared against the remaining length so a huge stored length (a varint near 2^53) cannot lose
  // precision in a sum.
  if (n > buf.length - cur.pos) {
    throw engineError("data_corrupted", "unexpected end of page data");
  }
  const s = buf.subarray(cur.pos, cur.pos + n);
  cur.pos += n;
  return s;
}

// The scalar readers index the buffer directly — no subarray view per read. A leaf decode
// runs these hundreds of times per page, so per-read view allocations dominate fault cost.

function readU8(buf: Uint8Array, cur: Cursor): number {
  if (cur.pos + 1 > buf.length) {
    throw engineError("data_corrupted", "unexpected end of page data");
  }
  return buf[cur.pos++]!;
}

function readU16(buf: Uint8Array, cur: Cursor): number {
  if (cur.pos + 2 > buf.length) {
    throw engineError("data_corrupted", "unexpected end of page data");
  }
  const v = (buf[cur.pos]! << 8) | buf[cur.pos + 1]!;
  cur.pos += 2;
  return v;
}

// Caller has checked the four-byte field fits its span.
function u32At(buf: Uint8Array, p: number): number {
  return ((buf[p]! << 24) | (buf[p + 1]! << 16) | (buf[p + 2]! << 8) | buf[p + 3]!) >>> 0;
}

function readU32(buf: Uint8Array, cur: Cursor): number {
  if (cur.pos + 4 > buf.length) {
    throw engineError("data_corrupted", "unexpected end of page data");
  }
  const p = cur.pos;
  const v = u32At(buf, p);
  cur.pos += 4;
  return v;
}

// readI64 reads an 8-byte big-endian two's-complement i64 (the interval-micros / sequence-field
// encoding). Big-endian via DataView.
export function readI64(buf: Uint8Array, cur: Cursor): bigint {
  const b = take(buf, cur, 8);
  return new DataView(b.buffer, b.byteOffset, b.byteLength).getBigInt64(0, false);
}

function readString(buf: Uint8Array, cur: Cursor): string {
  const n = readU16(buf, cur);
  const s = take(buf, cur, n);
  try {
    return UTF8_DECODE.decode(s);
  } catch {
    throw engineError("data_corrupted", "non-UTF-8 name");
  }
}

// writeHostDeps writes the v31 host-function dependency list (spec/design/extensibility.md §8.1),
// shared by an index (v31) and a CHECK (v35, §7.1.3): u16 dep_count, then per dependency name ‖
// u16 arg_count ‖ argument type references ‖ the result's type reference ‖ component_id ‖ u32
// semantic_version ‖ u8 origin ‖ u16 role_count ‖ role strings (v91). SQL definitions use
// code-27 spellings throughout. Dependencies and the roles of each are already sorted.
function writeHostDeps(w: ByteWriter, dir: TypeDirWriter, deps: readonly HostFuncDep[]): void {
  w.u16(deps.length);
  for (const dep of deps) {
    wstr(w, dep.name);
    w.u16(dep.argTypes.length);
    for (let i = 0; i < dep.argTypes.length; i++) {
      const spelling = dep.argSpellings?.[i] ?? "";
      if (spelling !== "") writeSlotSpelling(w, spelling);
      else dir.sigRef(w, dep.argTypes[i]!);
    }
    if (dep.resultSpelling !== undefined && dep.resultSpelling !== "") {
      writeSlotSpelling(w, dep.resultSpelling);
    } else {
      dir.sigRef(w, dep.result);
    }
    wstr(w, dep.componentId);
    w.u32(dep.semanticVersion);
    w.u8(dep.file ? 1 : 0);
    w.u16(dep.roles.length);
    for (const role of dep.roles) wstr(w, role);
  }
}

// readHostDeps reads a list writeHostDeps wrote. An empty list is XX001: a flag bit announces it,
// so a writer never emits a zero count.
function readHostDeps(buf: Uint8Array, cur: Cursor, ld: TypeDirLoad): HostFuncDep[] {
  const depCount = readU16(buf, cur);
  if (depCount === 0) {
    throw engineError(
      "data_corrupted",
      "a host-function dependency flag with an empty dependency list",
    );
  }
  const deps: HostFuncDep[] = [];
  for (let d = 0; d < depCount; d++) {
    const name = readString(buf, cur);
    const ac = readU16(buf, cur);
    const argTypes: HostSig[] = [];
    let argSpellings: string[] | undefined;
    for (let a = 0; a < ac; a++) {
      const { sig, spelling } = readDepType(buf, cur, ld);
      if (spelling !== "" && argSpellings === undefined) argSpellings = new Array(ac).fill("");
      if (argSpellings !== undefined) argSpellings[a] = spelling;
      argTypes.push(sig);
    }
    const { sig: result, spelling: resultSpelling } = readDepType(buf, cur, ld);
    const componentId = readString(buf, cur);
    const semanticVersion = readU32(buf, cur);
    const origin = readU8(buf, cur);
    const count = readU16(buf, cur);
    if (
      origin > 1 ||
      count === 0 ||
      (origin === 1 && (resultSpelling === "" || argTypes.some((_, i) => !argSpellings?.[i])))
    ) {
      throw engineError("data_corrupted", "invalid function dependency origin or roles");
    }
    const roles: string[] = [];
    for (let i = 0; i < count; i++) {
      const role = readString(buf, cur);
      if (
        (role !== "" && role !== "::" && !isOperatorSymbol(role)) ||
        (i > 0 && compareTextC(roles[i - 1]!, role) >= 0)
      ) {
        throw engineError("data_corrupted", "invalid or unordered function dependency role");
      }
      roles.push(role);
    }
    const dep: HostFuncDep = {
      name,
      argTypes,
      result,
      componentId,
      semanticVersion,
      file: origin === 1,
      roles,
    };
    if (argSpellings !== undefined) dep.argSpellings = argSpellings;
    if (resultSpelling !== "") dep.resultSpelling = resultSpelling;
    deps.push(dep);
  }
  return deps;
}

// SLOT_SPELLING_REF is the code of a dependency's argument or result written as a generic
// signature's slot spelling, u16 length ‖ UTF-8 (format v85, builtin-registration.md §7 step 7b),
// beside code 26's type reference.
const SLOT_SPELLING_REF = 27;

// writeSlotSpelling writes a code-27 slot spelling.
function writeSlotSpelling(w: ByteWriter, spelling: string): void {
  w.u8(SLOT_SPELLING_REF);
  wstr(w, spelling);
}

// readDepType reads one argument or result of a persisted dependency: a code-26 type reference
// (spelling "") or a code-27 slot spelling (the type NO_SIG). An empty spelling is XX001.
function readDepType(
  buf: Uint8Array,
  cur: Cursor,
  ld: TypeDirLoad,
): { sig: HostSig; spelling: string } {
  if (cur.pos < buf.length && buf[cur.pos] === SLOT_SPELLING_REF) {
    cur.pos++;
    const spelling = readString(buf, cur);
    if (spelling === "") {
      throw engineError("data_corrupted", "an empty slot spelling in a host-function dependency");
    }
    return { sig: NO_SIG, spelling };
  }
  return { sig: ld.readSig(buf, cur), spelling: "" };
}

// --- integrity-check readers (spec/design/integrity-check.md; integrity.ts) ---
// The check walks the stored bytes itself, page by page, so it reuses the node codecs below without
// the resident-tree machinery: each reader throws data_corrupted (XX001) on bytes it cannot decode.

export const PAGE_TYPE_LEAF = PAGE_LEAF;
export const PAGE_TYPE_INTERIOR = PAGE_INTERIOR;

// LeafView is a parsed B+tree leaf for the integrity check: its keys (views into the page) and its
// column regions, from which each value is decoded on demand (decodeLeafValueSteps).
export type LeafView = { n: number; keys: Uint8Array[]; payload: Uint8Array; dirs: PaxDirs };

// parseLeafView parses a leaf page's payload of n records for colTypes (an index leaf has none).
export function parseLeafView(payload: Uint8Array, n: number, colTypes: ColType[]): LeafView {
  const dirs = parsePaxLeaf(payload, n, colTypes);
  const keys: Uint8Array[] = [];
  for (let i = 0; i < n; i++) keys.push(paxKey(payload, dirs, i));
  return { n, keys, payload, dirs };
}

// leafCanonical reports whether a parsed leaf is the writer's encoding of its own keys and stored
// values (integrity-check.md §3.2): the content-dependent choices of format.md "Leaf node" — the
// longest key prefix, stored exactly when it saves bytes, and each region's smallest kind — are part
// of the byte contract, which a reader otherwise does not re-derive. The fixed key length is the
// page's own.
export function leafCanonical(leaf: LeafView, colTypes: ColType[]): boolean {
  const { n, payload, dirs: d } = leaf;
  const k = colTypes.length;
  let head: Uint8Array;
  try {
    head = encodeLeafKeys(d.keyLen, leaf.keys);
  } catch {
    return false;
  }
  const regions = new Array<Uint8Array>(k);
  const bm = Math.ceil(n / 8);
  const sp: Span = { buf: payload, start: 0, end: 0 };
  for (let c = 0; c < k; c++) {
    const ty = colTypes[c]!;
    if (isElided(ty)) {
      regions[c] = EMPTY_BYTES;
      continue;
    }
    const w = fixedValueWidth(ty);
    if (w !== null) {
      // The plain form: kind 0, the null bitmap, the dense slots (a NULL's zero-filled).
      const fr = d.regions[c] as FixedRegion;
      const plain = new Uint8Array(1 + bm + n * w);
      for (let i = 0, o = 1 + bm; i < n; i++, o += w) {
        if (paxIsNull(payload, d, c, i)) {
          plain[1 + (i >> 3)]! |= 0x80 >> (i % 8);
        } else {
          paxFixedSpan(payload, d, fr, i, sp, FIXED_SPAN_SCRATCH);
          plain.set(sp.buf.subarray(sp.start, sp.end), o);
        }
      }
      regions[c] = fixedRegion(ty, w, n, plain);
      continue;
    }
    const vb = new Array<Uint8Array>(n);
    for (let i = 0; i < n; i++) {
      if (paxIsNull(payload, d, c, i)) {
        vb[i] = EMPTY_BYTES;
        continue;
      }
      paxSpan(payload, d, c, i, sp);
      if (sp.end > sp.buf.length) return false;
      vb[i] = sp.buf.slice(sp.start, sp.end); // a rebuilt span may share a scratch buffer
    }
    regions[c] = varRegion(ty, n, vb);
  }
  const want = assembleLeaf(head, regions);
  if (want.length > payload.length) return false;
  for (let i = 0; i < want.length; i++) if (want[i] !== payload[i]) return false;
  return true;
}

// leafValueTag reports a stored value's form: null for NULL, "fixed" for an untagged fixed-width slot,
// else its presence tag byte (TAG_EXTERNAL / TAG_EXTERNAL_COMP name an overflow chain).
export function leafValueTag(
  leaf: LeafView,
  colTypes: ColType[],
  i: number,
  c: number,
): number | "fixed" | null {
  if (paxIsNull(leaf.payload, leaf.dirs, c, i)) return null;
  if (fixedValueWidth(colTypes[c]!) !== null) return "fixed";
  const sp: Span = { buf: leaf.payload, start: 0, end: 0 };
  // A packed-array value is inline-plain by construction; its region is not rebuilt to say so.
  if (!paxChainSpan(leaf.payload, leaf.dirs, c, i, sp)) return 0x00;
  return sp.buf[sp.start] ?? null;
}

// isExternalTag reports whether a presence tag names an overflow chain.
export function isExternalTag(tag: number | "fixed" | null): boolean {
  return tag === TAG_EXTERNAL || tag === TAG_EXTERNAL_COMP;
}

// decodeLeafValueSteps fully decodes record i's column c: an out-of-line value's chain is gathered
// through fetch (tagLen its chain pages' successor-tag width) and decompressed, and every body is
// constructed, as a query touching the value would.
export function* decodeLeafValueSteps(
  leaf: LeafView,
  colTypes: ColType[],
  i: number,
  c: number,
  fetch: PageFetch,
  tagLen: number,
): Steps<Value> {
  if (paxIsNull(leaf.payload, leaf.dirs, c, i)) return nullValue();
  const ty = colTypes[c]!;
  const sp: Span = { buf: leaf.payload, start: 0, end: 0 };
  paxSpan(leaf.payload, leaf.dirs, c, i, sp);
  if (fixedValueWidth(ty) !== null)
    return readInlineBody(ty, sp.buf, { pos: sp.start }, "construct");
  const v = readValueLazy({ cols: colTypes, idx: c }, sp.buf, sp.start, sp.end, null, tagLen);
  if (v.kind !== "unfetched") return v;
  return yield* resolveUnfetchedSteps(ty, v.ref, fetch, tagLen);
}

// parseInterior parses a B+tree interior page's payload of n separators: its n+1 child pointers and
// its separator keys (format.md *Interior node*).
export function parseInterior(
  payload: Uint8Array,
  n: number,
  tagLen: number,
): { children: TreeRef[]; seps: Uint8Array[] } {
  const ptr = 4 + tagLen;
  if ((ptr + 4) * n + ptr > payload.length)
    throw engineError("data_corrupted", "B-tree interior item count overruns page");
  const cur = { pos: 0 };
  const children: TreeRef[] = [];
  for (let i = 0; i < n + 1; i++) children.push(readPointer(payload, cur, tagLen));
  return { children, seps: readSeparators(payload, cur, n) };
}

// chainPayload is a chain page's (catalog, free-list) successor and content (encrypted.md §2).
export function chainPayload(
  pg: Page,
  tagLen: number,
): { next: number; nextTag: Uint8Array; content: Uint8Array } {
  return chainContent(pg, tagLen);
}

// adoptImageCatalogSteps installs, in the snapshot create goes on running with, the catalog tree of
// the from-scratch image create just wrote (meta is that image's meta page): one leaf holding the
// database entry. The first commit then edits that tree, and the leaf it replaces is found by the
// orphan walk like any tree's node (format.md *Catalog*, *Commit*).
export function* adoptImageCatalogSteps(
  snap: Snapshot,
  paging: SharedPaging,
  meta: Uint8Array,
): Steps<void> {
  const mt = parseCommitMeta(meta, paging.pageSize(), 0xffff_ffff);
  if (mt === null) throw engineError("data_corrupted", "the image create wrote has no valid meta");
  adoptCatalogTree(
    snap,
    yield* loadCatalogTreeSteps(paging, { page: mt.rootPage, tag: mt.rootTag }, new RemapState()),
  );
}

// catalogImageEntries is the entries snap's catalog encodes to (format.md *Catalog*), in key order,
// with its trees at the pages the snapshot's committed stores name: each table and B-tree index
// store's root, and each GiST index's root as the snapshot recorded it (Snapshot.gistRoots). They are
// the entries the commit that published snap left in the catalog tree, so the integrity check
// compares the stored entries against them.
export function catalogImageEntries(snap: Snapshot, cap: Cap): CatEntry[] {
  const keys = [...snap.tables.keys()].sort(compareTextC);
  const ref = (n: PNode | null): TreeRef =>
    n === null || n.page === 0 ? NO_TREE : { page: n.page, tag: n.tag ?? NO_TAG };
  const state = new Map<string, Uint8Array>();
  for (const k of keys) {
    const store = snap.stores.get(k)!;
    const rowCount = store.count() ?? 0n;
    const root = ref(store.treeRoot());
    checkTableRowCount(root.page, rowCount);
    const indexRoots = snap.tables
      .get(k)!
      .indexes.map((idx) =>
        idx.kind === "gist"
          ? (snap.gistRoots.get(idx.name) ?? NO_TREE)
          : ref(snap.indexStore(idx.name).treeRoot()),
      );
    state.set(k, catStateBody({ root, rowCount, indexRoots }, cap));
  }
  return catAllEntries(snap, keys, state);
}
