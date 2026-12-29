//! Runtime values and three-valued comparison (CLAUDE.md §4).
//!
//! An integer value is held as an `i64` regardless of its declared column type (the
//! type governs range checks and key-encoding width, not the representation); a `text`
//! value holds its UTF-8 `String`; a `decimal` value holds an exact `Decimal`
//! (spec/design/decimal.md); a `bytea` value holds its raw `Vec<u8>`. Because
//! `Text`/`Decimal`/`Bytea` own heap data, `Value` is `Clone`, not `Copy` — the
//! comparison/render helpers borrow (`&self`, `&Value`) rather than consume, and the
//! executor clones a value only when reading it out of a stored row. A `uuid` value holds a
//! fixed `[u8; 16]` (stack, `Copy`-able, but `Value` stays `Clone` for the heap variants).

use crate::date;
use crate::decimal::Decimal;
use crate::error::{EngineError, Result as EngineResult, SqlState};
use crate::interval::{self, Interval};
use crate::json::{self, JsonNode};
use crate::timestamp;
use std::sync::Arc;

/// A runtime value: SQL NULL, an integer, a boolean, a text string, a decimal, or a byte string.
///
/// A `Bool` value is produced by comparisons and logical connectives, can be
/// projected/rendered, and — now that boolean is storable (spec/design/types.md §9) —
/// is stored in a boolean column. A NULL boolean (unknown) is represented as
/// `Value::Null`, so `{Bool(true), Bool(false), Null}` is the three-valued domain;
/// booleans compare by value, false < true. `Text` is a stored non-integer value; it
/// compares by the `C` collation (UTF-8 byte / code-point order — types.md §11). `Bytea`
/// is a raw byte string; it compares by unsigned byte order (types.md §13).
#[derive(Clone, Debug)]
#[non_exhaustive]
pub enum Value {
    /// SQL NULL.
    Null,
    /// A signed SQL integer of any width.
    Int(i64),
    /// Boolean.
    Bool(bool),
    /// IEEE 754 binary32 (`f32`/`real` — spec/design/float.md). Held as the native `f32`;
    /// the stored bits round-trip verbatim (a stored `-0.0` keeps its sign), but equality,
    /// ordering, and `DISTINCT`/`GROUP BY` use the PG TOTAL order (`-0 = +0`, `NaN = NaN`, NaN
    /// the largest value — §3), implemented in the manual `PartialEq`/`Eq`/`Hash` below.
    Float32(f32),
    /// IEEE 754 binary64 (`f64`/`double precision` — spec/design/float.md). Same total-order
    /// semantics as `Float32`, at binary64 width.
    Float64(f64),
    /// UTF-8 text.
    Text(String),
    /// A **bpchar** value — `char(n)` / `bpchar` (spec/design/bpchar.md §2): the string WITH its
    /// padding (a `char(n)` value is exactly `n` code points). Equality, hashing and ordering use
    /// the value with its trailing U+0020 spaces stripped ([`bpchar_trim`]), so every generic path
    /// (DISTINCT, GROUP BY, sort, hash join, min/max) gets the bpchar rule; render shows the padding.
    Bpchar(String),
    /// An exact base-10 decimal (spec/design/decimal.md). Its `PartialEq`/`Eq`/`Hash` are
    /// **value-canonical** (`1.5 == 1.50`), so DISTINCT/GROUP BY over decimals compare by
    /// value while `render` still preserves the display scale.
    Decimal(Decimal),
    /// A raw byte string (the bytea column type); compares by unsigned byte order (types.md §13).
    Bytea(Vec<u8>),
    /// A fixed 16-byte UUID (RFC 4122); compares by unsigned byte order over the 16 bytes
    /// (types.md §14). Held as `[u8; 16]`, so `PartialEq`/`Eq`/`Hash` (DISTINCT/GROUP BY) and
    /// `<` (ORDER BY) are the natural byte-wise unsigned operations.
    Uuid([u8; 16]),
    /// A zoneless `timestamp` — i64 microseconds since the Unix epoch (the two sentinels
    /// i64::MIN/i64::MAX are -infinity/+infinity). Compares by the instant (spec/design/timestamp.md).
    Timestamp(i64),
    /// A UTC-instant `timestamptz` — i64 microseconds since the Unix epoch. Distinct from
    /// `Timestamp` (it renders with a +00 suffix and never compares cross-family).
    Timestamptz(i64),
    /// A `date` — i32 days since the Unix epoch (the two sentinels i32::MIN/i32::MAX are
    /// -infinity/+infinity). Compares by the day count; renders `YYYY-MM-DD` (spec/design/date.md).
    Date(i32),
    /// A `time` of day — i64 microseconds since midnight, `0 ..= 86_400_000_000` (`24:00:00` at
    /// the top). Compares by the count; renders `HH:MM:SS[.ffffff]` (spec/design/time.md).
    Time(i64),
    /// An `interval` span — months/days/micros (spec/design/interval.md). Its `PartialEq`/`Eq`/
    /// `Hash` are **span-canonical** (`'1 mon' == '30 days'`), so DISTINCT/GROUP BY compare by the
    /// 128-bit span while `render` still preserves each value's field representation.
    Interval(Interval),
    /// A composite (row) value — an ordered list of field values, recursive (a field may itself
    /// be a `Composite`) — spec/design/composite.md §2. The field count and per-field types match
    /// the value's composite type; the storage codec / comparator / `record_out` all recurse over
    /// this list. `PartialEq`/`Eq`/`Hash` (DISTINCT/GROUP BY) and `eq3`/`lt3`/`gt3` are **structural**
    /// (element-wise), routed through the manual impls below so they never apply raw `==` to a
    /// float/decimal/interval field variant (the rule `Decimal`/`Interval` already follow).
    Composite(Vec<Value>),
    /// An **array** value (spec/design/array.md §2) — a shaped, row-major list of element values
    /// ([`ArrayVal`]). Shape (dimensionality, per-dimension lengths, lower bounds) is a property of
    /// the *value*, not the type (PG-faithful, CLAUDE.md §4); the whole value is one `i32[]`
    /// regardless of its `ndim`. A NULL element is `Value::Null` of the element type; the empty
    /// array `{}` is `ndim = 0` (no elements). Comparison uses PG **btree** semantics (NULLs
    /// comparable and mutually equal — *not* the composite 3VL rule, §5), so `PartialEq`/`Eq`/`Hash`
    /// (the DISTINCT/GROUP BY key) and the total-order `lt3`/`gt3` are structural — and, like
    /// `array_eq`/`array_cmp`, they consider dimensionality and lower bounds, so `[2:4]={1,2,3}`
    /// and `{1,2,3}` are distinct (§5).
    Array(ArrayVal),
    /// A **range** value (spec/design/ranges.md §4) — a range over a scalar element (subtype),
    /// either the distinguished `empty` or a non-empty `{lower, upper, lower_inc, upper_inc}` with
    /// a `None` bound meaning unbounded/infinite ([`RangeVal`]). The element type is carried by the
    /// value's *type*, not the value (like array); the bound `Value`s are element values. Discrete
    /// ranges (i32/i64/date) are stored CANONICAL (`[)`), so comparison/equality on the canonical
    /// form is structural — `PartialEq`/`Eq`/`Hash` (DISTINCT/GROUP BY) and the total-order
    /// `range_cmp` (R3) derive over the bound `Value`s' own canonical `Eq`/`Hash`.
    Range(RangeVal),
    /// A `json` value — JSON text stored VERBATIM (spec/design/json.md §4): the original UTF-8
    /// text, preserving whitespace, key order, and duplicate keys. NOT comparable (PG ships no
    /// btree/hash opclass — §5); `eq3`/`lt3`/`gt3` never reach it (the resolver maps any
    /// comparison attempt to 42883). Rendered verbatim (`json_out`).
    Json(String),
    /// A `jsonb` value — the canonical tagged-node tree ([`JsonNode`], spec/design/json.md §2):
    /// numbers exact `Decimal`, object keys deduped + sorted. Comparable by PG's total btree
    /// order (§5); `PartialEq`/`Eq`/`Hash` (DISTINCT/GROUP BY) are the structural derive, which
    /// is consistent with `JsonNode::cmp == Equal` (the canonical form makes structural equality
    /// the value equality). Rendered canonically (`jsonb_out`).
    Jsonb(JsonNode),
    /// A `jsonpath` value — the canonical normalized source text (spec/design/jsonpath.md, P1a).
    /// NOT comparable (the resolver maps any comparison to 42883); rendered as its text.
    JsonPath(String),
    /// An **enum** value (spec/design/enum.md §3): the label and its immutable sort key, shared
    /// from the type's label table. Equality, hashing and ordering use the sort key alone; render
    /// is the label. Only values of one enum type ever meet (the resolver's gate).
    Enum(Arc<crate::enum_type::EnumLabel>),
    /// A value of a **host type** (spec/design/host-types.md §3): its type and canonical body.
    /// Equality, hashing and ordering are the body's bytes (§1); it renders through the type's
    /// output. Build one with [`Value::host`]; read it with [`Value::host_type_name`] and
    /// [`Value::host_body`].
    Host(crate::host_type::HostValue),
    /// An **unfetched** large-value reference (spec/design/large-values.md §14): a stored
    /// external/compressed value loaded as its on-disk pointer instead of being materialized.
    /// Internal to the storage/scan layers — the scan layer resolves every column a query
    /// touches before the evaluator sees the row, so this variant must never reach a
    /// comparison, render, or encode. It is **poisoned**: those paths panic loudly (an engine
    /// bug), never read it as NULL.
    #[doc(hidden)]
    Unfetched(Unfetched),
}

/// The on-disk form an unfetched large value was stored in (spec/design/large-values.md §14;
/// spec/fileformat/format.md "Large values") — exactly the record's pointer fields, so the
/// scan layer can resolve it through the pager (and the cost walk can count its chain pages /
/// decompress slabs) without reading the value. Since B4 (bplus-reshape.md §5) every variant is
/// **self-resolving**: it carries its column type ([`TypeRef`]) and — for the external forms — a
/// `Weak` handle to its database's pager, so a value the static touched set missed is resolved
/// **on demand** at the evaluator's column access (the demand-fault backstop) instead of being
/// read as NULL or poisoning. `PartialEq`/`Hash` are manual and ignore the type/pager handles
/// (two references to the same stored bytes are equal whatever handle they rode in on).
#[derive(Clone, Debug)]
pub enum Unfetched {
    /// `0x00` inline-plain, **deferred** (spec/design/lazy-record.md §5a, L3): the value's bytes are
    /// resident in the record, but its decode is deferred until the column is touched. **Form (a),
    /// zero-copy block-shared:** `block` is the faulted leaf's whole page block (one `Arc<Vec<u8>>`
    /// shared by every deferred value in the leaf), and the body is `block[off .. off + len]` (the
    /// bytes after the `0x00` present tag). The fault copies nothing per value — it parses spans and
    /// hands out `Arc` clones — and the scan-emit clone is a refcount bump, so resident leaf memory
    /// is `≈ page_size` (§9). Resolution re-runs the decoder over that span in `Construct` mode. Only
    /// variable-length / structured types defer (text/bytea/decimal/json/jsonb/composite/array/
    /// range); fixed-width scalars stay eagerly decoded even on the lazy path (§6). (A value that
    /// rides a spilling sort and is read back from a run file owns a fresh single-body `Arc` — a
    /// degenerate form (a), since its page block may be long gone — `spill.rs`.)
    Inline {
        block: Arc<Vec<u8>>,
        off: u32,
        len: u32,
        ty: TypeRef,
        /// The body is a `text` / `bytea` / `json` value's content alone, read from a leaf, which
        /// stores an inline string without its `u16` length (spec/fileformat/format.md "Leaf
        /// node"). Unset, a string's body is the single-value codec's: the length, then the
        /// content (a value read back from a spill run file).
        bare: bool,
    },
    /// `0x02` external-plain: the chain carries `len` payload bytes from its first page `first` (with
    /// the tag that page's pointer binds in an encrypted file — spec/fileformat/encrypted.md §2).
    External {
        first: crate::format::PageRef,
        len: u32,
        ty: TypeRef,
        paging: PagerRef,
        /// Held by an eager-lane relation buffer instead of resolved (see [`Unfetched::is_buffered`]).
        buffered: bool,
    },
    /// `0x03` inline-compressed: the LZ4 block is resident (it lives in the record), but
    /// decompression is deferred until the column is touched.
    InlineComp {
        comp: Vec<u8>,
        raw_len: u32,
        ty: TypeRef,
        /// Held by an eager-lane relation buffer instead of resolved (see [`Unfetched::is_buffered`]).
        buffered: bool,
    },
    /// `0x04` external-compressed: the chain carries the `stored_len`-byte LZ4 block.
    ExternalComp {
        first: crate::format::PageRef,
        stored_len: u32,
        raw_len: u32,
        ty: TypeRef,
        paging: PagerRef,
        /// Held by an eager-lane relation buffer instead of resolved (see [`Unfetched::is_buffered`]).
        buffered: bool,
    },
}

impl Unfetched {
    /// The layout whose metadata is available without reading the body. A
    /// discarded spill slot is poison and must never supply metadata.
    pub(crate) fn stored_type(&self) -> Option<&crate::catalog::ColType> {
        let ty = match self {
            Self::Inline { ty, .. }
            | Self::External { ty, .. }
            | Self::InlineComp { ty, .. }
            | Self::ExternalComp { ty, .. } => ty,
        };
        (!ty.is_sentinel()).then(|| ty.ty())
    }

    /// The uncompressed string payload, excluding any record framing.
    /// A non-bare inline span includes a length prefix. Decode it normally.
    pub(crate) fn string_octets(&self) -> Option<i64> {
        if matches!(self, Self::Inline { bare: false, .. }) {
            return None;
        }
        Some(self.buffered_payload_len())
    }

    /// Whether this reference is one of the stored large-value forms (inline-compressed or
    /// external) rather than an inline-plain body whose decode was merely deferred — the forms an
    /// UPDATE's new row carries over unread (spec/design/large-values.md §15).
    pub(crate) fn is_large_form(&self) -> bool {
        !matches!(self, Unfetched::Inline { .. })
    }

    /// Whether an eager-lane relation buffer holds this touched value by reference instead of
    /// resolved (spec/design/large-values.md §16): every read is an expression's, which resolves it
    /// (the evaluator's column access), and query memory charges it at its resolved size
    /// ([`crate::memsize::value_bytes`]). Only ever a `text`, `bytea`, or `json` value stored out of
    /// line or compressed. The flag rides the buffer's own copy, never the shared leaf's reference.
    pub(crate) fn is_buffered(&self) -> bool {
        match self {
            Unfetched::Inline { .. } => false,
            Unfetched::External { buffered, .. }
            | Unfetched::InlineComp { buffered, .. }
            | Unfetched::ExternalComp { buffered, .. } => *buffered,
        }
    }

    /// Mark a large-form reference as held by an eager-lane buffer (§16). Never called on the
    /// inline-plain form.
    pub(crate) fn mark_buffered(&mut self) {
        match self {
            Unfetched::Inline { .. } => {
                unreachable!("an inline-plain deferred value is never buffered by reference")
            }
            Unfetched::External { buffered, .. }
            | Unfetched::InlineComp { buffered, .. }
            | Unfetched::ExternalComp { buffered, .. } => *buffered = true,
        }
    }

    /// A buffered value's resolved payload length — the length of the string it resolves to: the
    /// stored length of an external-plain value, the raw (decompressed) length of a compressed one.
    pub(crate) fn buffered_payload_len(&self) -> i64 {
        match self {
            Unfetched::External { len, .. } => *len as i64,
            Unfetched::InlineComp { raw_len, .. } | Unfetched::ExternalComp { raw_len, .. } => {
                *raw_len as i64
            }
            Unfetched::Inline { len, .. } => *len as i64,
        }
    }
}

/// An opaque, weakly-held handle to the database's pager, carried by a deferred external value so
/// it can self-resolve at the evaluator's column access (the B4 demand-fault backstop). Public in
/// type position only (it rides the public [`Value`] enum); its innards are crate-private. Weak —
/// a strong ref would cycle pool → node → paging.
#[derive(Clone, Debug, Default)]
pub struct PagerRef(pub(crate) std::sync::Weak<crate::paging::SharedPaging>);

/// A cheap shared reference to a deferred value's column type (bplus-reshape.md B4): the store's
/// shared column-type vector plus this value's column ordinal — one `Arc` bump per deferred value,
/// no per-value `ColType` clone. `resolve_self` reads `cols[idx]`.
#[derive(Clone, Debug)]
pub struct TypeRef {
    pub(crate) cols: Arc<Vec<crate::catalog::ColType>>,
    pub(crate) idx: usize,
}

impl TypeRef {
    pub(crate) fn new(cols: Arc<Vec<crate::catalog::ColType>>, idx: usize) -> TypeRef {
        TypeRef { cols, idx }
    }

    /// The sentinel reference of a spill-run-file reload (`spill.rs` tags 9/10/11/21): the run
    /// file cannot carry runtime handles, so a reloaded deferred value keeps NO resolvable type —
    /// it rides the sort output **unread** (spill.md §4). Touching one is an engine bug and
    /// panics loudly in `resolve_self`, exactly like the pre-B4 poison contract.
    pub(crate) fn sentinel() -> TypeRef {
        TypeRef {
            cols: Arc::new(Vec::new()),
            idx: 0,
        }
    }

    pub(crate) fn is_sentinel(&self) -> bool {
        self.cols.is_empty()
    }

    pub(crate) fn ty(&self) -> &crate::catalog::ColType {
        &self.cols[self.idx]
    }
}

/// Equality/hash over the STORED identity only — the pointer fields (and, for a deferred inline
/// body, its bytes) — never the type/pager handles, which are resolution plumbing.
impl PartialEq for Unfetched {
    fn eq(&self, other: &Self) -> bool {
        match (self, other) {
            (
                Unfetched::Inline {
                    block: a,
                    off: ao,
                    len: al,
                    ..
                },
                Unfetched::Inline {
                    block: b,
                    off: bo,
                    len: bl,
                    ..
                },
            ) => a == b && ao == bo && al == bl,
            (
                Unfetched::External {
                    first: a, len: al, ..
                },
                Unfetched::External {
                    first: b, len: bl, ..
                },
            ) => a == b && al == bl,
            (
                Unfetched::InlineComp {
                    comp: a,
                    raw_len: al,
                    ..
                },
                Unfetched::InlineComp {
                    comp: b,
                    raw_len: bl,
                    ..
                },
            ) => a == b && al == bl,
            (
                Unfetched::ExternalComp {
                    first: a,
                    stored_len: asl,
                    raw_len: al,
                    ..
                },
                Unfetched::ExternalComp {
                    first: b,
                    stored_len: bsl,
                    raw_len: bl,
                    ..
                },
            ) => a == b && asl == bsl && al == bl,
            _ => false,
        }
    }
}

impl Eq for Unfetched {}

impl std::hash::Hash for Unfetched {
    fn hash<H: std::hash::Hasher>(&self, state: &mut H) {
        match self {
            Unfetched::Inline {
                block, off, len, ..
            } => {
                0u8.hash(state);
                block.hash(state);
                off.hash(state);
                len.hash(state);
            }
            Unfetched::External { first, len, .. } => {
                1u8.hash(state);
                first.hash(state);
                len.hash(state);
            }
            Unfetched::InlineComp { comp, raw_len, .. } => {
                2u8.hash(state);
                comp.hash(state);
                raw_len.hash(state);
            }
            Unfetched::ExternalComp {
                first,
                stored_len,
                raw_len,
                ..
            } => {
                3u8.hash(state);
                first.hash(state);
                stored_len.hash(state);
                raw_len.hash(state);
            }
        }
    }
}

/// A shaped array value (spec/design/array.md §4). Shape is a value property: `dims` holds the
/// per-dimension element counts (row-major), `lbounds` the per-dimension lower bounds (default 1,
/// same length as `dims`), and `elements` the flattened row-major element values (its length is
/// the product of `dims`). `ndim` is `dims.len()`; the **empty array** is `ndim = 0` (all three
/// vectors empty). Equality/ordering are structural and (PG `array_eq`/`array_cmp`) include
/// `dims` and `lbounds` — derived here over `Value`'s own canonical `Eq`/`Hash`, so a float/decimal
/// element compares by value, and a NULL element equals a NULL element.
#[derive(Clone, PartialEq, Eq, Hash, Debug)]
pub struct ArrayVal {
    /// Per-dimension element counts (row-major); `len()` is the dimension count (`ndim`), `0` =
    /// the empty array. PostgreSQL caps `ndim` at 6 (`MAXDIM`).
    pub dims: Vec<usize>,
    /// Per-dimension lower bounds (default 1), `lbounds.len() == dims.len()`.
    pub lbounds: Vec<i32>,
    /// Flattened row-major element values; `len() == dims.iter().product()`. A NULL element is
    /// `Value::Null`.
    pub elements: Vec<Value>,
}

impl ArrayVal {
    /// Build an array from its lengths, lower bounds and flattened row-major values.
    /// Use three empty vectors for the empty array. Each nonempty dimension has a
    /// positive length and one lower bound. Mismatched shapes return `2202E` and
    /// dimension, size or subscript limits return `54000`. The receiving SQL type
    /// determines how the elements are checked.
    pub fn try_new(
        dims: Vec<usize>,
        lbounds: Vec<i32>,
        elements: Vec<Value>,
    ) -> EngineResult<ArrayVal> {
        check_array_shape(&dims, &lbounds, elements.len(), false)?;
        Ok(Self {
            dims,
            lbounds,
            elements,
        })
    }

    /// Validate a host value, including one returned by SQL's array_prepend.
    pub(crate) fn check_shape(&self) -> EngineResult<()> {
        check_array_shape(&self.dims, &self.lbounds, self.elements.len(), true)
    }

    /// The empty array `{}` (`ndim = 0`).
    pub fn empty() -> ArrayVal {
        ArrayVal {
            dims: Vec::new(),
            lbounds: Vec::new(),
            elements: Vec::new(),
        }
    }

    /// A 1-D array with the default lower bound 1; an empty `elements` collapses to [`empty`].
    pub fn one_dim(elements: Vec<Value>) -> ArrayVal {
        if elements.is_empty() {
            return ArrayVal::empty();
        }
        ArrayVal {
            dims: vec![elements.len()],
            lbounds: vec![1],
            elements,
        }
    }

    /// The dimension count (`ndim`).
    pub fn ndim(&self) -> usize {
        self.dims.len()
    }

    /// The per-dimension upper bound `lb + len - 1` for dimension `d`, computed in i64 so an array
    /// whose upper bound is the last i32 subscript does not wrap.
    pub fn ubound(&self, d: usize) -> i64 {
        self.lbounds[d] as i64 + self.dims[d] as i64 - 1
    }
}

/// PostgreSQL's MAXDIM and MaxArraySize (spec/design/array.md §4).
pub(crate) const ARRAY_MAXDIM: usize = 6;
const ARRAY_MAX_SIZE: usize = 134_217_727;

pub(crate) fn check_array_rank(rank: usize) -> EngineResult<()> {
    if rank > ARRAY_MAXDIM {
        return Err(EngineError::new(
            SqlState::ProgramLimitExceeded,
            format!(
                "number of array dimensions ({rank}) exceeds the maximum allowed ({ARRAY_MAXDIM})"
            ),
        ));
    }
    Ok(())
}

pub(crate) fn check_array_size(count: usize) -> EngineResult<()> {
    if count > ARRAY_MAX_SIZE {
        return Err(array_size_error());
    }
    Ok(())
}

pub(crate) fn array_size_error() -> EngineError {
    EngineError::new(
        SqlState::ProgramLimitExceeded,
        format!("array size exceeds the maximum allowed ({ARRAY_MAX_SIZE})"),
    )
}

/// Shared shape check for new arrays and existing values (array.md §4). PostgreSQL
/// checks the exclusive upper bound when setting bounds, appending or concatenating.
/// A prepend readjusts the lower bound afterward, so its last subscript can be i32::MAX.
pub(crate) fn check_array_shape(
    dims: &[usize],
    lbounds: &[i32],
    count: usize,
    allow_last_subscript: bool,
) -> EngineResult<()> {
    check_array_rank(dims.len())?;
    if dims.len() != lbounds.len() {
        return Err(EngineError::new(
            SqlState::ArraySubscriptError,
            "array dimensions and lower bounds do not match",
        ));
    }
    let expected = if dims.is_empty() {
        Some(0)
    } else {
        dims.iter().try_fold(1usize, |n, &d| n.checked_mul(d))
    };
    if dims.contains(&0) || expected != Some(count) {
        return Err(EngineError::new(
            SqlState::ArraySubscriptError,
            "array dimensions and element count do not match",
        ));
    }
    check_array_size(count)?;
    // Every length is now at most ARRAY_MAX_SIZE, even for arbitrary host input.
    let limit = i64::from(i32::MAX) + i64::from(allow_last_subscript);
    for (&len, &lb) in dims.iter().zip(lbounds) {
        if i64::from(lb) + len as i64 > limit {
            return Err(EngineError::new(
                SqlState::ProgramLimitExceeded,
                format!("array lower bound is too large: {lb}"),
            ));
        }
    }
    Ok(())
}

/// A range value (spec/design/ranges.md §4). Either the distinguished **empty** range (`empty =
/// true`, both bounds `None`) or a non-empty range with optional `lower`/`upper` bound values — a
/// `None` bound is **unbounded/infinite** on that side (and its inclusivity flag is then always
/// `false`). The bound `Value`s are element values (e.g. `Value::Int`/`Value::Date`/`Value::Decimal`);
/// the element type comes from the range's *type*, not stored here (the array precedent). The stored
/// form is CANONICAL (discrete ranges in `[)` form, the empty range normalized — §4), so the derived
/// structural `Eq`/`Hash` is the correct value-level equality (DISTINCT/GROUP BY). `Box`ed bounds
/// break the `Value`→`RangeVal`→`Value` size recursion.
#[derive(Clone, PartialEq, Eq, Hash, Debug)]
pub struct RangeVal {
    /// The distinguished empty range (contains no points). When `true`, both bounds are `None` and
    /// both inclusivity flags `false` (the canonical empty representation, so all empties are equal).
    pub empty: bool,
    /// Lower bound value, or `None` for unbounded-below (infinite).
    pub lower: Option<Box<Value>>,
    /// Upper bound value, or `None` for unbounded-above (infinite).
    pub upper: Option<Box<Value>>,
    /// Lower bound inclusive (`[`); always `false` when `lower` is `None` (infinite).
    pub lower_inc: bool,
    /// Upper bound inclusive (`]`); always `false` when `upper` is `None` (infinite).
    pub upper_inc: bool,
}

impl RangeVal {
    /// The empty range (the canonical representation: no bounds, no inclusivity).
    pub fn empty() -> RangeVal {
        RangeVal {
            empty: true,
            lower: None,
            upper: None,
            lower_inc: false,
            upper_inc: false,
        }
    }
}

/// A `f64`'s canonical bits for the TOTAL order (spec/design/float.md §3): collapse `-0.0`
/// to `+0.0` and every NaN bit pattern to one canonical quiet NaN, leaving every other value's
/// bits unchanged. Equality, hashing, dedup, and key encoding all act on this canonical form, so
/// `-0 = +0` and `NaN = NaN` while a stored value's *original* bits are preserved by the codec.
pub(crate) fn canon_f64_bits(x: f64) -> u64 {
    if x.is_nan() {
        // One canonical NaN pattern (the standard quiet NaN) for all NaNs.
        0x7ff8_0000_0000_0000
    } else if x == 0.0 {
        // Covers both -0.0 and +0.0 (they are `==`), mapping both to +0.0's bits.
        0u64
    } else {
        x.to_bits()
    }
}

/// As [`canon_f64_bits`], for `f32` (binary32): one canonical quiet NaN, `-0 → +0`.
pub(crate) fn canon_f32_bits(x: f32) -> u32 {
    if x.is_nan() {
        0x7fc0_0000
    } else if x == 0.0 {
        0u32
    } else {
        x.to_bits()
    }
}

/// The PG `float8` TOTAL order over `f64` (spec/design/float.md §3): `-Infinity < every finite
/// value < +Infinity < NaN`, with `-0 = +0` and all NaNs one equivalence class. NOT raw IEEE
/// (where NaN is unordered) and NOT Rust's `f64::total_cmp` (which orders `-NaN` below `-Inf`
/// and splits `±0`). Used by every comparison/order/dedup path so a float sorts identically in
/// every core.
pub(crate) fn total_cmp_f64(a: f64, b: f64) -> std::cmp::Ordering {
    use std::cmp::Ordering;
    let (an, bn) = (a.is_nan(), b.is_nan());
    match (an, bn) {
        (true, true) => Ordering::Equal,    // all NaNs equal
        (true, false) => Ordering::Greater, // NaN is the largest value
        (false, true) => Ordering::Less,
        // Both non-NaN: IEEE compare gives a total order over finite/±Inf, and `-0 == +0`
        // already holds, so `partial_cmp` is `Some` here.
        (false, false) => a
            .partial_cmp(&b)
            .expect("non-NaN floats are totally ordered"),
    }
}

/// As [`total_cmp_f64`], for `f32` (binary32) — the same PG total order at single precision.
pub(crate) fn total_cmp_f32(a: f32, b: f32) -> std::cmp::Ordering {
    use std::cmp::Ordering;
    let (an, bn) = (a.is_nan(), b.is_nan());
    match (an, bn) {
        (true, true) => Ordering::Equal,
        (true, false) => Ordering::Greater,
        (false, true) => Ordering::Less,
        (false, false) => a
            .partial_cmp(&b)
            .expect("non-NaN floats are totally ordered"),
    }
}

// `Value` cannot derive PartialEq/Eq/Hash because the float variants hold f32/f64, which are
// neither Eq nor Hash (IEEE NaN ≠ NaN, ±0 split). The manual impls below give the float variants
// the PG TOTAL-order semantics (-0 = +0, NaN = NaN) so DISTINCT/GROUP BY (which key on
// `Vec<Value>` hash sets/maps — executor.rs) collapse them correctly, while every other variant
// keeps its previous derived behavior (value-canonical for Decimal/Interval).
impl PartialEq for Value {
    fn eq(&self, other: &Value) -> bool {
        match (self, other) {
            (Value::Null, Value::Null) => true,
            (Value::Int(a), Value::Int(b)) => a == b,
            (Value::Bool(a), Value::Bool(b)) => a == b,
            (Value::Float32(a), Value::Float32(b)) => canon_f32_bits(*a) == canon_f32_bits(*b),
            (Value::Float64(a), Value::Float64(b)) => canon_f64_bits(*a) == canon_f64_bits(*b),
            (Value::Text(a), Value::Text(b)) => a == b,
            (Value::Bpchar(a), Value::Bpchar(b)) => bpchar_trim(a) == bpchar_trim(b),
            (Value::Decimal(a), Value::Decimal(b)) => a == b,
            (Value::Bytea(a), Value::Bytea(b)) => a == b,
            (Value::Uuid(a), Value::Uuid(b)) => a == b,
            (Value::Timestamp(a), Value::Timestamp(b)) => a == b,
            (Value::Timestamptz(a), Value::Timestamptz(b)) => a == b,
            (Value::Date(a), Value::Date(b)) => a == b,
            (Value::Time(a), Value::Time(b)) => a == b,
            (Value::Interval(a), Value::Interval(b)) => a == b,
            // Composite equality is structural: same arity and every field equal (recursing into
            // each field's own canonical equality, so a `Decimal`/`Interval`/float field compares
            // by value, not bits). NULL fields are equal here (the DISTINCT/GROUP BY rule —
            // `Null == Null` is true at the value level); the three-valued `eq3` differs (§5).
            (Value::Composite(a), Value::Composite(b)) => a == b,
            // Array equality is structural and uses PG btree semantics: same length and every
            // element pair equal, where a NULL element equals a NULL element (the value-level
            // `Null == Null` is true). This is exactly PG `array_eq` (NULLs mutually equal), and
            // the DISTINCT/GROUP BY key (spec/design/array.md §5).
            (Value::Array(a), Value::Array(b)) => a == b,
            // Range equality is structural over the canonical form (empty + bounds + inclusivity);
            // discrete ranges are stored canonical (`[)`), so `[1,5)` == `[1,4]` over i32range
            // (both canonicalize to `[1,5)`). The bound `Value`s use their own canonical equality.
            (Value::Range(a), Value::Range(b)) => a == b,
            // jsonb equality is structural over the canonical tree (consistent with `JsonNode::cmp
            // == Equal` — the canonical form makes structural equality the value equality, §5).
            (Value::Jsonb(a), Value::Jsonb(b)) => a == b,
            // json is not comparable (§5); a `json = json` never resolves (42883). Provide a
            // value-level equality (verbatim text) only so DISTINCT/Hash containers don't panic —
            // it is never reached through SQL.
            (Value::Json(a), Value::Json(b)) => a == b,
            // jsonpath is not comparable either (jsonpath.md §2); the arm keeps `Eq` reflexive and
            // consistent with the `Hash` impl below.
            (Value::JsonPath(a), Value::JsonPath(b)) => a == b,
            // Enum equality is by sort key (enum.md §3).
            (Value::Enum(a), Value::Enum(b)) => a.sort_key == b.sort_key,
            // A host value is its body or integer (host-types.md §1), a custom-key value its key
            // (§2.3).
            (Value::Host(a), Value::Host(b)) => a.same(b),
            (Value::Unfetched(a), Value::Unfetched(b)) => a == b,
            _ => false,
        }
    }
}

impl Eq for Value {}

impl std::hash::Hash for Value {
    fn hash<H: std::hash::Hasher>(&self, state: &mut H) {
        // Discriminant-tag the variant so two different-variant values never collide spuriously,
        // then hash the canonical payload. Floats hash their canonical bits, so `-0`/`+0` and all
        // NaNs land in one bucket — consistent with `PartialEq` (the Hash/Eq contract).
        std::mem::discriminant(self).hash(state);
        match self {
            Value::Null => {}
            Value::Int(n) => n.hash(state),
            Value::Bool(b) => b.hash(state),
            Value::Float32(f) => canon_f32_bits(*f).hash(state),
            Value::Float64(f) => canon_f64_bits(*f).hash(state),
            Value::Text(s) => s.hash(state),
            Value::Bpchar(s) => bpchar_trim(s).hash(state),
            Value::Decimal(d) => d.hash(state),
            Value::Bytea(b) => b.hash(state),
            Value::Uuid(u) => u.hash(state),
            Value::Timestamp(m) => m.hash(state),
            Value::Timestamptz(m) => m.hash(state),
            Value::Date(d) => d.hash(state),
            Value::Time(t) => t.hash(state),
            Value::Interval(iv) => iv.hash(state),
            // Hash each field in order (the discriminant tag above already separates a composite
            // from a scalar), consistent with the structural `PartialEq` (the Hash/Eq contract).
            Value::Composite(fields) => {
                for f in fields {
                    f.hash(state);
                }
            }
            // Hash the shape then each element (consistent with the structural `PartialEq`, which
            // includes dims/lbounds — so `[2:4]={1,2,3}` and `{1,2,3}` hash apart).
            Value::Array(a) => a.hash(state),
            // Hash the canonical form (consistent with the structural `PartialEq`); the discriminant
            // tag above separates a range from a scalar bound value.
            Value::Range(r) => r.hash(state),
            // Hash the canonical tree / verbatim text (consistent with the structural `PartialEq`).
            Value::Jsonb(n) => n.hash(state),
            Value::Json(s) => s.hash(state),
            Value::JsonPath(s) => s.hash(state),
            Value::Enum(e) => e.sort_key.hash(state),
            Value::Host(h) => h.hash_into(state),
            // A dedup, grouping, or hash key is always built from resolved values: an evaluated
            // value or a key column the scan resolved (spec/design/large-values.md §16).
            Value::Unfetched(_) => {
                panic!("BUG: an unfetched value reached a dedup or grouping key")
            }
        }
    }
}

/// A bpchar value with its trailing U+0020 spaces removed — the string bpchar equality, hashing,
/// ordering and keys use (spec/design/bpchar.md §2/§4). Only the ASCII space is stripped: a tab,
/// newline or no-break space is significant.
pub fn bpchar_trim(s: &str) -> &str {
    s.trim_end_matches(' ')
}

/// The pair of strings two text / bpchar values compare as ([`string_view`]), or `None` when either
/// is another kind — the collated comparison paths' text test (bpchar.md §4).
pub fn string_pair<'a>(a: &'a Value, b: &'a Value) -> Option<(&'a str, &'a str)> {
    match (a, b) {
        (Value::Text(_) | Value::Bpchar(_), Value::Text(_) | Value::Bpchar(_)) => {
            Some((string_view(a), string_view(b)))
        }
        _ => None,
    }
}

/// The string a text or bpchar value compares as — a text value's own string, a bpchar value's
/// stripped one (bpchar.md §4/§5) — or `""` for any other value (never reached: callers match
/// text/bpchar first).
pub fn string_view(v: &Value) -> &str {
    match v {
        Value::Text(s) => s,
        Value::Bpchar(s) => bpchar_trim(s),
        _ => "",
    }
}

/// Compare two numeric values by value, promoting an integer operand to decimal when its
/// sibling is decimal (the `integer ↔ decimal` cross-family rule — spec/types/compare.toml).
/// `None` for any non-numeric pair (text, boolean, NULL), which the callers treat as UNKNOWN.
fn numeric_cmp(a: &Value, b: &Value) -> Option<std::cmp::Ordering> {
    match (a, b) {
        (Value::Int(x), Value::Int(y)) => Some(x.cmp(y)),
        (Value::Decimal(x), Value::Decimal(y)) => Some(x.cmp_value(y)),
        (Value::Int(x), Value::Decimal(y)) => Some(Decimal::from_i64(*x).cmp_value(y)),
        (Value::Decimal(x), Value::Int(y)) => Some(x.cmp_value(&Decimal::from_i64(*y))),
        // A mixed-width float pair (a row field, an IN-subquery row, …) compares at f64 under the
        // total order — the f32 → f64 widening is exact (spec/design/float.md §2/§3).
        (Value::Float32(x), Value::Float64(y)) => Some(total_cmp_f64(f64::from(*x), *y)),
        (Value::Float64(x), Value::Float32(y)) => Some(total_cmp_f64(*x, f64::from(*y))),
        // A float beside an integer or decimal (a row or record field) compares at f64, the integer
        // or decimal side by its implicit cast (spec/design/float.md §6).
        (Value::Float32(_) | Value::Float64(_), Value::Int(_) | Value::Decimal(_)) => {
            Some(total_cmp_f64(float_as_f64(a), numeric_as_f64(b)))
        }
        (Value::Int(_) | Value::Decimal(_), Value::Float32(_) | Value::Float64(_)) => {
            Some(total_cmp_f64(numeric_as_f64(a), float_as_f64(b)))
        }
        _ => None,
    }
}

/// A float value as f64 (an f32 widened exactly); 0 for any other value (never reached).
fn float_as_f64(v: &Value) -> f64 {
    match v {
        Value::Float32(f) => f64::from(*f),
        Value::Float64(f) => *f,
        _ => 0.0,
    }
}

/// An integer or decimal value converted to f64 for a comparison with a float inside a row or record
/// (float.md §6: the integer or decimal side takes its implicit cast to f64). The value-order
/// fallback only: a resolved comparison converts such a field first (`RExpr::RowFloat`,
/// `row_float_convs`), raising 22003 for a decimal outside the f64 range, so none reaches here.
fn numeric_as_f64(v: &Value) -> f64 {
    match v {
        Value::Int(n) => *n as f64,
        Value::Decimal(d) => d.render().parse::<f64>().unwrap_or(0.0),
        _ => 0.0,
    }
}

/// The result of a three-valued comparison (CLAUDE.md §4): TRUE / FALSE / UNKNOWN.
/// UNKNOWN arises whenever a NULL participates.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum ThreeValued {
    True,
    False,
    Unknown,
}

impl ThreeValued {
    /// A WHERE predicate selects a row only when it evaluates to TRUE; UNKNOWN
    /// (NULL) and FALSE both reject (CLAUDE.md §4).
    pub fn is_true(self) -> bool {
        matches!(self, ThreeValued::True)
    }

    /// Three-valued OR (Kleene logic): TRUE if either is TRUE, else UNKNOWN if
    /// either is UNKNOWN, else FALSE. Used to build `<=` / `>=` from `<`/`>` and
    /// `=` so a NULL operand still yields UNKNOWN rather than a wrong FALSE.
    pub fn or(self, other: ThreeValued) -> ThreeValued {
        match (self, other) {
            (ThreeValued::True, _) | (_, ThreeValued::True) => ThreeValued::True,
            (ThreeValued::Unknown, _) | (_, ThreeValued::Unknown) => ThreeValued::Unknown,
            _ => ThreeValued::False,
        }
    }

    /// Three-valued NOT (Kleene logic): TRUE↔FALSE, UNKNOWN stays UNKNOWN. Used to build
    /// `<>` as the negation of `=` so a NULL operand still yields UNKNOWN (`NULL <> NULL`),
    /// not a wrong TRUE.
    pub fn not(self) -> ThreeValued {
        match self {
            ThreeValued::True => ThreeValued::False,
            ThreeValued::False => ThreeValued::True,
            ThreeValued::Unknown => ThreeValued::Unknown,
        }
    }
}

impl std::fmt::Display for Value {
    /// The value's text form — [`Value::render`]; a host value's is its type's output
    /// (spec/design/host-types.md §3).
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(&self.render())
    }
}

impl Value {
    /// A value of the host type named `type_name` with the given canonical body, to return from a
    /// host function or bind as a parameter (spec/design/host-types.md §3). The body is taken as
    /// canonical: it is not run through the type's input.
    pub fn host(type_name: &str, body: impl Into<Vec<u8>>) -> Value {
        crate::host_type::host_value_of(&crate::host_type::name_only_entry(type_name), body.into())
    }

    /// The type name of a host value (`None` for any other value).
    pub fn host_type_name(&self) -> Option<&str> {
        match self {
            Value::Host(h) => Some(h.type_name()),
            _ => None,
        }
    }

    /// A value of the integer-class host type named `type_name`, to return from a host function
    /// or bind as a parameter (spec/design/host-types.md §2.1, §3). A value outside the class's range
    /// is `22003` where the engine receives it.
    pub fn host_int(type_name: &str, v: i64) -> Value {
        crate::host_type::host_int_value_of(&crate::host_type::name_only_entry(type_name), v)
    }

    /// A value of the bool-class host type named `type_name`, to return from a host function or
    /// bind as a parameter (spec/design/host-types.md §2.1, §3).
    pub fn host_bool(type_name: &str, v: bool) -> Value {
        crate::host_type::host_bool_value_of(&crate::host_type::name_only_entry(type_name), v)
    }

    /// The canonical body of a host value of a bytes class (`None` for an integer- or bool-class
    /// host value and for any other value).
    pub fn host_body(&self) -> Option<&[u8]> {
        match self {
            Value::Host(h) => h.bytes(),
            _ => None,
        }
    }

    /// The value of an integer-class host value (`None` for any other value).
    pub fn as_host_int(&self) -> Option<i64> {
        match self {
            Value::Host(h) => h.as_int(),
            _ => None,
        }
    }

    /// The value of a bool-class host value (`None` for any other value, a `boolean` included).
    pub fn as_host_bool(&self) -> Option<bool> {
        match self {
            Value::Host(h) => h.as_bool(),
            _ => None,
        }
    }

    /// Render for conformance output: integers as shortest decimal, booleans as the
    /// canonical `true`/`false`, text verbatim (the `T` tag — no quoting), NULL
    /// (including a NULL/unknown boolean) as the literal `NULL` (spec/design/conformance.md
    /// §1; the canonical spelling is a §8 decision). This is the zone-free canonical render: a
    /// `timestamptz` renders in UTC (`+00`) at any depth, so the text re-parses to the same instant
    /// under any session zone. `Session::render` renders the way PostgreSQL shows a result column,
    /// in the session zone (spec/design/timezones.md §9.5).
    pub fn render(&self) -> String {
        match self {
            Value::Null => "NULL".to_string(),
            Value::Int(n) => n.to_string(),
            Value::Bool(true) => "true".to_string(),
            Value::Bool(false) => "false".to_string(),
            // PostgreSQL's float4out / float8out text (spec/design/float.md §9).
            Value::Float32(f) => render_float_pg(f64::from(*f), true),
            Value::Float64(f) => render_float_pg(*f, false),
            Value::Text(s) => s.clone(),
            // A bpchar renders with its padding (bpchar.md §2).
            Value::Bpchar(s) => s.clone(),
            // Decimal renders as its canonical base-10 string, preserving display scale
            // (the `D` tag — spec/design/decimal.md §6).
            Value::Decimal(d) => d.render(),
            // Bytea renders as `\x` + lowercase hex (PG `bytea_output = hex`; empty → `\x`).
            Value::Bytea(b) => render_bytea_hex(b),
            // Uuid renders as the canonical 8-4-4-4-12 lowercase-hex form (PG `uuid_out`).
            Value::Uuid(u) => render_uuid(u),
            // Timestamps render via the shared calendar formatter (spec/design/timestamp.md):
            // `YYYY-MM-DD HH:MM:SS[.ffffff]`, timestamptz with a `+00` suffix, ±infinity bare. This is
            // the zone-free canonical render; [`Value::render_in`] renders in a session zone.
            Value::Timestamp(m) => timestamp::render_timestamp(*m),
            Value::Timestamptz(m) => timestamp::render_timestamptz(*m),
            // A date renders via the calendar formatter (spec/design/date.md): `YYYY-MM-DD`,
            // ±infinity bare, a ` BC` suffix for an astronomical year ≤ 0.
            Value::Date(d) => date::render_date(*d),
            // A time renders `HH:MM:SS[.ffffff]` (spec/design/time.md §3).
            Value::Time(t) => crate::time::render_time(*t),
            // Interval renders via the shared formatter (PG `IntervalStyle = postgres`).
            Value::Interval(iv) => interval::render_interval(iv),
            // A composite renders as PG `record_out`: `(f1,f2,…)` with per-field quoting
            // (spec/design/composite.md §8). The renderer recurses (a composite field's text is
            // itself quoted because it contains parens/commas).
            Value::Composite(fields) => record_out(fields),
            // An array renders as PG `array_out`: `{e1,e2,…}` (nested braces for a multidim value,
            // an optional `[l:u]=` bound prefix when any lower bound ≠ 1), with per-element quoting
            // and an unquoted `NULL` for a null element (spec/design/array.md §7).
            Value::Array(a) => array_out(a),
            // A range renders as PG `range_out`: `empty`, or `[lo,hi)` with `[`/`(`/`)`/`]` by
            // inclusivity, an omitted bound for infinite, and per-bound quoting where the element
            // text has special chars (e.g. a tsrange bound's space — spec/design/ranges.md §5).
            Value::Range(r) => crate::range::range_out(r),
            // json renders its stored bytes verbatim (`json_out` — the identity, §4).
            Value::Json(s) => s.clone(),
            Value::JsonPath(s) => s.clone(),
            // jsonb renders the canonical PG text (`jsonb_out` — §6.2).
            Value::Jsonb(n) => json::jsonb_out(n),
            // An enum renders its label (`enum_out`, enum.md §2).
            Value::Enum(e) => e.label.clone(),
            // A host value renders through its type's output (host-types.md §3).
            Value::Host(h) => h.output(),
            Value::Unfetched(_) => panic!("BUG: unfetched large value escaped the storage layer"),
        }
    }

    /// Render as a SQL literal that re-parses to this value when assigned to a column of its type
    /// (introspection.md §5 `column_default`): an integer, decimal, or boolean renders bare by
    /// [`Value::render`]; every other value renders its canonical text quoted, `'` doubled. NULL
    /// renders `NULL`.
    pub fn sql_literal(&self) -> String {
        match self {
            Value::Null => "NULL".to_string(),
            Value::Int(_) | Value::Bool(_) | Value::Decimal(_) => self.render(),
            other => format!("'{}'", other.render().replace('\'', "''")),
        }
    }

    /// Render as PostgreSQL shows a result column in a session zone (timezones.md §9.5): exactly
    /// [`Value::render`], except every `timestamptz` — at any depth inside an array, composite, or
    /// range — renders in `zone` (`+HH` / `+HH:MM` / `+HH:MM:SS`; ±infinity bare). Fails `22008` only
    /// for a finite instant whose local reading leaves the `i64` range (timezones.md §6).
    pub(crate) fn render_in(&self, zone: &crate::timezone::ZoneRef) -> EngineResult<String> {
        self.render_zoned(Some(zone))
    }

    /// The shared body of [`Value::render`] (`zone = None`, the canonical UTC render, infallible) and
    /// [`Value::render_in`] (`Some(zone)`).
    fn render_zoned(&self, zone: Option<&crate::timezone::ZoneRef>) -> EngineResult<String> {
        match (self, zone) {
            (Value::Timestamptz(m), Some(z)) => timestamp::render_timestamptz_in(*m, z),
            // A host type naming timestamptz_io renders in the zone as timestamptz does
            // (builtin-registration.md §7 step 6c item 6c).
            (Value::Host(h), Some(z)) if h.ty.zone_output => {
                timestamp::render_timestamptz_in(h.as_int().unwrap_or_default(), z)
            }
            (Value::Composite(fields), _) => record_out_zoned(fields, zone),
            (Value::Array(a), _) => array_out_zoned(a, zone),
            (Value::Range(r), _) => crate::range::range_out_zoned(r, zone),
            _ => Ok(self.render()),
        }
    }

    /// Render as an element of a container's text (an array element or a composite field): exactly
    /// [`Value::render_zoned`], except a boolean is PostgreSQL's `boolout` spelling `t`/`f` — the
    /// text `array_out` / `record_out` embed (`{t,f}`, `(t,1)`). The top-level result cell keeps the
    /// canonical `true`/`false` (conformance.md §1), and a `bool → text` cast stays `true`/`false`
    /// as PostgreSQL's `booltext` (spec/design/array.md §7).
    fn render_element_zoned(
        &self,
        zone: Option<&crate::timezone::ZoneRef>,
    ) -> EngineResult<String> {
        match self {
            Value::Bool(true) => Ok("t".to_string()),
            Value::Bool(false) => Ok("f".to_string()),
            _ => self.render_zoned(zone),
        }
    }

    /// How many finite `timestamptz` values a session-zone render of this value converts — each one
    /// `timezone` cost unit when the engine renders it (the `array → text` cast, timezones.md §9.5).
    /// NULL and ±infinity count nothing; containers are walked at every depth.
    pub(crate) fn zone_render_count(&self) -> u64 {
        match self {
            Value::Timestamptz(m) => {
                u64::from(*m != timestamp::NEG_INFINITY && *m != timestamp::POS_INFINITY)
            }
            Value::Host(h) if h.ty.zone_output => {
                let m = h.as_int().unwrap_or_default();
                u64::from(m != timestamp::NEG_INFINITY && m != timestamp::POS_INFINITY)
            }
            Value::Composite(fields) => fields.iter().map(Value::zone_render_count).sum(),
            Value::Array(a) => a.elements.iter().map(Value::zone_render_count).sum(),
            Value::Range(r) => {
                r.lower.as_ref().map_or(0, |v| v.zone_render_count())
                    + r.upper.as_ref().map_or(0, |v| v.zone_render_count())
            }
            _ => 0,
        }
    }

    /// Whether this value is boolean TRUE. A WHERE expression keeps a row only when it
    /// is TRUE; FALSE and NULL/unknown both reject (CLAUDE.md §4, Kleene).
    pub fn is_true(&self) -> bool {
        matches!(self, Value::Bool(true))
    }

    /// Three-valued equality. NULL compared with anything (including NULL) is
    /// UNKNOWN — equality is not reflexive across NULL (CLAUDE.md §4). Integers
    /// compare by value (all integer types promote losslessly into i64); text compares
    /// by the `C` collation — raw UTF-8 bytes, which for UTF-8 equals code-point order
    /// (spec/design/types.md §11); booleans compare by value (false < true). A mixed
    /// cross-family pair never reaches here — the resolver rejects it (42804) — so any
    /// non-matching variant pair is a NULL operand.
    pub fn eq3(&self, other: &Value) -> ThreeValued {
        if let Some(ord) = numeric_cmp(self, other) {
            return bool3(ord == std::cmp::Ordering::Equal);
        }
        match (self, other) {
            (Value::Text(a), Value::Text(b)) => bool3(a.as_bytes() == b.as_bytes()),
            (Value::Bpchar(a), Value::Bpchar(b)) => bool3(bpchar_trim(a) == bpchar_trim(b)),
            // A bpchar meets text as text: only the bpchar side is stripped (bpchar.md §5).
            (Value::Bpchar(a), Value::Text(b)) => bool3(bpchar_trim(a) == b.as_str()),
            (Value::Text(a), Value::Bpchar(b)) => bool3(a.as_str() == bpchar_trim(b)),
            (Value::Bool(a), Value::Bool(b)) => bool3(a == b),
            // Floats compare by the PG TOTAL order (spec/design/float.md §3): `-0 = +0` and
            // `NaN = NaN` (so `NaN = NaN` is TRUE in jed). Same-width only — the resolver
            // promotes a mixed-width pair to f64 (an implicit cast) before eval.
            (Value::Float32(a), Value::Float32(b)) => {
                bool3(total_cmp_f32(*a, *b) == std::cmp::Ordering::Equal)
            }
            (Value::Float64(a), Value::Float64(b)) => {
                bool3(total_cmp_f64(*a, *b) == std::cmp::Ordering::Equal)
            }
            (Value::Bytea(a), Value::Bytea(b)) => bool3(a == b),
            (Value::Uuid(a), Value::Uuid(b)) => bool3(a == b),
            // Timestamps compare by the i64 instant; infinity is just an extreme value.
            (Value::Timestamp(a), Value::Timestamp(b)) => bool3(a == b),
            (Value::Timestamptz(a), Value::Timestamptz(b)) => bool3(a == b),
            // Dates compare by the i32 day count; infinity is just an extreme value.
            (Value::Date(a), Value::Date(b)) => bool3(a == b),
            (Value::Time(a), Value::Time(b)) => bool3(a == b),
            // Intervals compare by the canonical 128-bit span (spec/design/interval.md §2).
            (Value::Interval(a), Value::Interval(b)) => bool3(a == b),
            // Enums compare by sort key (enum.md §3).
            (Value::Enum(a), Value::Enum(b)) => bool3(a.sort_key == b.sort_key),
            (Value::Host(a), Value::Host(b)) => bool3(a.class_cmp(b).is_eq()),
            // Composite `=` is element-wise 3VL (PG row comparison, spec/design/composite.md §5):
            // FALSE if any field is FALSE; else UNKNOWN if any field is UNKNOWN; else TRUE. So a
            // FALSE field dominates a NULL field. Arity matches (the resolver only compares two
            // composites of the same type). The recursion bottoms out in the field comparators.
            (Value::Composite(a), Value::Composite(b)) => {
                let mut any_unknown = false;
                for (x, y) in a.iter().zip(b.iter()) {
                    match x.eq3(y) {
                        ThreeValued::False => return ThreeValued::False,
                        ThreeValued::Unknown => any_unknown = true,
                        ThreeValued::True => {}
                    }
                }
                if any_unknown {
                    ThreeValued::Unknown
                } else {
                    ThreeValued::True
                }
            }
            // Array `=` uses PG btree semantics (spec/design/array.md §5), NOT the composite 3VL
            // rule: same length and every element pair equal-or-both-NULL → TRUE, else FALSE.
            // NULL elements are comparable and mutually equal, so the result is ALWAYS definite
            // (never UNKNOWN) — exactly `array_eq`. This is the structural `PartialEq`.
            (Value::Array(a), Value::Array(b)) => bool3(a == b),
            // Range `=` is structural over the canonical form (PG range btree, NOT 3VL): two
            // ranges are equal iff their canonical (empty + bounds + inclusivity) forms match —
            // always definite (spec/design/ranges.md §6). `range_total_cmp == Equal` agrees with
            // this structural `==` (the stored form is canonical).
            (Value::Range(a), Value::Range(b)) => bool3(a == b),
            // jsonb `=` is structural over the canonical tree — always definite (PG btree, not
            // 3VL; no SQL NULLs inside a document, §5). Consistent with `JsonNode::cmp == Equal`.
            (Value::Jsonb(a), Value::Jsonb(b)) => bool3(a == b),
            // Poisoned (large-values.md §14): an unfetched value must never be compared —
            // falling through to UNKNOWN here would silently read it as NULL.
            (Value::Unfetched(_), _) | (_, Value::Unfetched(_)) => {
                panic!("BUG: unfetched large value escaped the storage layer")
            }
            _ => ThreeValued::Unknown,
        }
    }

    /// Three-valued ordering predicate `self < other` (numerics by value with int↔decimal
    /// promotion; text by `C` collation = UTF-8 byte order; boolean by value, false < true).
    pub fn lt3(&self, other: &Value) -> ThreeValued {
        if let Some(ord) = numeric_cmp(self, other) {
            return bool3(ord == std::cmp::Ordering::Less);
        }
        match (self, other) {
            (Value::Text(a), Value::Text(b)) => bool3(a.as_bytes() < b.as_bytes()),
            (Value::Bpchar(_) | Value::Text(_), Value::Bpchar(_) | Value::Text(_)) => {
                bool3(string_view(self).as_bytes() < string_view(other).as_bytes())
            }
            (Value::Bool(a), Value::Bool(b)) => bool3(a < b),
            (Value::Float32(a), Value::Float32(b)) => {
                bool3(total_cmp_f32(*a, *b) == std::cmp::Ordering::Less)
            }
            (Value::Float64(a), Value::Float64(b)) => {
                bool3(total_cmp_f64(*a, *b) == std::cmp::Ordering::Less)
            }
            (Value::Bytea(a), Value::Bytea(b)) => bool3(a < b),
            (Value::Uuid(a), Value::Uuid(b)) => bool3(a < b),
            (Value::Timestamp(a), Value::Timestamp(b)) => bool3(a < b),
            (Value::Timestamptz(a), Value::Timestamptz(b)) => bool3(a < b),
            (Value::Date(a), Value::Date(b)) => bool3(a < b),
            (Value::Time(a), Value::Time(b)) => bool3(a < b),
            (Value::Interval(a), Value::Interval(b)) => bool3(a < b),
            (Value::Enum(a), Value::Enum(b)) => bool3(a.sort_key < b.sort_key),
            (Value::Host(a), Value::Host(b)) => bool3(a.class_cmp(b).is_lt()),
            // Composite `<` is lexicographic with PG row-comparison NULL propagation
            // (spec/design/composite.md §5): the first field that is not equal decides via its own
            // `<`; a field whose `=` is UNKNOWN (a NULL operand) makes the whole comparison UNKNOWN;
            // all-equal rows are not `<`.
            (Value::Composite(a), Value::Composite(b)) => composite_order3(a, b, false),
            // Array `<` uses PG `array_cmp` total order (spec/design/array.md §5): element-wise,
            // NULL sorts after every non-NULL (NULLs mutually equal), shorter prefix sorts first.
            // Always definite (the btree total order), never UNKNOWN.
            (Value::Array(a), Value::Array(b)) => {
                bool3(array_total_cmp(a, b) == std::cmp::Ordering::Less)
            }
            // Range `<` uses PG `range_cmp` total order (spec/design/ranges.md §6): `empty` below
            // every non-empty, then lower bound, then upper bound — accounting for infinity and
            // inclusivity. Always definite (the btree total order), never UNKNOWN.
            (Value::Range(a), Value::Range(b)) => {
                bool3(crate::range::range_total_cmp(a, b) == std::cmp::Ordering::Less)
            }
            // jsonb `<` uses PG's total btree order (spec/design/json.md §5): type rank, then
            // per-kind ordering (containers by count first). Always definite, never UNKNOWN.
            (Value::Jsonb(a), Value::Jsonb(b)) => bool3(a.cmp(b) == std::cmp::Ordering::Less),
            (Value::Unfetched(_), _) | (_, Value::Unfetched(_)) => {
                panic!("BUG: unfetched large value escaped the storage layer")
            }
            _ => ThreeValued::Unknown,
        }
    }

    /// Three-valued ordering predicate `self > other` (numerics by value with int↔decimal
    /// promotion; text by `C` collation = UTF-8 byte order; boolean by value, false < true).
    pub fn gt3(&self, other: &Value) -> ThreeValued {
        if let Some(ord) = numeric_cmp(self, other) {
            return bool3(ord == std::cmp::Ordering::Greater);
        }
        match (self, other) {
            (Value::Text(a), Value::Text(b)) => bool3(a.as_bytes() > b.as_bytes()),
            (Value::Bpchar(_) | Value::Text(_), Value::Bpchar(_) | Value::Text(_)) => {
                bool3(string_view(self).as_bytes() > string_view(other).as_bytes())
            }
            (Value::Bool(a), Value::Bool(b)) => bool3(a > b),
            (Value::Float32(a), Value::Float32(b)) => {
                bool3(total_cmp_f32(*a, *b) == std::cmp::Ordering::Greater)
            }
            (Value::Float64(a), Value::Float64(b)) => {
                bool3(total_cmp_f64(*a, *b) == std::cmp::Ordering::Greater)
            }
            (Value::Bytea(a), Value::Bytea(b)) => bool3(a > b),
            (Value::Uuid(a), Value::Uuid(b)) => bool3(a > b),
            (Value::Timestamp(a), Value::Timestamp(b)) => bool3(a > b),
            (Value::Timestamptz(a), Value::Timestamptz(b)) => bool3(a > b),
            (Value::Date(a), Value::Date(b)) => bool3(a > b),
            (Value::Time(a), Value::Time(b)) => bool3(a > b),
            (Value::Interval(a), Value::Interval(b)) => bool3(a > b),
            (Value::Enum(a), Value::Enum(b)) => bool3(a.sort_key > b.sort_key),
            (Value::Host(a), Value::Host(b)) => bool3(a.class_cmp(b).is_gt()),
            // Composite `>` — the lexicographic mirror of `<` (spec/design/composite.md §5).
            (Value::Composite(a), Value::Composite(b)) => composite_order3(a, b, true),
            // Array `>` — the total-order mirror of `<` (spec/design/array.md §5).
            (Value::Array(a), Value::Array(b)) => {
                bool3(array_total_cmp(a, b) == std::cmp::Ordering::Greater)
            }
            // Range `>` — the total-order mirror of `<` (spec/design/ranges.md §6).
            (Value::Range(a), Value::Range(b)) => {
                bool3(crate::range::range_total_cmp(a, b) == std::cmp::Ordering::Greater)
            }
            // jsonb `>` — the total-order mirror of `<` (spec/design/json.md §5).
            (Value::Jsonb(a), Value::Jsonb(b)) => bool3(a.cmp(b) == std::cmp::Ordering::Greater),
            (Value::Unfetched(_), _) | (_, Value::Unfetched(_)) => {
                panic!("BUG: unfetched large value escaped the storage layer")
            }
            _ => ThreeValued::Unknown,
        }
    }

    /// NULL-safe equality — the `IS NOT DISTINCT FROM` primitive (CLAUDE.md §4,
    /// spec/design/functions.md §3). NULL is a comparable value, not a poison: two NULLs
    /// are "not distinct" (the same), a NULL and a present value are distinct, and two
    /// present values (integer or text) compare by value. The answer is **always**
    /// definite — there is no UNKNOWN here, which is the whole point of the operator.
    /// `IS DISTINCT FROM` is the negation of this. (The resolver guarantees same-family
    /// non-null operands, so they reduce to `eq3`, which is definite when neither is NULL.)
    pub fn not_distinct_from(&self, other: &Value) -> bool {
        match (self, other) {
            (Value::Null, Value::Null) => true,
            (Value::Null, _) | (_, Value::Null) => false,
            // Two composites are "not distinct" iff every field pair is not distinct — NULL-safe,
            // so a NULL field equals a NULL field (not the 3VL `eq3`), and a promoted field pair
            // (int vs decimal, f32 vs f64 — an anonymous record) compares by value.
            (Value::Composite(a), Value::Composite(b)) => {
                a.len() == b.len() && a.iter().zip(b.iter()).all(|(x, y)| x.not_distinct_from(y))
            }
            // Two arrays are "not distinct" iff structurally equal (the same btree equality as
            // `==`/`eq3`; NULL elements are mutually equal).
            (Value::Array(a), Value::Array(b)) => a == b,
            // Two ranges are "not distinct" iff structurally equal over the canonical form (the
            // same equality as `==`/`eq3`).
            (Value::Range(a), Value::Range(b)) => a == b,
            _ => self.eq3(other) == ThreeValued::True,
        }
    }

    /// PostgreSQL's `IS [NOT] NULL` test (spec/design/composite.md §5) — for a composite these are
    /// **not** negations of each other, they are the all-fields rule, and it is **one level deep,
    /// NOT recursive** (the empirically-probed PG 18 behavior — the differential oracle). A field
    /// counts as "null" only if it is itself SQL-NULL; a *composite-valued* field is a non-null
    /// value, so it counts as **present** and is not descended into. `negated = false` (`IS NULL`):
    /// TRUE iff this value is SQL-NULL **or** every immediate field is SQL-NULL. `negated = true`
    /// (`IS NOT NULL`): TRUE iff this value is non-NULL **and** every immediate field is non-SQL-NULL.
    /// So `ROW(1, NULL)` is FALSE for both, and `ROW(ROW(NULL,NULL), ROW(NULL,NULL)) IS NULL` is
    /// FALSE (the inner rows are non-null values). A scalar follows the ordinary rule. Always definite.
    pub fn is_null_test(&self, negated: bool) -> bool {
        match self {
            Value::Composite(fields) => {
                if negated {
                    // IS NOT NULL: every immediate field is a non-(SQL-)NULL value.
                    fields.iter().all(|f| !matches!(f, Value::Null))
                } else {
                    // IS NULL: every immediate field is SQL-NULL (a composite field is NOT).
                    fields.iter().all(|f| matches!(f, Value::Null))
                }
            }
            // A whole-value NULL: IS NULL → true, IS NOT NULL → false.
            Value::Null => !negated,
            // Any present scalar: IS NULL → false, IS NOT NULL → true.
            _ => negated,
        }
    }
}

/// Three-valued lexicographic row ordering (PG row comparison, spec/design/composite.md §5),
/// shared by `lt3` (`gt = false`) and `gt3` (`gt = true`): walk fields; the first whose `=` is
/// FALSE decides via that field's `<`/`>`; the first whose `=` is UNKNOWN (a NULL operand) makes
/// the whole comparison UNKNOWN; all-equal rows are neither `<` nor `>` (FALSE). Arity matches
/// (same composite type — the resolver's gate).
fn composite_order3(a: &[Value], b: &[Value], gt: bool) -> ThreeValued {
    for (x, y) in a.iter().zip(b.iter()) {
        match x.eq3(y) {
            ThreeValued::True => continue,
            ThreeValued::False => return if gt { x.gt3(y) } else { x.lt3(y) },
            ThreeValued::Unknown => return ThreeValued::Unknown,
        }
    }
    ThreeValued::False
}

/// PostgreSQL `record_out` (spec/design/composite.md §8): render a composite's fields as
/// `(f1,f2,…)`. A NULL field is the empty string between delimiters; every other field is rendered
/// by its own `render` and double-quoted iff it is empty or contains a delimiter / quote /
/// backslash / whitespace. Inside the quotes PostgreSQL **doubles** an embedded `"` → `""` and an
/// embedded `\` → `\\` (NOT backslash-escaping — `record_in` is the exact inverse). Recurses
/// naturally — a nested composite's text contains parens/commas, so it is quoted. The spelling must
/// equal PG byte-for-byte (CLAUDE.md §8).
pub fn record_out(fields: &[Value]) -> String {
    record_out_zoned(fields, None).expect("the canonical render cannot fail")
}

/// [`record_out`] with each field rendered by [`Value::render_zoned`] — a `timestamptz` field in
/// `zone` when one is given (timezones.md §9.5).
pub(crate) fn record_out_zoned(
    fields: &[Value],
    zone: Option<&crate::timezone::ZoneRef>,
) -> EngineResult<String> {
    let mut out = String::from("(");
    for (i, f) in fields.iter().enumerate() {
        if i > 0 {
            out.push(',');
        }
        if matches!(f, Value::Null) {
            continue; // a NULL field is the empty string between delimiters (unquoted)
        }
        let s = f.render_element_zoned(zone)?;
        if record_field_needs_quote(&s) {
            out.push('"');
            for ch in s.chars() {
                // PG doubles `"` and `\` (rowtypes.c record_out): emit the char twice.
                if ch == '"' || ch == '\\' {
                    out.push(ch);
                }
                out.push(ch);
            }
            out.push('"');
        } else {
            out.push_str(&s);
        }
    }
    out.push(')');
    Ok(out)
}

/// PostgreSQL `record_in` tokenizer (spec/design/composite.md §8) — the exact inverse of
/// `record_out`. Splits the text of a composite literal `(f1,f2,…)` into its raw field tokens
/// **without** type coercion: the caller (the executor) coerces each token to its field type. A
/// field is either quoted (`"…"` with `""`→`"` and `\x`→`x` un-escaping) or unquoted (read literally
/// up to the next top-level `,`/`)`, with `\x`→`x`); an **unquoted empty** field is SQL-NULL
/// (`None`), a quoted empty field is the empty string (`Some("")`). Surrounding ASCII whitespace
/// around the whole literal is ignored; whitespace *inside* an unquoted token is preserved (PG
/// leaves trimming to each field's input function). Returns `None` on a malformed literal — the
/// executor maps that to `22P02` (kept error-free so `value` need not depend on the error type).
pub fn parse_record_tokens(input: &str) -> Option<Vec<Option<String>>> {
    let s = input.trim_matches(|c: char| c.is_ascii_whitespace());
    let mut chars = s.chars().peekable();
    if chars.next() != Some('(') {
        return None;
    }
    let mut fields: Vec<Option<String>> = Vec::new();
    loop {
        let mut buf = String::new();
        let mut quoted = false;
        let mut present = false;
        if chars.peek() == Some(&'"') {
            quoted = true;
            present = true;
            chars.next(); // opening quote
            loop {
                match chars.next() {
                    None => return None, // unterminated quoted field
                    Some('"') => {
                        if chars.peek() == Some(&'"') {
                            chars.next();
                            buf.push('"'); // doubled quote → one quote
                        } else {
                            break; // closing quote
                        }
                    }
                    Some('\\') => {
                        let c = chars.next()?;
                        buf.push(c)
                    }
                    Some(c) => buf.push(c),
                }
            }
            // A quoted field may be followed by ASCII whitespace before the delimiter (PG).
            while matches!(chars.peek(), Some(c) if c.is_ascii_whitespace()) {
                chars.next();
            }
        } else {
            // Unquoted: read literally until a top-level `,`/`)`, processing `\x`→`x`.
            loop {
                match chars.peek() {
                    None => return None, // missing ')'
                    Some(',') | Some(')') => break,
                    Some('\\') => {
                        chars.next();
                        {
                            let c = chars.next()?;
                            buf.push(c);
                            present = true;
                        }
                    }
                    Some(&c) => {
                        buf.push(c);
                        present = true;
                        chars.next();
                    }
                }
            }
        }
        // An unquoted empty field is SQL-NULL; a quoted (even empty) field is the string.
        fields.push(if present || quoted { Some(buf) } else { None });
        match chars.next() {
            Some(',') => continue,
            Some(')') => break,
            _ => return None,
        }
    }
    // Nothing but trailing nothing may follow the closing ')'.
    if chars.next().is_some() {
        return None;
    }
    Some(fields)
}

/// Whether a `record_out` field token must be double-quoted: the empty string, or any token
/// containing a comma, parenthesis, double-quote, backslash, or whitespace (C-locale `isspace`:
/// space, tab, newline, vertical tab, form feed, carriage return) — PostgreSQL's exact rule.
fn record_field_needs_quote(s: &str) -> bool {
    s.is_empty()
        || s.chars().any(|c| {
            matches!(
                c,
                '"' | '\\' | '(' | ')' | ',' | ' ' | '\t' | '\n' | '\x0b' | '\x0c' | '\r'
            )
        })
}

/// PG `array_cmp` total order over two arrays (spec/design/array.md §5): walk the **flattened**
/// element pairs in row-major order — the first non-equal pair decides; then fewer total elements
/// sorts first; then smaller `ndim`; then, per dimension, smaller length, then smaller lower bound.
/// NULL elements are comparable — a NULL sorts AFTER every non-NULL and two NULLs are equal (the
/// NULLs-last total order, [compare.toml] `null_ordering`). Always total/definite (never UNKNOWN).
fn array_total_cmp(a: &ArrayVal, b: &ArrayVal) -> std::cmp::Ordering {
    use std::cmp::Ordering;
    for (x, y) in a.elements.iter().zip(b.elements.iter()) {
        let o = elem_total_cmp(x, y);
        if o != Ordering::Equal {
            return o;
        }
    }
    array_shape_cmp(a, b)
}

/// [`array_total_cmp`]'s tail once every shared element pair compared equal: fewer total elements
/// first, then smaller `ndim`, then per dimension smaller length and smaller lower bound.
pub(crate) fn array_shape_cmp(a: &ArrayVal, b: &ArrayVal) -> std::cmp::Ordering {
    use std::cmp::Ordering;
    // Equal up to the shorter element list: fewer elements sorts first, then dimensionality.
    match a.elements.len().cmp(&b.elements.len()) {
        Ordering::Equal => {}
        ne => return ne,
    }
    match a.ndim().cmp(&b.ndim()) {
        Ordering::Equal => {}
        ne => return ne,
    }
    for d in 0..a.ndim() {
        match a.dims[d].cmp(&b.dims[d]) {
            Ordering::Equal => {}
            ne => return ne,
        }
        match a.lbounds[d].cmp(&b.lbounds[d]) {
            Ordering::Equal => {}
            ne => return ne,
        }
    }
    Ordering::Equal
}

/// Total order over two array elements, with NULL the largest value (NULLs-last) and two NULLs
/// equal. A **composite** element recurses through the composite *total order* (NULLs-last per
/// field), and a nested array through [`array_total_cmp`] — **NOT** the composite 3VL `eq3`/`lt3`,
/// which can be UNKNOWN for a NULL field and would break array comparison's "always a definite
/// boolean" guarantee (spec/design/array.md §5 — the array-of-composite subtlety; this must agree
/// with `executor::value_cmp`, the ORDER BY path). A present scalar element uses its definite
/// `eq3`/`lt3`.
fn elem_total_cmp(x: &Value, y: &Value) -> std::cmp::Ordering {
    use std::cmp::Ordering;
    match (x, y) {
        (Value::Null, Value::Null) => Ordering::Equal,
        (Value::Null, _) => Ordering::Greater, // NULL sorts last
        (_, Value::Null) => Ordering::Less,
        (Value::Composite(a), Value::Composite(b)) => composite_total_cmp(a, b),
        (Value::Array(a), Value::Array(b)) => array_total_cmp(a, b),
        _ => {
            if x.eq3(y) == ThreeValued::True {
                Ordering::Equal
            } else if x.lt3(y) == ThreeValued::True {
                Ordering::Less
            } else {
                Ordering::Greater
            }
        }
    }
}

/// Total order over two composite values of the same type: lexicographic over fields, each compared
/// by [`elem_total_cmp`] (so a NULL field sorts last and two NULL fields are equal — the composite
/// *sort key*, NOT the 3VL row comparison), with a field-count tiebreak for totality. This is the
/// order an array of composites uses for a composite element, kept identical to the composite ORDER
/// BY key (`executor::value_cmp`'s composite arm) so `<` and `ORDER BY` never disagree.
fn composite_total_cmp(a: &[Value], b: &[Value]) -> std::cmp::Ordering {
    for (x, y) in a.iter().zip(b.iter()) {
        let o = elem_total_cmp(x, y);
        if o != std::cmp::Ordering::Equal {
            return o;
        }
    }
    a.len().cmp(&b.len())
}

/// PostgreSQL `array_out` (spec/design/array.md §7): render an array as `{e1,e2,…}`, with nested
/// braces for a multidimensional value (`{{1,2},{3,4}}`) and an optional `[l1:u1][l2:u2]=` lower-
/// bound prefix when **any** lower bound differs from 1 (PG emits the bounds only then). A NULL
/// element is the unquoted token `NULL`; every other element is rendered by its own `render` and
/// double-quoted iff it is empty, equals the literal `NULL` (case-insensitive), or contains a
/// delimiter / brace / quote / backslash / whitespace. Inside the quotes PostgreSQL **backslash-
/// escapes** an embedded `"` → `\"` and `\` → `\\` (the contrast with `record_out`, which doubles).
/// The empty array renders `{}`. The spelling must equal PG byte-for-byte (CLAUDE.md §8).
pub fn array_out(a: &ArrayVal) -> String {
    array_out_zoned(a, None).expect("the canonical render cannot fail")
}

/// [`array_out`] with each element rendered by [`Value::render_zoned`] — a `timestamptz` at any
/// depth in `zone` when one is given (the session render and the `array → text` cast,
/// timezones.md §9.5).
pub(crate) fn array_out_zoned(
    a: &ArrayVal,
    zone: Option<&crate::timezone::ZoneRef>,
) -> EngineResult<String> {
    if a.elements.is_empty() {
        return Ok("{}".to_string()); // the empty array (ndim 0)
    }
    let mut out = String::new();
    if a.lbounds.iter().any(|&lb| lb != 1) {
        // The dimension prefix `[l1:u1][l2:u2]…=` (PG only emits it when a bound ≠ 1).
        for d in 0..a.ndim() {
            out.push('[');
            out.push_str(&a.lbounds[d].to_string());
            out.push(':');
            out.push_str(&a.ubound(d).to_string());
            out.push(']');
        }
        out.push('=');
    }
    let mut cursor = 0usize;
    render_array_dim(a, 0, &mut cursor, &mut out, zone)?;
    Ok(out)
}

/// Render the brace structure for dimension `d` of `a`, consuming flattened elements via `cursor`
/// (the helper for [`array_out`]). The innermost dimension renders elements; outer dimensions
/// recurse into nested braces.
fn render_array_dim(
    a: &ArrayVal,
    d: usize,
    cursor: &mut usize,
    out: &mut String,
    zone: Option<&crate::timezone::ZoneRef>,
) -> EngineResult<()> {
    out.push('{');
    for k in 0..a.dims[d] {
        if k > 0 {
            out.push(',');
        }
        if d + 1 == a.ndim() {
            render_array_elem(&a.elements[*cursor], out, zone)?;
            *cursor += 1;
        } else {
            render_array_dim(a, d + 1, cursor, out, zone)?;
        }
    }
    out.push('}');
    Ok(())
}

/// Render one array element (with PG `array_out` quoting; a NULL element is the unquoted `NULL`).
fn render_array_elem(
    e: &Value,
    out: &mut String,
    zone: Option<&crate::timezone::ZoneRef>,
) -> EngineResult<()> {
    match e {
        Value::Null => out.push_str("NULL"),
        _ => {
            let s = e.render_element_zoned(zone)?;
            if array_elem_needs_quote(&s) {
                out.push('"');
                for ch in s.chars() {
                    if ch == '"' || ch == '\\' {
                        out.push('\\');
                    }
                    out.push(ch);
                }
                out.push('"');
            } else {
                out.push_str(&s);
            }
        }
    }
    Ok(())
}

/// The structured result of [`parse_array_literal`]: the shape (`dims`, `lbounds`) and the
/// row-major elements, each already converted by the caller's element conversion. No elements is
/// the empty array (`dims` and `lbounds` empty).
pub struct ParsedArray<T> {
    pub dims: Vec<usize>,
    pub lbounds: Vec<i32>,
    pub elements: Vec<T>,
}

/// A malformed array literal: `22P02` `malformed array literal: "{input}"` with PostgreSQL's
/// `array_in` Detail (spec/design/error-fields.md §9.9.2), or none (`detail` = `None`, jed's
/// seventh-dimension divergence, §9.7).
fn array_malformed(input: &str, detail: Option<&str>) -> crate::error::EngineError {
    crate::error::EngineError::new(
        crate::error::SqlState::InvalidTextRepresentation,
        format!("malformed array literal: \"{input}\""),
    )
    .with_detail(detail.map(str::to_string))
}

/// PostgreSQL's `scanner_isspace` set (spec/design/error-fields.md §9.9).
fn is_array_space(b: u8) -> bool {
    matches!(b, b' ' | b'\t' | b'\n' | b'\r' | 0x0b | 0x0c)
}

/// One `ReadArrayToken` token.
enum ArrayToken {
    LevelStart,
    LevelEnd,
    Delim,
    /// An element: `None` is the unquoted, unescaped `NULL`.
    Elem(Option<String>),
}

/// PostgreSQL 18 `array_in` (spec/design/array.md §7, step for step per
/// spec/design/error-fields.md §9.9.2) — the inverse of `array_out`. Parses an optional dimension
/// prefix (`[l:u]` or `[u]` items, then `=`), then the brace structure `{…}` as a token loop. Each
/// element is handed to `convert` **as it is read** (`None` is a NULL element), so an element's own
/// error precedes any later structural error. Returns the shape and the converted elements; a
/// malformed literal is `22P02` with the Detail naming where the scan stopped, an inverted declared
/// bound `2202E`, and the dimension limits `54000`.
pub fn parse_array_literal<T>(
    input: &str,
    convert: &mut dyn FnMut(Option<String>) -> EngineResult<T>,
) -> EngineResult<ParsedArray<T>> {
    let b = input.as_bytes();
    let mut p = 0usize;

    // ReadArrayDimensions.
    let mut ndim = 0usize;
    let mut dim: [i64; ARRAY_MAXDIM] = [-1; ARRAY_MAXDIM];
    let mut lbound: [i32; ARRAY_MAXDIM] = [1; ARRAY_MAXDIM];
    loop {
        while p < b.len() && is_array_space(b[p]) {
            p += 1;
        }
        if b.get(p) != Some(&b'[') {
            break;
        }
        p += 1;
        if ndim >= ARRAY_MAXDIM {
            // jed's 22P02 with no Detail where PostgreSQL raises 54000 (error-fields.md §9.7).
            return Err(array_malformed(input, None));
        }
        let Some(first) = read_dimension_int(b, &mut p)? else {
            return Err(array_malformed(
                input,
                Some("\"[\" must introduce explicitly-specified array dimensions."),
            ));
        };
        let (lb, ub) = if b.get(p) == Some(&b':') {
            p += 1;
            match read_dimension_int(b, &mut p)? {
                Some(u) => (first, u),
                None => {
                    return Err(array_malformed(
                        input,
                        Some("Missing array dimension value."),
                    ));
                }
            }
        } else {
            (1, first)
        };
        if b.get(p) != Some(&b']') {
            return Err(array_malformed(
                input,
                Some("Missing \"]\" after array dimensions."),
            ));
        }
        p += 1;
        // PG ReadArrayDimensions, in its order: an inverted bound, an upper bound of exactly
        // i32::MAX (disallowed so `lb + len` stays computable — `check_array_shape`), then a
        // dimension length that overflows an i32.
        if ub < lb {
            return Err(EngineError::new(
                SqlState::ArraySubscriptError,
                "upper bound cannot be less than lower bound".to_string(),
            ));
        }
        if ub == i32::MAX {
            return Err(EngineError::new(
                SqlState::ProgramLimitExceeded,
                format!("array upper bound is too large: {}", i32::MAX),
            ));
        }
        let len = ub as i64 - lb as i64 + 1;
        if len > i32::MAX as i64 {
            return Err(array_size_error());
        }
        dim[ndim] = len;
        lbound[ndim] = lb;
        ndim += 1;
    }
    let dimensions_specified = ndim != 0;

    // The opening brace.
    if !dimensions_specified {
        if b.get(p) != Some(&b'{') {
            return Err(array_malformed(
                input,
                Some("Array value must start with \"{\" or dimension information."),
            ));
        }
    } else {
        if b.get(p) != Some(&b'=') {
            return Err(array_malformed(
                input,
                Some("Missing \"=\" after array dimensions."),
            ));
        }
        p += 1;
        while p < b.len() && is_array_space(b[p]) {
            p += 1;
        }
        if b.get(p) != Some(&b'{') {
            return Err(array_malformed(
                input,
                Some("Array contents must start with \"{\"."),
            ));
        }
    }

    // ReadArrayStr: the token loop.
    let dimension_error = |input: &str| {
        if dimensions_specified {
            array_malformed(
                input,
                Some("Specified array dimensions do not match array contents."),
            )
        } else {
            array_malformed(
                input,
                Some("Multidimensional arrays must have sub-arrays with matching dimensions."),
            )
        }
    };
    let mut elements: Vec<T> = Vec::new();
    let mut nest_level = 0usize;
    let mut nelems: [i64; ARRAY_MAXDIM] = [0; ARRAY_MAXDIM];
    let mut ndim_frozen = dimensions_specified;
    let mut expect_delim = false;
    loop {
        match read_array_token(input, &mut p)? {
            ArrayToken::LevelStart => {
                if expect_delim {
                    return Err(array_malformed(input, Some("Unexpected \"{\" character.")));
                }
                if nest_level >= ARRAY_MAXDIM {
                    // jed's 22P02 with no Detail where PostgreSQL raises 54000 (§9.7).
                    return Err(array_malformed(input, None));
                }
                nelems[nest_level] = 0;
                nest_level += 1;
                if nest_level > ndim {
                    if ndim_frozen {
                        return Err(dimension_error(input));
                    }
                    ndim = nest_level;
                }
            }
            ArrayToken::LevelEnd => {
                if nelems[nest_level - 1] > 0 && !expect_delim {
                    return Err(array_malformed(input, Some("Unexpected \"}\" character.")));
                }
                nest_level -= 1;
                if nest_level > 0 {
                    nelems[nest_level - 1] += 1;
                }
                if dim[nest_level] < 0 {
                    dim[nest_level] = nelems[nest_level];
                } else if nelems[nest_level] != dim[nest_level] {
                    return Err(dimension_error(input));
                }
                expect_delim = true;
            }
            ArrayToken::Delim => {
                if !expect_delim {
                    return Err(array_malformed(input, Some("Unexpected \",\" character.")));
                }
                expect_delim = false;
            }
            ArrayToken::Elem(tok) => {
                if expect_delim {
                    return Err(array_malformed(input, Some("Unexpected array element.")));
                }
                elements.push(convert(tok)?);
                ndim_frozen = true;
                if nest_level != ndim {
                    return Err(dimension_error(input));
                }
                nelems[nest_level - 1] += 1;
                expect_delim = true;
            }
        }
        if nest_level == 0 {
            break;
        }
    }

    // Only whitespace may follow the closing brace.
    while p < b.len() {
        if !is_array_space(b[p]) {
            return Err(array_malformed(
                input,
                Some("Junk after closing right brace."),
            ));
        }
        p += 1;
    }
    if elements.is_empty() {
        return Ok(ParsedArray {
            dims: Vec::new(),
            lbounds: Vec::new(),
            elements,
        });
    }
    let dims: Vec<usize> = dim[..ndim].iter().map(|&d| d as usize).collect();
    let lbounds: Vec<i32> = lbound[..ndim].to_vec();
    check_array_shape(&dims, &lbounds, elements.len(), false)?;
    Ok(ParsedArray {
        dims,
        lbounds,
        elements,
    })
}

/// PostgreSQL's `ReadDimensionInt`: an optional `+`/`-` then decimal digits at `*p`. `None` (with
/// `*p` unchanged) when there is no integer — the next byte is not a digit or sign, or no digit
/// follows the sign. An integer outside the i32 domain is `54000`.
fn read_dimension_int(b: &[u8], p: &mut usize) -> EngineResult<Option<i32>> {
    let mut i = *p;
    let mut negative = false;
    match b.get(i) {
        Some(b'+') => i += 1,
        Some(b'-') => {
            negative = true;
            i += 1;
        }
        Some(c) if c.is_ascii_digit() => {}
        _ => return Ok(None),
    }
    let digits_start = i;
    let mut magnitude: i64 = 0;
    while let Some(c) = b.get(i).copied().filter(u8::is_ascii_digit) {
        // Saturate well past the i32 domain; the range check below rejects it.
        magnitude = (magnitude * 10 + (c - b'0') as i64).min(1 << 40);
        i += 1;
    }
    if i == digits_start {
        return Ok(None);
    }
    let value = if negative { -magnitude } else { magnitude };
    if value > i32::MAX as i64 || value < i32::MIN as i64 {
        return Err(crate::error::EngineError::new(
            crate::error::SqlState::ProgramLimitExceeded,
            "array bound is out of integer range".to_string(),
        ));
    }
    *p = i;
    Ok(Some(value as i32))
}

/// PostgreSQL's `ReadArrayToken`: one token from `*p` (spec/design/error-fields.md §9.9.2).
fn read_array_token(input: &str, p: &mut usize) -> EngineResult<ArrayToken> {
    let b = input.as_bytes();
    let end_of_input = || array_malformed(input, Some("Unexpected end of input."));
    let mut i = *p;
    loop {
        match b.get(i) {
            None => return Err(end_of_input()),
            Some(b'{') => {
                *p = i + 1;
                return Ok(ArrayToken::LevelStart);
            }
            Some(b'}') => {
                *p = i + 1;
                return Ok(ArrayToken::LevelEnd);
            }
            Some(b',') => {
                *p = i + 1;
                return Ok(ArrayToken::Delim);
            }
            Some(&c) if is_array_space(c) => i += 1,
            Some(_) => break,
        }
    }
    let mut buf: Vec<u8> = Vec::new();
    if b[i] == b'"' {
        // A quoted element.
        i += 1;
        loop {
            match b.get(i) {
                None => return Err(end_of_input()),
                Some(b'\\') => {
                    i += 1;
                    let Some(&c) = b.get(i) else {
                        return Err(end_of_input());
                    };
                    buf.push(c);
                    i += 1;
                }
                Some(b'"') => {
                    i += 1;
                    loop {
                        match b.get(i) {
                            None => return Err(end_of_input()),
                            Some(b',') | Some(b'}') | Some(b'{') => {
                                *p = i;
                                return Ok(ArrayToken::Elem(Some(bytes_to_string(buf))));
                            }
                            Some(&c) if is_array_space(c) => i += 1,
                            Some(_) => {
                                return Err(array_malformed(
                                    input,
                                    Some("Incorrectly quoted array element."),
                                ));
                            }
                        }
                    }
                }
                Some(&c) => {
                    buf.push(c);
                    i += 1;
                }
            }
        }
    }
    // An unquoted element: trailing whitespace is dropped unless escaped (`dstlen`).
    let mut dstlen = 0usize;
    let mut has_escapes = false;
    loop {
        match b.get(i) {
            None => return Err(end_of_input()),
            Some(b'{') => return Err(array_malformed(input, Some("Unexpected \"{\" character."))),
            Some(b'"') => {
                return Err(array_malformed(
                    input,
                    Some("Incorrectly quoted array element."),
                ));
            }
            Some(b'\\') => {
                i += 1;
                let Some(&c) = b.get(i) else {
                    return Err(end_of_input());
                };
                buf.push(c);
                i += 1;
                dstlen = buf.len();
                has_escapes = true;
            }
            Some(b',') | Some(b'}') => {
                buf.truncate(dstlen);
                *p = i;
                if !has_escapes && buf.eq_ignore_ascii_case(b"NULL") {
                    return Ok(ArrayToken::Elem(None));
                }
                return Ok(ArrayToken::Elem(Some(bytes_to_string(buf))));
            }
            Some(&c) => {
                buf.push(c);
                if !is_array_space(c) {
                    dstlen = buf.len();
                }
                i += 1;
            }
        }
    }
}

/// An element's bytes as text. The scan removes only ASCII bytes from valid UTF-8 input, so the
/// result stays valid UTF-8.
fn bytes_to_string(buf: Vec<u8>) -> String {
    match String::from_utf8(buf) {
        Ok(s) => s,
        Err(e) => String::from_utf8_lossy(e.as_bytes()).into_owned(),
    }
}

/// Whether an `array_out` element token must be double-quoted: the empty string, the literal
/// `NULL` (any case — else it would parse back as a NULL element), or any token containing a
/// comma, brace, double-quote, backslash, or whitespace — PostgreSQL's exact rule.
fn array_elem_needs_quote(s: &str) -> bool {
    s.is_empty()
        || s.eq_ignore_ascii_case("NULL")
        || s.chars().any(|c| {
            matches!(
                c,
                '"' | '\\' | '{' | '}' | ',' | ' ' | '\t' | '\n' | '\x0b' | '\x0c' | '\r'
            )
        })
}

fn bool3(b: bool) -> ThreeValued {
    if b {
        ThreeValued::True
    } else {
        ThreeValued::False
    }
}

// --- the PostgreSQL float8out / float4out text (spec/design/float.md §9) -------------------
//
// The text of a float wherever it is rendered: a result cell, CAST(float AS text), an array or
// composite's text, a JSON document, EXPLAIN. Its digits are those of PostgreSQL's Ryu (src/common/d2s.c / f2s.c, built with STRICTLY_SHORTEST 0):
// the fewest significant digits of a decimal STRICTLY inside the float's rounding interval, the
// one nearest the exact value, a tie to the even last digit. Its layout is Ryu's `to_chars`:
// fixed-point when the decimal exponent is in [-4, 15) for an f64 or [-4, 6) for an f32, otherwise
// `d[.ddd]e±XX` with at least two exponent digits.

/// A float value as an `f64` (an `f32` widens exactly) and whether it is an `f32`.
pub(crate) fn float_of(v: &Value) -> Option<(f64, bool)> {
    match v {
        Value::Float32(f) => Some((f64::from(*f), true)),
        Value::Float64(f) => Some((*f, false)),
        _ => None,
    }
}

/// PostgreSQL's shortest decimal of a finite, nonzero float at its width: its sign, its significant
/// digits (no leading or trailing zeros), and the decimal exponent of the first digit. An f64 takes
/// the native shortest round trip when [`float_native_shortest_agrees`] proves it equal; otherwise
/// (and for every f32) the digits are computed exactly, from the native length: a native formatter
/// accepts every decimal Ryu does, so its shortest is never longer.
fn float_shortest(f: f64, is32: bool) -> (bool, String, i32) {
    let (neg, m, e, lower_tight) = if is32 {
        let bits = (f as f32).to_bits();
        let (be, frac) = (
            ((bits >> 23) & 0xff) as i32,
            u64::from(bits & ((1 << 23) - 1)),
        );
        let (m, e) = if be == 0 {
            (frac, -149)
        } else {
            (frac | 1 << 23, be - 150)
        };
        (bits >> 31 != 0, m, e, frac == 0 && be > 1)
    } else {
        let bits = f.to_bits();
        let (be, frac) = (((bits >> 52) & 0x7ff) as i32, bits & ((1 << 52) - 1));
        let (m, e) = if be == 0 {
            (frac, -1074)
        } else {
            (frac | 1 << 52, be - 1075)
        };
        (bits >> 63 != 0, m, e, frac == 0 && be > 1)
    };
    // `{:e}` is the shortest round trip in scientific form: "d.ddde-X".
    let s = if is32 {
        format!("{:e}", (f as f32).abs())
    } else {
        format!("{:e}", f.abs())
    };
    let (mantissa, exp) = s.split_once('e').expect("{:e} prints an exponent");
    let digits = mantissa.replacen('.', "", 1);
    if !is32 && float_native_shortest_agrees(m, e, lower_tight) {
        let exp = exp.parse().expect("{:e} prints an integer exponent");
        return (neg, digits, exp);
    }
    let (digits, exp) = crate::decimal::float_shortest_exact(m, e, lower_tight, digits.len());
    (neg, digits, exp)
}

/// Whether the binary64 `m·2^e` (m > 0) cannot be a case where a native shortest round trip (≤ 17
/// digits, the nearest of its length) differs from PostgreSQL's: neither an exact tie between two
/// shortest candidates nor a candidate ON a bound of the rounding interval, which a native
/// formatter may accept and Ryu does not. `lower_tight` says the interval's lower half is a quarter
/// ulp (m is a power of two above the lowest binade).
///
/// An integer below 2^53 has an interval at most one unit wide, whose bounds have more digits than
/// the integer, so the integer is the only candidate of its length or shorter. Otherwise both
/// failures need a value with few significant digits. A tie needs the exact value to have at most 18,
/// so (with the odd part o and exponent k of the value o·2^k) k is in [-25, -1]: a negative k gives
/// o·5^-k significant digits, at least 5^25's 18 for k ≤ -25, and an integer cannot tie (its
/// shortest candidates lie a whole unit of their last digit apart, wider than the interval). A
/// bound (2m±1)·2^(e-1), or (4m-1)·2^(e-2), is a candidate only if it has at most 17 significant
/// digits: a negative exponent k needs k ≥ -24 by the same count; an integer bound needs to be under
/// 10^17 or to end in a zero, which needs a factor 5 in its odd part.
fn float_native_shortest_agrees(m: u64, e: i32, lower_tight: bool) -> bool {
    let (o, k) = (m >> m.trailing_zeros(), e + m.trailing_zeros() as i32);
    if (0..53).contains(&k) && o < 1 << (53 - k) {
        return true;
    }
    if (-25..=-1).contains(&k) {
        return false;
    }
    let bound_may_be_short = |o: u64, k: i32| {
        if k < 0 {
            k >= -25
        } else {
            (k < 57 && o < 1 << (57 - k)) || o.is_multiple_of(5)
        }
    };
    if bound_may_be_short(2 * m + 1, e - 1) {
        return false;
    }
    if lower_tight {
        !bound_may_be_short(4 * m - 1, e - 2)
    } else {
        !bound_may_be_short(2 * m - 1, e - 1)
    }
}

/// PostgreSQL's `float8out` (or, for an `f32`, `float4out`) text of `f`, at the oracle's
/// `extra_float_digits = 1` (the shortest round trip).
pub(crate) fn render_float_pg(f: f64, is32: bool) -> String {
    if f.is_nan() {
        return "NaN".to_string();
    }
    if f.is_infinite() {
        return (if f < 0.0 { "-Infinity" } else { "Infinity" }).to_string();
    }
    if f == 0.0 {
        return (if f.is_sign_negative() { "-0" } else { "0" }).to_string();
    }
    let (neg, digits, exp) = float_shortest(f, is32);
    let fixed_limit = if is32 { 6 } else { 15 };
    let len = digits.len() as i32;
    let mut out = String::new();
    if neg {
        out.push('-');
    }
    if exp < -4 || exp >= fixed_limit {
        out.push_str(&digits[..1]);
        if len > 1 {
            out.push('.');
            out.push_str(&digits[1..]);
        }
        out.push_str(&format!(
            "e{}{:02}",
            if exp < 0 { '-' } else { '+' },
            exp.abs()
        ));
    } else if exp < 0 {
        out.push_str("0.");
        out.push_str(&"0".repeat((-exp - 1) as usize));
        out.push_str(&digits);
    } else if exp >= len - 1 {
        out.push_str(&digits);
        out.push_str(&"0".repeat((exp - len + 1) as usize));
    } else {
        out.push_str(&digits[..=exp as usize]);
        out.push('.');
        out.push_str(&digits[exp as usize + 1..]);
    }
    out
}

/// The `jsonb` number of a finite float: PostgreSQL's `numeric_in` over the [`render_float_pg`]
/// text, whose display scale is the count of digits after the point in fixed notation. `-0` is 0
/// (a numeric has no negative zero).
pub(crate) fn float_json_number(f: f64, is32: bool) -> Decimal {
    if f == 0.0 {
        return Decimal::zero(0);
    }
    let (neg, digits, exp) = float_shortest(f, is32);
    let shift = exp - digits.len() as i32 + 1;
    if shift >= 0 {
        Decimal::from_digits_scale(neg, &(digits + &"0".repeat(shift as usize)), 0)
    } else {
        Decimal::from_digits_scale(neg, &digits, (-shift) as u32)
    }
}

/// Render a bytea value as PostgreSQL's hex output form: a `\x` prefix followed by the
/// lowercase hex of each byte (two digits per byte). The empty byte string renders as the
/// bare prefix `\x`. The spelling must be byte-identical across cores (CLAUDE.md §8), so
/// the case (lowercase) and prefix are fixed here.
pub(crate) fn render_bytea_hex(bytes: &[u8]) -> String {
    let mut s = String::with_capacity(2 + bytes.len() * 2);
    s.push_str("\\x");
    push_hex(&mut s, bytes);
    s
}

/// Append each byte as two lowercase hex digits.
pub(crate) fn push_hex(out: &mut String, bytes: &[u8]) {
    const DIGITS: &[u8; 16] = b"0123456789abcdef";
    out.reserve(bytes.len() * 2);
    for &b in bytes {
        out.push(DIGITS[(b >> 4) as usize] as char);
        out.push(DIGITS[(b & 0x0f) as usize] as char);
    }
}

/// Decode a bytea literal from its hex input form (spec/design/types.md §13): a `\x`
/// prefix followed by hexadecimal digit pairs (case-insensitive), each pair one byte, with
/// whitespace allowed between pairs (`decode_hex_pairs`); `\x` alone is the empty byte string.
/// This is the inverse of `render_bytea_hex`, so a value round-trips. On malformed input returns
/// PostgreSQL's message; the caller raises it as a `22P02` (invalid_text_representation). The
/// executor's `decode_bytea_literal` routes here only a string that begins with `\x`; any other
/// string is the traditional escape input form, decoded by `decode(s, 'escape')`'s kernel instead.
pub fn parse_bytea_hex(s: &str) -> Result<Vec<u8>, String> {
    let bytes = s.as_bytes();
    if bytes.len() < 2 || bytes[0] != b'\\' || bytes[1] != b'x' {
        return Err("bytea hex input must begin with \\x".to_string());
    }
    decode_hex_pairs(&bytes[2..])
}

/// PostgreSQL's `hex_decode_safe` (encode.c), shared by bytea hex input and `decode(s, 'hex')`:
/// hexadecimal digit pairs (case-insensitive), each pair one byte. A space, tab, newline, or
/// carriage return is skipped *between* pairs only — inside a pair it is an invalid digit. The
/// scan is left to right, so the first failure wins: a non-hex byte is `invalid hexadecimal digit:
/// "<c>"` (the whole UTF-8 character starting there, as `pg_mblen_range` takes it), and a final
/// lone digit is `invalid hexadecimal data: odd number of digits`. Returns PostgreSQL's message;
/// each caller picks the SQLSTATE.
pub fn decode_hex_pairs(bytes: &[u8]) -> Result<Vec<u8>, String> {
    let mut out = Vec::with_capacity(bytes.len() / 2);
    let mut i = 0;
    while i < bytes.len() {
        if matches!(bytes[i], b' ' | b'\n' | b'\t' | b'\r') {
            i += 1;
            continue;
        }
        let hi = hex_val(bytes[i]).ok_or_else(|| invalid_hex_digit(bytes, i))?;
        i += 1;
        if i >= bytes.len() {
            return Err("invalid hexadecimal data: odd number of digits".to_string());
        }
        let lo = hex_val(bytes[i]).ok_or_else(|| invalid_hex_digit(bytes, i))?;
        i += 1;
        out.push((hi << 4) | lo);
    }
    Ok(out)
}

/// PostgreSQL's `invalid hexadecimal digit: "<c>"` message for the character starting at
/// `bytes[i]`: its UTF-8 sequence length by lead byte (`pg_utf_mblen`), clamped to the input's end
/// (`pg_mblen_range`).
fn invalid_hex_digit(bytes: &[u8], i: usize) -> String {
    let lead = bytes[i];
    let len = if lead & 0xe0 == 0xc0 {
        2
    } else if lead & 0xf0 == 0xe0 {
        3
    } else if lead & 0xf8 == 0xf0 {
        4
    } else {
        1
    };
    let end = (i + len).min(bytes.len());
    format!(
        "invalid hexadecimal digit: \"{}\"",
        String::from_utf8_lossy(&bytes[i..end])
    )
}

/// One hex digit's value (0–15), or None if `b` is not `[0-9a-fA-F]`.
fn hex_val(b: u8) -> Option<u8> {
    match b {
        b'0'..=b'9' => Some(b - b'0'),
        b'a'..=b'f' => Some(b - b'a' + 10),
        b'A'..=b'F' => Some(b - b'A' + 10),
        _ => None,
    }
}

/// Render a UUID as its canonical RFC 4122 text form: 32 **lowercase** hex digits in the
/// 8-4-4-4-12 grouping joined by hyphens (PostgreSQL `uuid_out`). The spelling must be
/// byte-identical across cores (CLAUDE.md §8), so the case and grouping are fixed here.
pub fn render_uuid(u: &[u8; 16]) -> String {
    let mut s = String::with_capacity(36);
    for (i, b) in u.iter().enumerate() {
        if matches!(i, 4 | 6 | 8 | 10) {
            s.push('-');
        }
        push_hex(&mut s, std::slice::from_ref(b));
    }
    s
}

/// Decode a UUID from its textual form, replicating PostgreSQL's `uuid_in` (spec/design/types.md
/// §14): an optional surrounding `{ }`, then 16 bytes as two hex digits each (case-insensitive),
/// with an optional hyphen consumed only after a whole pair of bytes (odd byte index, never the
/// last) — so the canonical 8-4-4-4-12 form, a hyphen-less 32-hex run, and the every-4-digit
/// grouping all parse, while a hyphen at any other position is rejected (PG's exact algorithm,
/// not a looser strip-all). On malformed input returns the reason string; the caller raises a
/// `22P02`. Inverse of `render_uuid` for the canonical form, so a value round-trips. Used when a
/// single-quoted literal adapts to a uuid context (the executor), never at parse time.
pub fn parse_uuid(s: &str) -> Result<[u8; 16], &'static str> {
    let b = s.as_bytes();
    let mut pos = 0usize;
    let braces = b.first() == Some(&b'{');
    if braces {
        pos += 1;
    }
    let mut out = [0u8; 16];
    for i in 0..16 {
        if pos + 1 >= b.len() {
            return Err("invalid uuid: too few hexadecimal digits");
        }
        let hi = hex_val(b[pos]).ok_or("invalid hexadecimal digit in uuid")?;
        let lo = hex_val(b[pos + 1]).ok_or("invalid hexadecimal digit in uuid")?;
        out[i] = (hi << 4) | lo;
        pos += 2;
        // A hyphen is consumed only after a whole pair of bytes (odd byte index) and never
        // after the last byte — exactly PostgreSQL's `string_to_uuid` rule.
        if i % 2 == 1 && i < 15 && b.get(pos) == Some(&b'-') {
            pos += 1;
        }
    }
    if braces {
        if b.get(pos) != Some(&b'}') {
            return Err("invalid uuid: missing or misplaced closing brace");
        }
        pos += 1;
    }
    if pos != b.len() {
        return Err("invalid uuid: trailing characters after the 16 bytes");
    }
    Ok(out)
}

// --- boolean Value <-> ThreeValued bridges, and the Kleene connectives ----------
// A boolean Value carries the three-valued domain directly: TRUE = Bool(true),
// FALSE = Bool(false), UNKNOWN = Null. The comparison primitives (eq3/lt3/gt3) speak
// `ThreeValued`; `from3` lifts their result into a boolean Value, and `to3` projects
// a Value back so the AND/OR/NOT connectives can reuse `ThreeValued::or`.

/// Lift a three-valued result into a boolean Value (UNKNOWN → NULL).
pub fn from3(t: ThreeValued) -> Value {
    match t {
        ThreeValued::True => Value::Bool(true),
        ThreeValued::False => Value::Bool(false),
        ThreeValued::Unknown => Value::Null,
    }
}

/// Project a Value into the three-valued domain. A non-boolean Value (NULL, text, or
/// defensively an Int that the resolver should never route here) is UNKNOWN.
pub fn to3(v: &Value) -> ThreeValued {
    match v {
        Value::Bool(true) => ThreeValued::True,
        Value::Bool(false) => ThreeValued::False,
        _ => ThreeValued::Unknown,
    }
}

/// Kleene AND: FALSE dominates (`false AND unknown = false`); TRUE only when both are
/// TRUE; otherwise UNKNOWN (NULL). This is why AND is not plain NULL-propagation.
pub fn and3(a: &Value, b: &Value) -> Value {
    match (to3(a), to3(b)) {
        (ThreeValued::False, _) | (_, ThreeValued::False) => Value::Bool(false),
        (ThreeValued::True, ThreeValued::True) => Value::Bool(true),
        _ => Value::Null,
    }
}

/// Kleene OR: TRUE dominates (`true OR unknown = true`); built on `ThreeValued::or`.
pub fn or3(a: &Value, b: &Value) -> Value {
    from3(to3(a).or(to3(b)))
}

/// Kleene NOT: genuine propagation — `NOT NULL = NULL`.
pub fn not3(a: &Value) -> Value {
    match to3(a) {
        ThreeValued::True => Value::Bool(false),
        ThreeValued::False => Value::Bool(true),
        ThreeValued::Unknown => Value::Null,
    }
}
