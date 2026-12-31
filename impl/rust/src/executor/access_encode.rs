//! Access-path filter analysis and key/index encoding (mirrors impl/go access_path.go + the index/key
//! encoders in dml.go/store_encode.go): the ScanBound/FkProbe/ScanSource impls, the WHERE-filter bound
//! detection (detect_scan_bound/detect_pk_bound/inventory_scan_candidates, order_satisfied_by_*),
//! the secondary-index entry encoders (index_entry_key/gist_entries/gin_entries), and the order-preserving
//! key encoders (encode_key_value/encode_typed_key/encode_array_key, encode_bound_key).

use super::*;
use crate::layout_gen::LayoutClass;

impl ScanBound {
    /// Whether this bound needs the general eager materialize path (`materialize_rel` / the DML
    /// scan) rather than a single-contiguous-range fast path (streaming scan, columnar project,
    /// vectorized aggregate, streaming sort, join top-N). True for a second-tree gather
    /// (index / GIN / GiST) and for a canonical interval set (`PkSet` / `IndexSet`); false for a plain PK contiguous bound (which every fast
    /// path handles via a single `build_key_bound`). Every single-table fast-path gate consults
    /// this so interval-set bounds are interpreted in exactly ONE place (`materialize_rel`), never
    /// silently dropped to a full scan by a fast path that only understands `Pk`.
    pub(crate) fn needs_eager_scan(&self) -> bool {
        matches!(
            self,
            ScanBound::Index(_)
                | ScanBound::Gin(_)
                | ScanBound::Gist(_)
                | ScanBound::PkSet(_)
                | ScanBound::IndexSet(_)
        )
    }
}

/// The plan-time result for one eligible GiST index (spec/design/gist.md §5): one component per
/// index key column, in key order, each its operator strategy and column. A single-column index has
/// one component; a multi-column index is a candidate only when the WHERE constrains every key column
/// (gist.md §5.2), and its descent is the per-column conjunction. The inventory owns one plan per
/// eligible index; the selector chooses among them. Like [`GinBound`], the constant query operands
/// are NOT stored (re-found in `plan.filter` at exec time by `gist_query_operands`). No element type
/// is carried: the gather descends the resident R-tree (gist.md §4.1), whose bounds are already
/// decoded.
#[derive(Clone)]
pub(crate) struct GistBound {
    /// The index store's key — the exact index name (its resident R-tree lives under this key).
    pub(crate) name_key: String,
    /// One per index key column, in key order (never empty).
    pub(crate) comps: Vec<GistComp>,
    /// For a host sibling probe, the selected ON ordinal (None means WHERE).
    /// Several ONs can become available together after join reordering.
    pub(crate) host_on: Option<usize>,
}

/// The operand matched during both planning and query extraction. Expression
/// keys are table-local and match the filter's columns at the relation offset.
#[derive(Clone)]
pub(crate) enum GistKey {
    Column(usize),
    Expr(std::rc::Rc<RExpr>, usize),
}

impl GistKey {
    pub(crate) fn matches(&self, operand: &RExpr) -> bool {
        match self {
            Self::Column(col) => KeyMatch::Column(*col),
            Self::Expr(expr, offset) => KeyMatch::Expr(expr, *offset),
        }
        .matches(operand)
    }
}

/// One key's part of a [`GistBound`].
#[derive(Clone)]
pub(crate) struct GistComp {
    pub(crate) strategy: crate::gist::GistStrategy,
    pub(crate) key: GistKey,
    /// `Some(scalar)` for the scalar `=` opclass (GX2): the column's scalar type, so `gist_bound_rows`
    /// can encode the equality constant to its order-preserving key bytes. `None` for `range_ops`,
    /// whose `&&`/`@>` query is a range constant the resident R-tree compares directly.
    pub(crate) scalar_type: Option<ScalarType>,
    /// The column's host key use when its class follows its typmod (layout-classes.md §13.7 7i
    /// item 6): an equality constant its class cannot hold matches nothing.
    pub(crate) host_key: Option<HostKeyUse>,
    /// The selected host opclass. Recover the probe from the live filter on each execution.
    pub(crate) host: Option<std::sync::Arc<crate::host_type::HostGistEntry>>,
}

impl GistBound {
    /// The structural access class (estimator.md §7): the AND of each component's class — scalar `=`
    /// is `equality`, a range strategy `matching`.
    pub(crate) fn structural_selectivity(&self) -> crate::estimator::Selectivity {
        let mut out: Option<crate::estimator::Selectivity> = None;
        for c in &self.comps {
            let class = crate::estimator::selectivity_class(
                if c.strategy == crate::gist::GistStrategy::Equal {
                    crate::estimator_constants::ACCESS_GIST_EQUAL
                } else {
                    crate::estimator_constants::ACCESS_GIST_RANGE
                },
            );
            out = Some(match out {
                None => class,
                Some(prev) => prev.and(class),
            });
        }
        out.expect("a GiST bound has at least one component")
    }
}

/// Which array operator a GIN bound accelerates (spec/design/gin.md §6): `@>` (contains, mode
/// ALL → posting-list intersection), `&&` (overlaps, mode ANY → posting-list union), or
/// `= ANY` (membership — `c = ANY(col)`, the single-term `@>` reduction: one scalar term, mode
/// ALL → its lone posting list).
#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum GinStrategy {
    Contains,
    /// `col <@ Q` (or `Q @> col`) — contained by: `Q`'s distinct non-NULL element terms plus the
    /// empty item, mode ANY; the residual `<@` makes the superset exact (gin.md §2).
    ContainedBy,
    Overlaps,
    /// `c = ANY(col)` — `c` is a constant SCALAR (not an array); its single term is gathered like
    /// a one-element `@>`. The query operand recovered by `gin_match` is the scalar `c`.
    Member,
    /// `col = Q` — exact array equality. The query operand is the constant array `Q`; its distinct
    /// non-NULL elements gather the SAME candidate superset as `@> Q` (equal arrays have identical
    /// element multisets, so `col = Q` ⟹ `col @> Q`), and the residual `=` filter makes it exact.
    /// Unlike `Contains`, a NULL ELEMENT of `Q` does not empty the bound; and a `Q` with no non-NULL
    /// element (`'{}'`/all-NULL) falls back to the full scan, not a provably-empty bound (gin.md §6).
    Equal,
    /// `jsonb_ops` `col @> Q` (or `Q <@ col`): `Q`'s index terms, mode ALL; a term-less `Q` falls
    /// back to the full scan (gin.md §2.1).
    JsonContains,
    /// `jsonb_ops` `col ? k`: the single key term of `k`.
    JsonHasKey,
    /// `jsonb_ops` `col ?| K`: the key terms of `K`'s non-NULL elements, mode ANY.
    JsonHasAnyKey,
    /// `jsonb_ops` `col ?& K`: the key terms of `K`'s non-NULL elements, mode ALL; none falls back
    /// to the full scan.
    JsonHasAllKeys,
    /// `jsonb_ops` `col @? P`: the AND/OR term tree PostgreSQL extracts from the jsonpath's equality
    /// filters (gin.md §2.2); nothing extractable falls back to the full scan.
    JsonPathExists,
    /// `jsonb_ops` `col @@ P`: the term tree of the jsonpath predicate (gin.md §2.2).
    JsonPathMatch,
    /// A host GIN opclass's i-th operator, `col SYM q` (builtin-registration.md §7 step 7e): its
    /// query terms and their mode are the opclass's `extract_query` for that operator's symbol.
    Host(usize),
}

impl GinStrategy {
    /// Whether the posting lists combine by union (mode ANY) rather than intersection (mode ALL).
    pub(crate) fn is_any(self) -> bool {
        matches!(
            self,
            GinStrategy::Overlaps | GinStrategy::ContainedBy | GinStrategy::JsonHasAnyKey
        )
    }

    /// The estimator's access-method class for this strategy (spec/cost/estimator.toml).
    pub(crate) fn access_method(self) -> &'static str {
        use crate::estimator_constants::*;
        match self {
            GinStrategy::Contains => ACCESS_GIN_CONTAINS,
            GinStrategy::ContainedBy => ACCESS_GIN_CONTAINED,
            GinStrategy::Overlaps => ACCESS_GIN_OVERLAPS,
            GinStrategy::Member => ACCESS_GIN_MEMBER,
            GinStrategy::Equal => ACCESS_GIN_EQUAL,
            GinStrategy::JsonContains => ACCESS_GIN_JSONB_CONTAINS,
            GinStrategy::JsonHasKey => ACCESS_GIN_JSONB_EXISTS,
            GinStrategy::JsonHasAnyKey => ACCESS_GIN_JSONB_EXISTS_ANY,
            GinStrategy::JsonHasAllKeys => ACCESS_GIN_JSONB_EXISTS_ALL,
            GinStrategy::JsonPathExists => ACCESS_GIN_JSONB_PATH_EXISTS,
            GinStrategy::JsonPathMatch => ACCESS_GIN_JSONB_PATH_MATCH,
            // No term statistics: the access class prices a host opclass's operator (§7 step 7e).
            GinStrategy::Host(_) => ACCESS_GIN_EQUAL,
        }
    }
}

/// A GIN index's operator class, implied by its column's type (gin.md §2): `array_ops` over an array
/// of an admitted element (whose key encoding is each term — the term functions take the column's
/// resolved [`ColType`] for it), or `jsonb_ops` over a `jsonb` column (§2.1).
#[derive(Clone, PartialEq, Eq)]
pub(crate) enum GinOpclass {
    Array,
    Jsonb,
    /// A host type's own GIN opclass (builtin-registration.md §7 step 7e), whose terms are its
    /// routines' bytes, each framed by [`gin_host_terms`].
    Host(std::sync::Arc<crate::host_type::HostGinEntry>),
}

impl GinOpclass {
    /// The operator class for a GIN-indexed column of type `ty`, or `None` when it has none.
    pub(crate) fn for_type(ty: &Type) -> Option<GinOpclass> {
        if ty.is_jsonb() {
            return Some(GinOpclass::Jsonb);
        }
        if let Type::Host(h) = ty {
            return h
                .entry
                .as_ref()
                .filter(|e| e.unavailable.is_none())
                .and_then(|e| e.gin.clone())
                .map(GinOpclass::Host);
        }
        ty.array_element().map(|_| GinOpclass::Array)
    }
}

/// Frame a host GIN opclass's terms (builtin-registration.md §7 step 7e): each its first
/// [`GIN_MAX_TERM_BYTES`](crate::encoding::GIN_MAX_TERM_BYTES) bytes under the terminated escape
/// (encoding.md §2.6), so a term is self-delimiting before the storage key; deduplicated and in
/// ascending byte order. A cut term may stand for several (the recheck decides).
pub(crate) fn gin_host_terms(raw: Vec<Vec<u8>>) -> Vec<Vec<u8>> {
    const MAX: usize = crate::encoding::GIN_MAX_TERM_BYTES;
    let mut terms: Vec<Vec<u8>> = raw
        .iter()
        .map(|t| crate::encoding::encode_terminated(&t[..t.len().min(MAX)]))
        .collect();
    terms.sort_unstable();
    terms.dedup();
    terms
}

/// The bytes a host opclass's routines see for a non-NULL value of host column type `ty`: a bytes
/// class's stored body, an integer or bool class's key bytes (builtin-registration.md §7 steps
/// 7c, 7e).
pub(crate) fn host_opclass_body(ty: &Type, v: &Value) -> Vec<u8> {
    let Type::Host(h) = ty else {
        unreachable!("a host opclass column is of a host type")
    };
    if matches!(
        h.layout.class(),
        crate::layout_gen::LayoutClass::Bytes | crate::layout_gen::LayoutClass::Varbytes
    ) {
        return v
            .host_body()
            .expect("a host opclass column holds a host value or NULL")
            .to_vec();
    }
    encode_key_value(ty.scalar(), v, None)
        .expect("an integer or bool key is infallible (no collation)")
}

/// The plan-time result for one eligible GIN index (spec/design/gin.md §6): its operator class (for
/// the term bytes), operator strategy, and column's global scope index.
/// The inventory owns one plan per eligible index; the selector chooses among them. The constant
/// query `Q` is NOT stored (`RExpr` is not `Clone`); it is re-found in `plan.filter` at exec time by
/// `gin_match` and evaluated there.
#[derive(Clone)]
pub(crate) struct GinBound {
    /// The index store's key — the exact index name.
    pub(crate) name_key: String,
    /// The operator class, which produces each term's bytes.
    pub(crate) opclass: GinOpclass,
    pub(crate) strategy: GinStrategy,
    /// The GIN-indexed column's global scope index (`rel.offset + ci`).
    pub(crate) col_global: usize,
    /// A disjunctive bound (gin.md §6.3): every arm of an `OR` conjunct (an `IN` list desugars to
    /// one), in source order, each with the strategy, index and key column that serve it. Empty for
    /// the ordinary single-conjunct bound; non-empty, `strategy` is the first arm's. A single-column
    /// disjunction's arms all name this bound's index and column; a multi-arm bound's
    /// (`query.gin_bitmap_or`) use several, and `name_key` is then their distinct names joined.
    pub(crate) or_arms: Vec<GinArm>,
    /// A combined multi-column bound (gin.md §4.4, `query.gin_multi_column_and`): every key column
    /// of the index, in key order, with an accelerable conjunct — two or more — each with its
    /// strategy. Empty otherwise; non-empty, `strategy`, `col_global` and `tag` are the first's.
    pub(crate) and_cols: Vec<GinArm>,
    /// The column tag of a multi-column GIN index (gin.md §4.4): the key position of the bound's
    /// column, prefixed to every query term. `None` for a single-column index, whose entries carry
    /// no tag.
    pub(crate) tag: Option<u8>,
}

/// One arm of a disjunctive GIN bound (gin.md §6.3): its strategy and the (index, key column) that
/// serves it.
#[derive(Clone)]
pub(crate) struct GinArm {
    pub(crate) strategy: GinStrategy,
    /// The serving index store's key — the exact index name.
    pub(crate) name_key: String,
    pub(crate) opclass: GinOpclass,
    /// The arm's GIN-indexed column's global scope index.
    pub(crate) col_global: usize,
    /// The column tag of the arm's key column in a multi-column index (gin.md §4.4).
    pub(crate) tag: Option<u8>,
}

impl GinBound {
    /// The distinct indexes the bound reads, in first-arm order (gin.md §6.3): its own index for a
    /// single-conjunct or single-column bound.
    pub(crate) fn index_names(&self) -> Vec<&str> {
        if self.or_arms.is_empty() {
            return vec![self.name_key.as_str()];
        }
        let mut names: Vec<&str> = Vec::new();
        for arm in &self.or_arms {
            if !names.contains(&arm.name_key.as_str()) {
                names.push(arm.name_key.as_str());
            }
        }
        names
    }

    /// The bound's structural access selectivity (estimator.md §7): its strategy's access-method
    /// class, or for a disjunctive bound the OR fold of every arm's class in source order.
    pub(crate) fn structural_selectivity(&self) -> crate::estimator::Selectivity {
        use crate::estimator::{or_selectivities, selectivity_class};
        if !self.and_cols.is_empty() {
            return self.and_cols.iter().skip(1).fold(
                selectivity_class(self.and_cols[0].strategy.access_method()),
                |acc, col| acc.and(selectivity_class(col.strategy.access_method())),
            );
        }
        if self.or_arms.is_empty() {
            return selectivity_class(self.strategy.access_method());
        }
        or_selectivities(
            self.or_arms
                .iter()
                .map(|arm| selectivity_class(arm.strategy.access_method()))
                .collect(),
        )
    }
}

/// One column of an index access predicate's equality prefix (indexes.md §5.1): the column's
/// storage type, its key collation (`Some(coll)` only for a `Full`-collated text column), and every
/// equality const-source bound to it. At exec time the sources must agree on one value (else the
/// bound is provably empty). A collated column encodes its probe via the UCA sort key
/// (encoding.md §2.12) to match the index's stored key form (collation.md §8).
#[derive(Clone)]
pub(crate) struct IndexEqCol {
    pub(crate) col_type: ScalarType,
    /// The column's host key use (layout-classes.md §13.7 7i item 6; [`host_key_use`]).
    pub(crate) host: Option<HostKeyUse>,
    pub(crate) coll: Option<std::sync::Arc<Collation>>,
    pub(crate) srcs: Vec<BoundSrc>,
    /// The key element's sort order (indexes.md §11): the probe slot is its §2.16 present slot.
    pub(crate) order: KeyOrder,
}

/// The optional trailing range of an index access predicate (indexes.md §5.1): a range on the key
/// column immediately after the equality prefix. A collated text column (`coll = Some`) encodes its
/// endpoints as the column collation's UCA sort key, the stored key form (encoding.md §2.12).
#[derive(Clone)]
pub(crate) struct IndexRange {
    pub(crate) col_type: ScalarType,
    pub(crate) host: Option<HostKeyUse>,
    pub(crate) coll: Option<std::sync::Arc<Collation>>,
    pub(crate) terms: Vec<BoundTerm>,
    /// The range element's sort order (indexes.md §11): a DESC element swaps the byte endpoints.
    pub(crate) order: KeyOrder,
}

/// How one index key component's nullable slot is skipped to recover an entry's storage-key suffix
/// (indexes.md §5.1, encoding.md §2.2): every key encoding is self-delimiting, either by a fixed
/// width or by its own terminator / structure.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) enum KeySlotKind {
    /// A fixed-width body (the integers, bool, uuid, date, timestamps, floats, interval's 16 bytes).
    Fixed(usize),
    /// `text-terminated-escape` / `bytea-terminated-escape` (encoding.md §2.4/§2.6).
    Terminated,
    /// `decimal-order-preserving` (encoding.md §2.5).
    Decimal,
    /// `text-collated-sortkey` (encoding.md §2.12).
    Collated,
    /// A container or enum element (range §2.11, array §2.14, composite §2.15, enum §2.17), skipped
    /// by its structure ([`key_body_len`]); the flag selects a collated text element's sort-key form.
    Typed(std::sync::Arc<(ColType, bool)>),
}

/// One index key component's slot form (indexes.md §5.1) under its sort order (indexes.md §11,
/// encoding.md §2.16): the order picks the slot's NULL tag, and a `DESC` slot's body is the one's
/// complement of the ASC body, which the skip reads through an XOR mask (inversion keeps every body
/// self-delimiting — the no-prefix property, spec/encoding/ordered.toml). The default order is the
/// plain §2.2 `ASC NULLS LAST` slot.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct KeySlot {
    pub(crate) kind: KeySlotKind,
    pub(crate) order: KeyOrder,
}

impl KeySlot {
    /// The `ASC NULLS LAST` slot of kind `kind`.
    pub(crate) fn asc(kind: KeySlotKind) -> KeySlot {
        KeySlot {
            kind,
            order: KeyOrder::ASC,
        }
    }

    /// The slot form of a scalar key component of type `ty`; `collated` selects the sort-key form
    /// of a non-`C` text key. `None` for a type with no key encoding.
    ///
    /// By layout class (layout-classes.md §3): a constant key width is an unframed fixed slot (the
    /// interval class's 16-byte span included); decimal has its own self-delimiting form; a
    /// varbytes type with an equality is terminated-escaped (a collatable one under a non-`C`
    /// collation takes its sort key). jsonb, and the varbytes types without an equality (json,
    /// jsonpath), have no B-tree key.
    pub(crate) fn for_scalar(ty: ScalarType, collated: bool) -> Option<KeySlot> {
        let w = ty.class_key_width();
        Some(KeySlot::asc(if w > 0 {
            KeySlotKind::Fixed(w)
        } else if ty.is_class(LayoutClass::Decimal) {
            KeySlotKind::Decimal
        } else if ty.is_class(LayoutClass::Varbytes) && ty.has_equality() {
            if collated && ty.is_text_like() {
                KeySlotKind::Collated
            } else {
                KeySlotKind::Terminated
            }
        } else {
            return None;
        }))
    }

    /// The slot form of a key element of resolved catalog type `ty` (a column's type, or an
    /// expression key's result type): a scalar's [`for_scalar`](KeySlot::for_scalar) form, else a
    /// container / enum element's structural form ([`KeySlotKind::Typed`], indexes.md §5.1).
    /// `collated` selects a non-`C` text key's sort-key form. `None` for a type with no key encoding.
    pub(crate) fn for_type(ty: &Type, collated: bool, catalog: &Engine) -> Option<KeySlot> {
        if let Some(s) = ty.builtin_scalar() {
            return KeySlot::for_scalar(s, collated);
        }
        if matches!(ty, Type::Record(_)) {
            return None;
        }
        let ct = catalog.read_snap().resolve_col_type(ty);
        Some(KeySlot::asc(KeySlotKind::Typed(std::sync::Arc::new((
            ct, collated,
        )))))
    }

    /// This slot under the key element's sort order `order`.
    pub(crate) fn with_order(self, order: KeyOrder) -> KeySlot {
        KeySlot { order, ..self }
    }

    /// The byte length of the nullable slot starting at `key[at]` (its tag included): `1` for the
    /// order's NULL tag, else `1` + the self-delimited body (inverted under `DESC`). `None` for a
    /// malformed (truncated) slot.
    pub(crate) fn slot_len(&self, key: &[u8], at: usize) -> Option<usize> {
        if *key.get(at)? == self.order.null_tag() {
            return Some(1);
        }
        // `m` un-inverts a DESC body byte (`b ^ m` is the ASC byte).
        let m: u8 = if self.order.desc { 0xFF } else { 0x00 };
        Some(1 + self.kind.body_len(key.get(at + 1..)?, m)?)
    }
}

impl KeySlotKind {
    /// The byte length of a key body of this kind at the start of `body`, each byte read as
    /// `b ^ m` (`m = 0xFF` for a DESC slot's inverted body). `None` for a malformed (truncated) body.
    pub(crate) fn body_len(&self, body: &[u8], m: u8) -> Option<usize> {
        Some(match self {
            KeySlotKind::Typed(form) => key_body_len(&form.0, form.1, body, m)?,
            KeySlotKind::Fixed(w) => {
                if body.len() < *w {
                    return None;
                }
                *w
            }
            KeySlotKind::Terminated => terminated_len(body, m)?,
            KeySlotKind::Decimal => match *body.first()? ^ m {
                0x04 => 1,
                // class ‖ 4-byte exponent ‖ pair bytes ‖ terminator (0x00; complemented 0xFF).
                class @ (0x03 | 0x05) => {
                    let term = if class == 0x05 { 0x00 } else { 0xFF };
                    let rest = body.get(5..)?;
                    5 + rest.iter().position(|&b| b ^ m == term)? + 1
                }
                _ => return None,
            },
            KeySlotKind::Collated => {
                // Three levels of 2-byte weights, each ended by a 0x0000 separator, then the
                // identical level: the original string's terminated `C` key.
                let mut i = 0;
                let mut seps = 0;
                while seps < 3 {
                    let w = body.get(i..i + 2)?;
                    i += 2;
                    if w[0] ^ m == 0 && w[1] ^ m == 0 {
                        seps += 1;
                    }
                }
                i + terminated_len(body.get(i..)?, m)?
            }
        })
    }
}

/// The byte length of the order-preserving key body of a value of resolved type `ct` at the start
/// of `body` (encoding.md §2, the container keys §2.11/§2.14/§2.15 included), each byte read as
/// `b ^ m` (`m = 0xFF` under `DESC`). `collated` selects a non-`C` text (or text-array element)
/// key's sort-key form. Every key body is self-delimiting, so an index entry splits into its key
/// slots and its storage-key suffix (the integrity check's uniqueness pass,
/// spec/design/integrity-check.md §3.4). `None` for a malformed body or a type with no key.
pub(crate) fn key_body_len(ct: &ColType, collated: bool, body: &[u8], m: u8) -> Option<usize> {
    match ct {
        ColType::Scalar(_) | ColType::FixedDecimal { .. } => {
            KeySlot::for_scalar(ct.scalar(), collated)?
                .kind
                .body_len(body, m)
        }
        // A host value keys as the built-in value of its class (host-types.md §8): a constant key
        // width unframed, a varbytes body as a bytea, a decimal class's as a decimal's.
        ColType::Host(e) => match e.layout.key_width() {
            0 => KeySlot::for_scalar(e.carrier(), false)?
                .kind
                .body_len(body, m),
            w => KeySlotKind::Fixed(w).body_len(body, m),
        },
        // `0x00` the empty range; else `0x01`, then each bound: an infinite marker (`0x00` lower,
        // `0x02` upper) or `0x01` ‖ the element key ‖ an inclusivity byte.
        ColType::Range(elem) => {
            if *body.first()? ^ m == 0x00 {
                return Some(1);
            }
            if *body.first()? ^ m != 0x01 {
                return None;
            }
            let mut at = 1;
            for infinite in [0x00, 0x02] {
                match *body.get(at)? ^ m {
                    t if t == infinite => at += 1,
                    0x01 => at += 1 + key_body_len(elem, false, body.get(at + 1..)?, m)? + 1,
                    _ => return None,
                }
            }
            Some(at)
        }
        // Per element `0x01` ‖ its key or `0x02` (NULL), then `0x00`, `ndim`, and per dimension a
        // 4-byte length and a 4-byte lower bound.
        ColType::Array(elem) => {
            let mut at = 0;
            loop {
                match *body.get(at)? ^ m {
                    0x01 => at += 1 + key_body_len(elem, collated, body.get(at + 1..)?, m)?,
                    0x02 => at += 1,
                    0x00 => {
                        let ndim = (*body.get(at + 1)? ^ m) as usize;
                        let end = at + 2 + ndim * 8;
                        return (body.len() >= end).then_some(end);
                    }
                    _ => return None,
                }
            }
        }
        // `enum-sortkey-terminated` (encoding.md §2.17): the sort key ends at its only `0x00`.
        ColType::Enum(_) => Some(body.iter().position(|&b| b ^ m == 0x00)? + 1),
        // Per field a §2.2 slot: `0x00` ‖ the field's key, or `0x01` (NULL).
        ColType::Composite { fields, .. } => {
            let mut at = 0;
            for f in fields {
                match *body.get(at)? ^ m {
                    0x00 => at += 1 + key_body_len(&f.ty, false, body.get(at + 1..)?, m)?,
                    0x01 => at += 1,
                    _ => return None,
                }
            }
            Some(at)
        }
    }
}

/// The length of a `*-terminated-escape` body (`0x00 0xFF` an escaped NUL, `0x00 0x01` the end),
/// each byte read as `b ^ m` (`m = 0xFF` for a DESC slot's inverted body).
fn terminated_len(body: &[u8], m: u8) -> Option<usize> {
    let mut i = 0;
    loop {
        if *body.get(i)? ^ m == 0x00 {
            match *body.get(i + 1)? ^ m {
                0x01 => return Some(i + 2),
                _ => i += 2,
            }
        } else {
            i += 1;
        }
    }
}

/// Skip `slots` past `prefix_len` in an index entry key and return the storage-key suffix after
/// them (indexes.md §3). A corrupt entry shorter than its components yields an empty storage key,
/// which names no row.
pub(crate) fn index_entry_row_key<'a>(
    key: &'a [u8],
    prefix_len: usize,
    slots: &[KeySlot],
) -> &'a [u8] {
    let mut at = prefix_len;
    for slot in slots {
        match slot.slot_len(key, at) {
            Some(n) => at += n,
            None => return &[],
        }
    }
    key.get(at..).unwrap_or(&[])
}

/// The plan-time result for one eligible ordered index (indexes.md §5.1): a maximal EQUALITY PREFIX
/// on the leading key columns (`eq_cols`) plus an OPTIONAL RANGE on the next column (`range`). The
/// inventory owns one plan per eligible index; the selector chooses among them. At exec time
/// `build_index_bound` turns these into a concrete index-key range: the equality prefix bytes
/// P = concatenated present slots, then the range (if any) intersected relative to P.
/// `suffix` holds the slot forms of the index key elements AFTER the equality prefix
/// (`keys[eq..]`) — the range element (if any) plus every trailing element — each skipped by its
/// self-delimiting encoding so an admitted entry's row-key suffix is recovered past P. An empty
/// `eq_cols` with no `range` is a FULL partial-index scan (indexes.md §9.2).
#[derive(Clone)]
pub(crate) struct IndexBound {
    pub(crate) count_only: bool,
    pub(crate) fold_column: Option<usize>,
    pub(crate) endpoint: Option<Box<IndexEndpoint>>,
    /// The index store's key — the exact index name.
    pub(crate) name_key: String,
    pub(crate) eq_cols: Vec<IndexEqCol>,
    pub(crate) range: Option<IndexRange>,
    pub(crate) suffix: Vec<KeySlot>,
}

/// A borrowed column operand shared by resident joins and existence probes.
/// A present empty byte string is a key. A NULL never seeks.
#[derive(Clone, Copy)]
pub(super) enum ColumnKey<'a> {
    Null,
    Word(i64),
    Body(&'a [u8]),
}

impl ColumnKey<'_> {
    pub(super) fn supports(ty: ScalarType) -> bool {
        ty.is_integer() || ty.is_text() || ty.is_varbytes_carrier()
    }

    pub(super) fn encode_into(self, ty: ScalarType, out: &mut Vec<u8>) -> Option<()> {
        out.clear();
        match self {
            Self::Word(x) if ty.is_integer() && ty.in_range(x) => {
                crate::encoding::append_int(out, ty, x)
            }
            Self::Body(bytes) if ty.is_text() || ty.is_varbytes_carrier() => {
                crate::encoding::append_terminated(out, bytes)
            }
            _ => return None,
        }
        Some(())
    }
}

impl IndexEqCol {
    /// Same single-component prefix as build_index_bound, without a tuple.
    pub(super) fn column_prefix(&self, key: ColumnKey<'_>) -> Option<KeyBound> {
        let mut bound = KeyBound::default();
        self.column_prefix_into(key, &mut Vec::new(), &mut bound)?;
        Some(bound)
    }

    pub(super) fn column_prefix_into(
        &self,
        key: ColumnKey<'_>,
        scratch: &mut Vec<u8>,
        bound: &mut KeyBound,
    ) -> Option<usize> {
        key.encode_into(self.col_type, scratch)?;
        let prefix = bound.lo.get_or_insert_default();
        prefix.clear();
        self.order.push_present(prefix, scratch);
        bound.lo_inc = true;
        bound.hi_inc = false;
        prefix_successor_into(prefix, &mut bound.hi);
        Some(prefix.len())
    }
}

impl IndexBound {
    /// Locate a fixed-width storage key without traversing variable slots.
    pub(super) fn gather_key<'a>(&self, entry: &'a [u8], prefix: usize, width: usize) -> &'a [u8] {
        if width > 0 && entry.len() >= prefix + self.suffix.len() + width {
            &entry[entry.len() - width..]
        } else {
            index_entry_row_key(entry, prefix, &self.suffix)
        }
    }
}

/// The outcome of encoding a const-source into the PK key space.
pub(crate) enum BoundKey {
    /// A NULL const — the comparison is 3VL-unknown, so the range is provably empty.
    Null,
    /// An integer value outside the PK type's range — no key can equal it, so drop this half-bound.
    OutOfRange,
    Key(Vec<u8>),
}

// Rebuild from WHERE. Distinct plain keys ensure no conjunct can be
// counted twice, so equality of the term counts excludes any residual.
pub(crate) fn exact_aggregate_bound(
    plan: &SelectPlan,
    rel: &ScopeRel,
    name: &str,
    catalog: &Engine,
) -> Option<IndexBound> {
    if !plan.is_agg
        || plan.has_window
        || plan.distinct
        || plan.distinct_on != 0
        || !plan.group_keys.is_empty()
        || plan.group_sets.len() != 1
        || !plan.grouping_specs.is_empty()
        || plan.agg_specs.is_empty()
        || plan
            .agg_specs
            .iter()
            .any(|a| a.distinct || a.filter.is_some() || a.order.is_some())
    {
        return None;
    }
    let mut fold_column = None;
    for spec in &plan.agg_specs {
        if spec.plan == AggPlan::CountStar {
            continue;
        }
        let RExpr::Column(c) = spec.operand.as_ref()? else {
            return None;
        };
        if fold_column.is_some_and(|col| col != *c)
            || !matches!(
                spec.plan,
                AggPlan::Min
                    | AggPlan::Max
                    | AggPlan::Count
                    | AggPlan::SumInt
                    | AggPlan::SumDecimal
            )
            || !rel.table.columns.get(*c)?.ty.is_integer()
        {
            return None;
        }
        fold_column = Some(*c);
    }
    let filter = plan.filter.get()?;
    let index = rel
        .table
        .indexes
        .iter()
        .find(|idx| idx.name.as_str() == name && idx.predicate.is_none())?;
    let cols = index.column_ordinals()?;
    let mut bound = build_index_access_predicate(filter, rel, index, None, catalog)?;
    let n = bound.eq_cols.len() + usize::from(bound.range.is_some());
    let mut seen = std::collections::HashSet::new();
    for &c in &cols[..n] {
        let key = &rel.table.columns[c];
        let text = fold_column.is_some() && key.ty.is_text() && key.collation.is_none();
        if !seen.insert(c) || !(key.ty.is_integer() || text) {
            return None;
        }
    }
    let terms = bound.eq_cols.iter().map(|e| e.srcs.len()).sum::<usize>()
        + bound.range.as_ref().map_or(0, |r| r.terms.len());
    if terms != flatten_conjuncts(filter).len() {
        return None;
    }
    bound.count_only = fold_column.is_none();
    bound.fold_column = fold_column;
    Some(bound)
}

pub(crate) fn exact_endpoints(b: &IndexBound, params: &[Value], outer: &[&[Value]]) -> bool {
    b.range.as_ref().is_none_or(|r| {
        r.terms.iter().all(|t| {
            !matches!(
                term_probe_key(r.col_type, None, t.op, &t.src, params, outer, None, &[]).0,
                BoundKey::OutOfRange
            )
        })
    })
}

#[derive(Clone)]
pub(crate) struct IndexEndpoint {
    pub(crate) reverse: bool,
    // All the endpoint slots are present. Exclude the storage key suffix.
    pub(crate) width: usize,
    pub(crate) cover: IntegerCover,
}

#[derive(Clone)]
pub(crate) struct IntegerCover(Vec<(usize, ScalarType, Option<KeyOrder>)>);
impl IntegerCover {
    pub(crate) fn new(table: &Table, name: &str, mask: &[bool]) -> Option<Self> {
        if mask.len() != table.columns.len() || table.pk.is_empty() {
            return None;
        }
        let index = table.indexes.iter().find(|i| i.name.as_str() == name)?;
        let cols = index.column_ordinals()?;
        let mut covered = vec![false; mask.len()];
        let mut parts = Vec::new();
        for (i, &c) in cols.iter().chain(&table.pk).enumerate() {
            let Type::Scalar(ty) = table.columns[c].ty else {
                return None;
            };
            if !ty.is_integer() {
                return None;
            }
            covered[c] = true;
            parts.push((c, ty, (i < cols.len()).then(|| index.key_order(i))));
        }
        mask.iter()
            .zip(covered)
            .all(|(&want, have)| !want || have)
            .then_some(Self(parts))
    }
    pub(crate) fn decode(&self, mut key: &[u8], touched: &[bool], row: &mut Row) -> Option<()> {
        row.resize(touched.len(), Value::Null);
        for &(col, ty, order) in &self.0 {
            if let Some(order) = order {
                let (tag, rest) = key.split_first()?;
                key = rest;
                if *tag == order.null_tag() {
                    row[col] = Value::Null;
                    continue;
                }
                if *tag != order.present_tag() {
                    return None;
                }
            }
            let (body, rest) = key.split_at_checked(ty.width_bytes())?;
            key = rest;
            if touched[col] {
                let n = crate::encoding::decode_int(ty, body);
                row[col] = Value::Int(if order.is_some_and(|o| o.desc) { !n } else { n });
            }
        }
        key.is_empty().then_some(())
    }

    /// Equality and range slots are present by construction. Prefer the
    /// fixed-width PK copy when the index repeats a primary key column.
    pub(super) fn operand(&self, col: usize, present: usize) -> CoveredInteger<'_> {
        let pk = self.0.partition_point(|part| part.2.is_some());
        let i = self
            .0
            .iter()
            .rposition(|part| part.0 == col)
            .expect("covered operand");
        let bytes = |range: std::ops::Range<usize>| {
            self.0[range]
                .iter()
                .map(|p| p.1.width_bytes())
                .sum::<usize>()
        };
        let position = if i >= pk {
            IntegerPosition::FromEnd(bytes(i..self.0.len()))
        } else if i < present {
            IntegerPosition::Fixed(bytes(0..i) + i + 1)
        } else {
            IntegerPosition::Nullable(i - present)
        };
        CoveredInteger {
            position,
            width: self.0[i].1.width_bytes(),
            desc: self.0[i].2.is_some_and(|o| o.desc),
            fixed: bytes(0..present) + present,
            nullable: &self.0[present..pk],
            pk_width: bytes(pk..self.0.len()),
        }
    }
}

enum IntegerPosition {
    Fixed(usize),
    Nullable(usize),
    FromEnd(usize),
}

pub(super) struct CoveredInteger<'a> {
    position: IntegerPosition,
    width: usize,
    desc: bool,
    fixed: usize,
    nullable: &'a [(usize, ScalarType, Option<KeyOrder>)],
    pk_width: usize,
}

impl CoveredInteger<'_> {
    /// Check the remaining tags and entry length even for a fixed
    /// target. A NULL takes only its tag, so later offsets can vary.
    #[inline]
    pub(super) fn read(&self, (head, tail): (&[u8], &[u8])) -> Result<Option<i64>> {
        let invalid = || crate::error::EngineError::data_corrupted("invalid covering index entry");
        let mut offset = self.fixed;
        let mut selected = None;
        for (i, &(_, ty, order)) in self.nullable.iter().enumerate() {
            let order = order.expect("ordered index slot");
            let tag = if offset < head.len() {
                head[offset]
            } else {
                *tail.get(offset - head.len()).ok_or_else(invalid)?
            };
            offset += 1;
            if tag == order.present_tag() {
                if matches!(self.position, IntegerPosition::Nullable(n) if n == i) {
                    selected = Some(offset);
                }
                offset += ty.width_bytes();
            } else if tag != order.null_tag() {
                return Err(invalid());
            }
        }
        let len = head.len() + tail.len();
        if offset + self.pk_width != len {
            return Err(invalid());
        }
        let at = match self.position {
            IntegerPosition::Fixed(at) => at,
            IntegerPosition::FromEnd(bytes) => len - bytes,
            IntegerPosition::Nullable(_) => match selected {
                Some(at) => at,
                None => return Ok(None),
            },
        };
        // A split body consumes at most seven bytes from either side.
        // Combine just those bytes and undo the key's sign bias.
        let end = at + self.width;
        let word = if at >= head.len() {
            Self::word(&tail[at - head.len()..end - head.len()])
        } else if end <= head.len() {
            Self::word(&head[at..end])
        } else {
            let n = end - head.len();
            (crate::format::be_uint(&head[at..]) << (n * 8)) | crate::format::be_uint(&tail[..n])
        };
        let shift = 64 - self.width * 8;
        let value = (((word << shift) as i64) ^ i64::MIN) >> shift;
        Ok(Some(if self.desc { !value } else { value }))
    }

    #[inline]
    fn word(bytes: &[u8]) -> u64 {
        match bytes.len() {
            2 => u64::from(u16::from_be_bytes(bytes.try_into().unwrap())),
            4 => u64::from(u32::from_be_bytes(bytes.try_into().unwrap())),
            8 => u64::from_be_bytes(bytes.try_into().unwrap()),
            _ => unreachable!("integer width"),
        }
    }
}

/// The single equality must be the entire predicate. A residual could
/// reject the winning entry and require a longer walk (indexes.md §11).
pub(crate) fn extremum_bound(
    plan: &SelectPlan,
    rel: &ScopeRel,
    catalog: &Engine,
) -> Option<IndexBound> {
    let [a] = plan.agg_specs.as_slice() else {
        return None;
    };
    let Some(RExpr::Column(col)) = &a.operand else {
        return None;
    };
    if !plan.is_agg
        || !plan.group_keys.is_empty()
        || plan.group_sets.len() != 1
        || !matches!(a.plan, AggPlan::Min | AggPlan::Max)
        || a.distinct
        || a.filter.is_some()
        || a.order.is_some()
    {
        return None;
    }
    let filter = plan.filter.get();
    if !matches!(filter, None | Some(RExpr::Compare { op: CmpOp::Eq, .. })) {
        return None;
    }
    rel.table.indexes.iter().filter_map(|idx| {
        if idx.kind != IndexKind::Btree || idx.predicate.is_some() {
            return None;
        }
        let cols = idx.column_ordinals()?;
        let last = *cols.last()?;
        if last + rel.offset != *col {
            return None;
        }
        let Type::Scalar(ty) = &rel.table.columns[last].ty else {
            return None;
        };
        if !ty.is_integer() {
            return None;
        }
        let order = idx.key_order(cols.len() - 1);
        let mut bound = match (filter, cols.as_slice()) {
            (None, [_]) => IndexBound {
                name_key: idx.name.to_string(),
                eq_cols: vec![],
                range: None,
                suffix: vec![KeySlot::for_scalar(*ty, false)?.with_order(order)],
                count_only:false, fold_column: None, endpoint: None,
            },
            (Some(f), [first, _]) if matches!(&rel.table.columns[*first].ty, Type::Scalar(t) if t.is_integer()) => {
                let b = build_index_access_predicate(f, rel, idx, None, catalog)?;
                if b.eq_cols.len() != 1 || b.range.is_some() {
                    return None;
                }
                b
            }
            _ => return None,
        };
        let mut parts = Vec::with_capacity(cols.len());
        let mut width = 0;
        for (i,&c) in cols.iter().enumerate() {
            let Type::Scalar(t) = rel.table.columns[c].ty else {return None};
            parts.push((c,t,Some(idx.key_order(i))));
            width += 1+t.width_bytes();
        }
        bound.endpoint = Some(Box::new(IndexEndpoint {
            reverse: (a.plan == AggPlan::Max) != order.desc,
            width,
            cover: IntegerCover(parts),
        }));
        Some(bound)
    }).min_by(|a, b| a.name_key.cmp(&b.name_key))
}

/// Construct an index access predicate for `idx` over `rel` (indexes.md §5.1): a maximal EQUALITY
/// PREFIX on the leading key columns plus an OPTIONAL RANGE on the next column. It walks the index's
/// key columns in key order against the WHERE AND-chain, consuming a column with an agreed equality
/// conjunct into the prefix and stopping at the first column that has no equality (taking its range
/// conjuncts, if any, as the trailing range). Returns `None` for a non-B-tree index, a `Skewed`
/// collated bound column (whose stored keys are at the file's pinned version — collation.md §12), no
/// bound at all, or an ineligible suffix (an element after the equality prefix with no key slot
/// rule — every keyable scalar, container and enum element has one, indexes.md §5.1). `sibling_cutoff` opens the
/// index-nested-loop door (`Some(cut)` admits a bare sibling `Column(g)` with `g < cut` as a bound
/// source, resolved per outer row); `None` is the ordinary once-materialized bound.
pub(crate) fn build_index_access_predicate(
    filter: &RExpr,
    rel: &ScopeRel,
    idx: &IndexDef,
    sibling_columns: Option<&[(usize, usize)]>,
    catalog: &Engine,
) -> Option<IndexBound> {
    if idx.kind != IndexKind::Btree {
        return None;
    }
    // Resolve the index's key elements (column ordinals + resolved expression keys). A resolution
    // failure yields no bound (a full scan — always sound). indexes.md §5.
    let rindex = catalog.resolve_index(rel.table, idx).ok()?;
    // A PARTIAL index holds only its qualifying rows (indexes.md §9), so it is usable ONLY when the
    // query's WHERE implies the index predicate. jed's test is syntactic (PG's, not a prover): the
    // WHERE AND-chain must contain a conjunct STRUCTURALLY EQUAL to the resolved predicate. A miss
    // yields no bound — a correct full scan. (The resolved predicate is in table-local column coords;
    // a WHERE conjunct is global, so it is matched shifted by `rel.offset`.)
    if let Some(pred) = &rindex.predicate
        && !filter_implies_predicate(filter, pred, rel.offset)
    {
        return None;
    }
    // (A partial index's predicate needs no NULL-rejection here: every bound term below is a strict
    // comparison on this relation's key, so its WHERE conjunct rejects a NULL-extended row.)
    let mut eq_cols: Vec<IndexEqCol> = Vec::new();
    let mut range: Option<IndexRange> = None;
    for (key, &order) in rindex.keys.iter().zip(&rindex.orders) {
        // Each key element yields (its scalar key type, its key collation, the matcher against a
        // WHERE conjunct operand). A non-scalar / skewed element stops the prefix.
        let mut host = None;
        let (ty, coll, matcher): (ScalarType, Option<std::sync::Arc<Collation>>, KeyMatch) =
            match key {
                ResolvedKey::Column(ci) => {
                    let Some(ty) = rel.table.columns[*ci].ty.key_scalar() else {
                        break; // a range/array/composite column cannot be seeked
                    };
                    // Collation.md §8/§12: a `Skewed` collated column refuses the bound (its stored
                    // keys are wrong for the loaded bundle) — stop the prefix. `C`/`Full` admissible.
                    let Some(coll) = key_collation_ctx(catalog, &rel.table.columns[*ci]) else {
                        break;
                    };
                    host = host_key_use(&rel.table.columns[*ci].ty);
                    (ty, coll, KeyMatch::Column(rel.offset + *ci))
                }
                ResolvedKey::Expr(rexpr, ety, ecoll) => {
                    // An expression key seeks only when its result is a scalar and its collation is
                    // `C` (the common `lower(email)` shape). A collated-expression bound is a
                    // deferred follow-on (§5). Match a WHERE operand structurally against the key.
                    let Some(ty) = ety.key_scalar() else { break };
                    if ecoll.is_some() {
                        break;
                    }
                    (ty, None, KeyMatch::Expr(rexpr, rel.offset))
                }
            };
        let mut terms = Vec::new();
        collect_bound_terms(
            filter,
            &matcher,
            ty,
            coll.as_ref().map(|c| c.name.as_str()),
            sibling_columns,
            &mut terms,
        );
        let (eqs, ranges): (Vec<BoundTerm>, Vec<BoundTerm>) =
            terms.into_iter().partition(|t| matches!(t.op, CmpOp::Eq));
        if !eqs.is_empty() {
            eq_cols.push(IndexEqCol {
                col_type: ty,
                host,
                coll,
                srcs: eqs.into_iter().map(|t| t.src).collect(),
                order,
            });
            continue; // extend the equality prefix
        }
        if !ranges.is_empty() {
            range = Some(IndexRange {
                col_type: ty,
                host,
                coll,
                terms: ranges,
                order,
            });
        }
        break; // first non-equality element ends the prefix (with or without a trailing range)
    }
    if eq_cols.is_empty() && range.is_none() {
        return None; // nothing bound
    }
    let suffix = index_suffix_slots(rel, &rindex, eq_cols.len(), catalog)?;
    Some(IndexBound {
        count_only: false,
        fold_column: None,
        endpoint: None,
        name_key: idx.name.to_string(),
        eq_cols,
        range,
        suffix,
    })
}

/// The slot forms of the resolved index's key elements from `from` onward (indexes.md §5.1): each is
/// skipped past the known equality prefix to recover an entry's storage key — a scalar by its width
/// or terminator, a container or enum element (a column's type, or an expression's result type) by
/// its structure. `None` only for a type with no key encoding.
pub(crate) fn index_suffix_slots(
    rel: &ScopeRel,
    rindex: &ResolvedIndex,
    from: usize,
    catalog: &Engine,
) -> Option<Vec<KeySlot>> {
    let mut suffix = Vec::with_capacity(rindex.keys.len().saturating_sub(from));
    for (j, key) in rindex.keys[from..].iter().enumerate() {
        let slot = match key {
            ResolvedKey::Column(ci) => {
                let col = &rel.table.columns[*ci];
                KeySlot::for_type(&col.ty, col.collation.is_some(), catalog)?
            }
            ResolvedKey::Expr(_, ety, ecoll) => KeySlot::for_type(ety, ecoll.is_some(), catalog)?,
        };
        // The slot reads the element's own NULL tag and (DESC) inverted body (indexes.md §11).
        suffix.push(slot.with_order(rindex.orders.get(from + j).copied().unwrap_or_default()));
    }
    Some(suffix)
}

/// A FULL partial-index scan (indexes.md §9.2): a B-tree PARTIAL index whose predicate the WHERE
/// implies (§9.1) is a complete source of the query's rows even without an equality/range access
/// predicate, so it is a candidate that walks the whole (narrow) index. Offered only for a
/// single-relation scan (a join's relation never NULL-extends here) and only when no ordinary access
/// predicate already bounds this index. Every key element must be skippable (§5.1).
pub(crate) fn build_partial_index_full_scan(
    filter: &RExpr,
    rel: &ScopeRel,
    idx: &IndexDef,
    catalog: &Engine,
) -> Option<IndexBound> {
    if idx.kind != IndexKind::Btree || idx.predicate.is_none() {
        return None;
    }
    let rindex = catalog.resolve_index(rel.table, idx).ok()?;
    let pred = rindex.predicate.as_ref()?;
    if !filter_implies_predicate(filter, pred, rel.offset) {
        return None;
    }
    // A skewed collated key element's stored order is not the loaded collation's; never walk it
    // (the read-safety rule, collation.md §12).
    for key in &rindex.keys {
        if let ResolvedKey::Column(ci) = key {
            key_collation_ctx(catalog, &rel.table.columns[*ci])?;
        }
    }
    let suffix = index_suffix_slots(rel, &rindex, 0, catalog)?;
    Some(IndexBound {
        count_only: false,
        fold_column: None,
        endpoint: None,
        name_key: idx.name.to_string(),
        eq_cols: Vec::new(),
        range: None,
        suffix,
    })
}

/// The single-relation access inventory (estimator.md §9.1, §9.3): [`inventory_scan_candidates`]
/// plus a FULL partial-index scan for every partial index whose predicate the WHERE implies and that
/// has no ordinary access-predicate candidate (indexes.md §9.2), in canonical kind/name order.
pub(crate) fn inventory_single_relation_candidates<'a>(
    filter: Option<&'a RExpr>,
    rel: &ScopeRel,
    catalog: &Engine,
) -> Vec<ScanCandidate<'a>> {
    let mut candidates = inventory_scan_candidates(filter, rel, catalog);
    let Some(filter_expr) = filter else {
        return candidates;
    };
    if rel.is_attachment() {
        return candidates;
    }
    let mut added = false;
    for idx in &rel.table.indexes {
        let has_bound = candidates.iter().any(|c| {
            c.identity.kind == ScanCandidateKind::Btree && c.identity.index_name == idx.name
        });
        if has_bound {
            continue;
        }
        if let Some(bound) = build_partial_index_full_scan(filter_expr, rel, idx, catalog) {
            let name = bound.name_key.clone();
            candidates.push(index_order_candidate(
                ScanCandidateKind::Btree,
                name,
                ScanBound::Index(bound),
                filter,
            ));
            added = true;
        }
    }
    if added {
        sort_scan_candidates(&mut candidates);
    }
    candidates
}

fn sort_scan_candidates(candidates: &mut [ScanCandidate<'_>]) {
    candidates.sort_by(|a, b| a.identity.cmp(&b.identity));
}

pub(crate) use crate::estimator::ScanCandidateKind;

/// Collision-free physical identity of one base-relation access candidate. `index_name` is the
/// exact catalog name for index-bearing paths and empty for PK/PK-interval/full paths. The derived
/// `Ord` IS the canonical tie order (estimator.md): access-path rank, then index-name bytes — so
/// the field order here is load-bearing.
#[derive(Clone, Debug, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub(crate) struct ScanCandidateIdentity {
    pub(crate) kind: ScanCandidateKind,
    pub(crate) index_name: String,
}

impl std::fmt::Display for ScanCandidateIdentity {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self.kind {
            ScanCandidateKind::Pk => f.write_str("pk"),
            ScanCandidateKind::Btree => write!(f, "btree:{}", self.index_name),
            ScanCandidateKind::Gist => write!(f, "gist:{}", self.index_name),
            ScanCandidateKind::Gin => write!(f, "gin:{}", self.index_name),
            ScanCandidateKind::PkInterval => f.write_str("pk_interval"),
            ScanCandidateKind::IndexInterval => {
                write!(f, "index_interval:{}", self.index_name)
            }
            ScanCandidateKind::Full => f.write_str("full"),
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) enum ScanOrderCapability {
    /// Table storage-key order. Full/PK/PK-set scans walk it directly; GIN/GiST gathers normalize to
    /// it. The current executor supports both forward and reverse traversal.
    StorageKey { reversible: bool },
    /// One ordered B-tree's key order, walked forward or backward (indexes.md §11.1).
    IndexKey {
        index_name: String,
        reversible: bool,
    },
}

/// One legal base-relation access path. `bound = None` only for the explicit full scan. `residual`
/// is always the complete WHERE (or `None` when there is no WHERE), because every access predicate
/// is only a narrowing superset and execution retains the full recheck.
pub(crate) struct ScanCandidate<'a> {
    pub(crate) identity: ScanCandidateIdentity,
    pub(crate) bound: Option<ScanBound>,
    pub(crate) scan_order: ScanOrderCapability,
    pub(crate) residual: Option<&'a RExpr>,
}

fn storage_order_candidate<'a>(
    kind: ScanCandidateKind,
    name: String,
    bound: Option<ScanBound>,
    filter: Option<&'a RExpr>,
) -> ScanCandidate<'a> {
    ScanCandidate {
        identity: ScanCandidateIdentity {
            kind,
            index_name: name,
        },
        bound,
        scan_order: ScanOrderCapability::StorageKey { reversible: true },
        residual: filter,
    }
}

fn index_order_candidate<'a>(
    kind: ScanCandidateKind,
    name: String,
    bound: ScanBound,
    filter: Option<&'a RExpr>,
) -> ScanCandidate<'a> {
    ScanCandidate {
        identity: ScanCandidateIdentity {
            kind,
            index_name: name.clone(),
        },
        bound: Some(bound),
        scan_order: ScanOrderCapability::IndexKey {
            index_name: name,
            reversible: false,
        },
        residual: filter,
    }
}

/// Pick one SELECT relation's scan bound (cost.md §3; indexes.md §5). This is the fixed-policy
/// wrapper over the shared inventory plus behavior-neutral legacy selector, used by the SELECT
/// barrier boundaries that have not moved to cost selection.
pub(crate) fn detect_scan_bound(
    filter: &RExpr,
    rel: &ScopeRel,
    catalog: &Engine,
) -> Option<ScanBound> {
    select_legacy_scan_candidate(inventory_scan_candidates(Some(filter), rel, catalog))
}

/// Enumerate EVERY legal base access path in estimator.toml's canonical rank/name order. It never
/// selects. A host-attached relation has only the full candidate because bounded execution still
/// resolves its index stores through the unscoped funnel.
pub(crate) fn inventory_scan_candidates<'a>(
    filter: Option<&'a RExpr>,
    rel: &ScopeRel,
    catalog: &Engine,
) -> Vec<ScanCandidate<'a>> {
    let full = || storage_order_candidate(ScanCandidateKind::Full, String::new(), None, filter);
    let Some(filter_expr) = filter else {
        return vec![full()];
    };
    if rel.is_attachment() {
        return vec![full()];
    }
    let mut candidates = Vec::with_capacity(2 + rel.table.indexes.len() * 2);
    if let Some(bound) = detect_pk_bound(&[filter_expr], rel, None, catalog) {
        candidates.push(storage_order_candidate(
            ScanCandidateKind::Pk,
            String::new(),
            Some(ScanBound::Pk(bound)),
            filter,
        ));
    }
    for idx in &rel.table.indexes {
        if let Some(bound) = build_index_access_predicate(filter_expr, rel, idx, None, catalog) {
            let name = bound.name_key.clone();
            candidates.push(index_order_candidate(
                ScanCandidateKind::Btree,
                name,
                ScanBound::Index(bound),
                filter,
            ));
        }
    }
    for idx in &rel.table.indexes {
        if let Some(bound) = build_gist_bound_for_index(filter_expr, idx, rel, catalog) {
            let name = bound.name_key.clone();
            candidates.push(storage_order_candidate(
                ScanCandidateKind::Gist,
                name,
                Some(ScanBound::Gist(bound)),
                filter,
            ));
        }
    }
    let mut any_gin = false;
    for idx in &rel.table.indexes {
        if let Some(bound) =
            build_gin_bound_for_index(filter_expr, idx, &rel.table.columns, rel.offset)
        {
            let name = bound.name_key.clone();
            any_gin = true;
            candidates.push(storage_order_candidate(
                ScanCandidateKind::Gin,
                name,
                Some(ScanBound::Gin(bound)),
                filter,
            ));
        }
    }
    // With no other GIN candidate, an `OR` whose arms several GIN indexes or key columns serve is
    // one multi-arm bound (gin.md §6.3, `query.gin_bitmap_or`).
    if !any_gin && let Some(bound) = build_gin_multi_arm_bound(filter_expr, rel) {
        let name = bound.name_key.clone();
        candidates.push(storage_order_candidate(
            ScanCandidateKind::Gin,
            name,
            Some(ScanBound::Gin(bound)),
            filter,
        ));
    }
    let pk_intervals = detect_tuple_interval_set(filter_expr, rel, catalog).or_else(|| {
        let pk_local = rel.table.primary_key_index()?;
        let sty = rel.table.columns[pk_local].ty.key_scalar()?;
        let coll = key_collation_ctx(catalog, &rel.table.columns[pk_local])?;
        let (specs, clip) =
            detect_interval_set(filter_expr, rel.offset + pk_local, sty, coll.as_deref())?;
        Some(PkKeySet {
            pk_type: sty,
            host: host_key_use(&rel.table.columns[pk_local].ty),
            coll,
            specs,
            clip,
            tuple: Vec::new(),
            member_count: 1,
            all_fixed: sty.is_fixed_width(),
        })
    });
    if let Some(bound) = pk_intervals {
        candidates.push(storage_order_candidate(
            ScanCandidateKind::PkInterval,
            String::new(),
            Some(ScanBound::PkSet(bound)),
            filter,
        ));
    }
    for idx in &rel.table.indexes {
        if let Some(bound) = build_index_interval_set_plan(filter_expr, rel, idx, catalog) {
            let name = bound.name_key.clone();
            candidates.push(index_order_candidate(
                ScanCandidateKind::IndexInterval,
                name,
                ScanBound::IndexSet(bound),
                filter,
            ));
        }
    }
    candidates.push(full());
    sort_scan_candidates(&mut candidates);
    candidates
}

pub(crate) fn estimator_predicate_selectivity(
    expr: Option<&RExpr>,
) -> crate::estimator::Selectivity {
    use crate::estimator::Selectivity;
    use crate::estimator_constants::*;
    let Some(expr) = expr else {
        return Selectivity::All;
    };
    match expr {
        RExpr::ConstBool(true) => Selectivity::All,
        RExpr::ConstBool(false) | RExpr::ConstNull => Selectivity::Zero,
        RExpr::And(..) => {
            let mut conjuncts = Vec::new();
            estimator_flatten_boolean(expr, true, &mut conjuncts);
            if estimator_conjunction_contradictory(&conjuncts) {
                return Selectivity::Zero;
            }
            let mut used = vec![false; conjuncts.len()];
            let mut result = Selectivity::All;
            for i in 0..conjuncts.len() {
                if used[i] {
                    continue;
                }
                let paired = ((i + 1)..conjuncts.len())
                    .find(|j| !used[*j] && estimator_paired_range(conjuncts[i], conjuncts[*j]));
                if let Some(j) = paired {
                    used[j] = true;
                    result = result.and(Selectivity::fraction(SELECTIVITY_PAIRED_RANGE));
                } else {
                    result = result.and(estimator_predicate_selectivity(Some(conjuncts[i])));
                }
            }
            result
        }
        RExpr::Or(..) | RExpr::InList(..) => {
            let mut disjuncts = Vec::new();
            estimator_flatten_boolean(expr, false, &mut disjuncts);
            let mut parts = Vec::with_capacity(disjuncts.len());
            let duplicates = estimator_duplicate_equalities(&disjuncts);
            for (disjunct, duplicate) in disjuncts.iter().zip(duplicates) {
                if duplicate {
                    continue;
                }
                parts.push(estimator_predicate_selectivity(Some(disjunct)));
            }
            // The OR rule's capped sum is associative: a balanced fold keeps a long IN list's
            // program shallow (estimator.rs `or_selectivities`).
            crate::estimator::or_selectivities(parts)
        }
        RExpr::Not(child, _) => estimator_predicate_selectivity(Some(child)).not(),
        RExpr::Compare { lhs, rhs, .. } if estimator_is_null(lhs) || estimator_is_null(rhs) => {
            Selectivity::Zero
        }
        RExpr::Compare { op: CmpOp::Eq, .. } => Selectivity::fraction(SELECTIVITY_EQUALITY),
        RExpr::Compare { op: CmpOp::Ne, .. } => Selectivity::fraction(SELECTIVITY_EQUALITY).not(),
        RExpr::Compare { .. } => Selectivity::fraction(SELECTIVITY_INEQUALITY),
        RExpr::Distinct { negated, .. } => {
            let equality = Selectivity::fraction(SELECTIVITY_EQUALITY);
            if *negated { equality } else { equality.not() }
        }
        RExpr::IsNull { negated, .. } => {
            let null_test = Selectivity::fraction(SELECTIVITY_NULL_TEST);
            if *negated { null_test.not() } else { null_test }
        }
        RExpr::Like {
            negated,
            insensitive,
            ..
        } => {
            // The pattern operators' class is catalog data (catalog.toml's selectivity field).
            let class = PATTERN_SELECTIVITY[usize::from(*insensitive)];
            let matched = crate::estimator::selectivity_class(class);
            if *negated { matched.not() } else { matched }
        }
        RExpr::Regex {
            negated,
            insensitive,
            ..
        } => {
            let class = PATTERN_SELECTIVITY[2 + usize::from(*insensitive)];
            let matched = crate::estimator::selectivity_class(class);
            if *negated { matched.not() } else { matched }
        }
        // A host operator's declared selectivity class (`HostOperator::selectivity`), opaque by
        // default; a host function call is opaque (builtin-registration.md §3.3 item 5).
        RExpr::HostFunc { op: Some(op), .. } => {
            crate::estimator::selectivity_class(op.selectivity.class())
        }
        RExpr::Column(_) => Selectivity::fraction(SELECTIVITY_BOOLEAN),
        // `x = ANY(array)` is the OR of `x = element` over its elements (estimator.md §7); a NULL
        // element contributes zero true rows.
        RExpr::Quantified { array, .. } if estimator_any_array(expr) => {
            estimator_equality_disjunction(&estimator_array_elements(array))
        }
        // `x <> ALL(array)` is its complement, except that a NULL array or a known NULL element
        // proves no row true. Any other quantified comparison stays opaque.
        RExpr::Quantified { array, .. } if estimator_not_all_array(expr) => {
            if estimator_null_array(array) {
                return Selectivity::Zero;
            }
            let elems = estimator_array_elements(array);
            if elems.iter().any(|elem| estimator_is_null(elem)) {
                return Selectivity::Zero;
            }
            estimator_equality_disjunction(&elems).not()
        }
        // A bound-capable `x IN (SELECT ...)` that already ran reads as the folded list would.
        RExpr::InitPlan { slot, .. } if init_in_list(slot).is_some() => {
            let list = init_in_list(slot).expect("checked");
            let elems: Vec<EstimatorValue<'_>> = list
                .iter()
                .map(|v| EstimatorValue::Bound(value_to_rexpr(v)))
                .collect();
            if !slot.negated {
                estimator_equality_disjunction(&elems)
            } else if list.iter().any(|v| matches!(v, Value::Null)) {
                Selectivity::Zero
            } else {
                estimator_equality_disjunction(&elems).not()
            }
        }
        // Not run yet: its values are unknown, so it reads as `= ANY` / `<> ALL` over
        // default_array_elements entries of unknown value — the point-source rule its key-set
        // access path uses (estimator.md §7).
        RExpr::InitPlan { .. } => estimator_unknown_membership_selectivity(expr),
        // An uncorrelated membership subquery before the uncorrelated pass marks it: values
        // unknown. A correlated one stays opaque.
        RExpr::Subquery { plan, .. } => {
            if query_plan_references_outer(plan, 0) {
                return crate::estimator::selectivity_class(ACCESS_UNSUPPORTED);
            }
            estimator_unknown_membership_selectivity(expr)
        }
        // A folded `x [NOT] IN (SELECT ...)` reads its value list as `= ANY` / `<> ALL` over the
        // same elements.
        RExpr::InValues { list, negated, .. } => {
            let elems: Vec<EstimatorValue<'_>> = list
                .iter()
                .map(|v| EstimatorValue::Bound(value_to_rexpr(v)))
                .collect();
            if !*negated {
                estimator_equality_disjunction(&elems)
            } else if list.iter().any(|v| matches!(v, Value::Null)) {
                Selectivity::Zero
            } else {
                estimator_equality_disjunction(&elems).not()
            }
        }
        _ => crate::estimator::selectivity_class(ACCESS_UNSUPPORTED),
    }
}

/// An uncorrelated `x [NOT] IN (SELECT …)` or `x = ANY(SELECT …)` whose values are not known yet
/// (not run): `= ANY` / `<> ALL` over `default_array_elements` entries of unknown value — the
/// point-source rule its key-set access path uses (estimator.md §7). Any other subquery form stays
/// opaque.
fn estimator_unknown_membership_selectivity(expr: &RExpr) -> crate::estimator::Selectivity {
    use crate::estimator_constants::{ACCESS_UNSUPPORTED, DEFAULT_ARRAY_ELEMENTS};
    let (kind, lhs, negated, row_valued) = match expr {
        RExpr::Subquery {
            kind,
            lhs,
            negated,
            row_valued,
            ..
        } => (kind, lhs, *negated, *row_valued),
        RExpr::InitPlan { slot, lhs } => (&slot.kind, lhs, slot.negated, slot.row_valued),
        _ => return crate::estimator::selectivity_class(ACCESS_UNSUPPORTED),
    };
    let membership = matches!(
        kind,
        SubqueryKind::In
            | SubqueryKind::Quantified {
                op: CmpOp::Eq,
                all: false,
                ..
            }
    );
    if !membership || lhs.is_none() || row_valued {
        return crate::estimator::selectivity_class(ACCESS_UNSUPPORTED);
    }
    let elems: Vec<EstimatorValue<'_>> = (0..DEFAULT_ARRAY_ELEMENTS)
        .map(|_| EstimatorValue::Literal(expr))
        .collect();
    if negated {
        estimator_equality_disjunction(&elems).not()
    } else {
        estimator_equality_disjunction(&elems)
    }
}

/// The relation-aware selectivity of an AND over the flattened `conjuncts` (none itself an AND):
/// the AND arm of [`estimator_predicate_selectivity_with_statistics`], also used for a post-join
/// residual chain (rewrite.rs `FilterChain`).
pub(crate) fn estimator_conjunction_selectivity_with_statistics(
    conjuncts: &[&RExpr],
    rel: &ScopeRel<'_>,
    catalog: &Engine,
) -> crate::estimator::Selectivity {
    use crate::estimator::Selectivity;
    if estimator_conjunction_contradictory(conjuncts) {
        return Selectivity::Zero;
    }
    let mut used = vec![false; conjuncts.len()];
    let mut result = Selectivity::All;
    for i in 0..conjuncts.len() {
        if used[i] {
            continue;
        }
        let paired = ((i + 1)..conjuncts.len())
            .find(|j| !used[*j] && estimator_paired_range(conjuncts[i], conjuncts[*j]));
        if let Some(j) = paired {
            used[j] = true;
            let range =
                statistics_paired_range_selectivity(conjuncts[i], conjuncts[j], rel, catalog)
                    .unwrap_or_else(|| {
                        Selectivity::fraction(crate::estimator_constants::SELECTIVITY_PAIRED_RANGE)
                    });
            result = result.and(range);
        } else {
            result = result.and(estimator_predicate_selectivity_with_statistics(
                Some(conjuncts[i]),
                rel,
                catalog,
            ));
        }
    }
    result
}

/// P9 relation-aware refinement of the structural predicate program. Unsupported leaves retain the
/// standing defaults byte-for-byte; supported bare-column leaves use the relation's snapshot facts.
pub(crate) fn estimator_predicate_selectivity_with_statistics(
    expr: Option<&RExpr>,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
) -> crate::estimator::Selectivity {
    use crate::estimator::Selectivity;
    let Some(expr) = expr else {
        return Selectivity::All;
    };
    match expr {
        RExpr::And(..) => {
            let mut conjuncts = Vec::new();
            estimator_flatten_boolean(expr, true, &mut conjuncts);
            estimator_conjunction_selectivity_with_statistics(&conjuncts, rel, catalog)
        }
        RExpr::Or(..) | RExpr::InList(..) => {
            estimator_disjunction_selectivity_with_statistics(&[expr], rel, catalog)
        }
        RExpr::Not(child, _) => statistics_leaf_selectivity(expr, rel, catalog)
            .or_else(|| statistics_negated_leaf_selectivity(child, rel, catalog))
            .unwrap_or_else(|| {
                estimator_predicate_selectivity_with_statistics(Some(child), rel, catalog).not()
            }),
        _ => statistics_leaf_selectivity(expr, rel, catalog)
            .unwrap_or_else(|| estimator_predicate_selectivity(Some(expr))),
    }
}

/// The relation-aware selectivity of the OR of `sources` in order (each an OR, an `InList`, or a
/// disjunct): the OR arm of [`estimator_predicate_selectivity_with_statistics`], also used for an
/// `InList` prefix (estimate_plan.rs).
pub(crate) fn estimator_disjunction_selectivity_with_statistics(
    sources: &[&RExpr],
    rel: &ScopeRel<'_>,
    catalog: &Engine,
) -> crate::estimator::Selectivity {
    if let Some(estimate) =
        statistics_equality_disjunction_selectivity_over(sources, rel, catalog, false)
    {
        return estimate;
    }
    let mut disjuncts = Vec::new();
    for source in sources {
        estimator_flatten_boolean(source, false, &mut disjuncts);
    }
    let mut parts = Vec::with_capacity(disjuncts.len());
    let duplicates = estimator_duplicate_equalities(&disjuncts);
    for (disjunct, duplicate) in disjuncts.iter().zip(duplicates) {
        if duplicate {
            continue;
        }
        parts.push(estimator_predicate_selectivity_with_statistics(
            Some(disjunct),
            rel,
            catalog,
        ));
    }
    crate::estimator::or_selectivities(parts)
}

pub(crate) fn estimator_flatten_boolean<'a>(expr: &'a RExpr, and: bool, out: &mut Vec<&'a RExpr>) {
    match (and, expr) {
        (true, RExpr::And(lhs, rhs, _)) | (false, RExpr::Or(lhs, rhs, _)) => {
            estimator_flatten_boolean(lhs, and, out);
            estimator_flatten_boolean(rhs, and, out);
        }
        (false, RExpr::InList(operands)) => {
            for operand in operands {
                estimator_flatten_boolean(operand, and, out);
            }
        }
        _ => out.push(expr),
    }
}

pub(crate) fn estimator_literal(expr: &RExpr) -> bool {
    matches!(
        expr,
        RExpr::ConstInt(..)
            | RExpr::ConstBool(_)
            | RExpr::ConstText(_)
            | RExpr::ConstBpchar(_)
            | RExpr::ConstDecimal(_)
            | RExpr::ConstFloat32(_)
            | RExpr::ConstFloat64(_)
            | RExpr::ConstEnum(_)
            | RExpr::ConstHost(_)
            | RExpr::ConstJsonPath(_)
            | RExpr::ConstJson(_)
            | RExpr::ConstJsonb(_)
            | RExpr::ConstTimestamp(_)
            | RExpr::ConstTimestamptz(_)
            | RExpr::ConstTime(_)
            | RExpr::ConstDate(_)
            | RExpr::ConstInterval(_)
            | RExpr::ConstArray(_)
            | RExpr::ConstRange(_)
            | RExpr::ConstNull
            | RExpr::Param(_)
    )
}

/// A plan-time literal's constant for the estimator (estimator.md §6.1): the literal itself, or a
/// parameter's bound value in a custom planning frame. `None` for any other expression and for a
/// parameter whose value is unavailable — a probe frame records that read, so the statement is
/// planned again with its values. Every read of a literal's *value* goes through here.
pub(crate) fn estimator_value(expr: &RExpr) -> Option<EstimatorValue<'_>> {
    match expr {
        RExpr::Param(i) => plan_params::param_value(*i).map(EstimatorValue::Bound),
        e if estimator_literal(e) => Some(EstimatorValue::Literal(e)),
        _ => None,
    }
}

/// A literal's constant as [`estimator_value`] reads it: the literal node, or a bound parameter's
/// value as the constant a literal of its type resolves to.
pub(crate) enum EstimatorValue<'a> {
    Literal(&'a RExpr),
    Bound(RExpr),
}

impl std::ops::Deref for EstimatorValue<'_> {
    type Target = RExpr;
    fn deref(&self) -> &RExpr {
        match self {
            EstimatorValue::Literal(e) => e,
            EstimatorValue::Bound(e) => e,
        }
    }
}

impl AsRef<RExpr> for EstimatorValue<'_> {
    fn as_ref(&self) -> &RExpr {
        self
    }
}

/// Whether a plan-time literal is NULL. An unbound parameter is assumed non-NULL (estimator.md §6.1).
pub(crate) fn estimator_is_null(expr: &RExpr) -> bool {
    match expr {
        RExpr::ConstNull => true,
        RExpr::Param(i) => plan_params::param_is_null(*i),
        _ => false,
    }
}

/// [`estimator_value`] for a scan-bound source of a `key_type` key: a parameter's bound value as
/// the source a literal would have produced. Runtime sources (outer/sibling columns) have none.
pub(crate) fn estimator_bound_value(
    src: &BoundSrc,
    key_type: ScalarType,
) -> Option<Cow<'_, BoundSrc>> {
    match src {
        BoundSrc::Param(i) => plan_params::param_value(*i)
            .and_then(|c| const_source(&c, key_type, None))
            .map(Cow::Owned),
        BoundSrc::ParamOffset(..) | BoundSrc::Outer { .. } | BoundSrc::Sibling(_) => None,
        _ => Some(Cow::Borrowed(src)),
    }
}

/// Whether a scan-bound source is a known NULL (an unbound parameter is assumed non-NULL).
pub(crate) fn estimator_bound_is_null(src: &BoundSrc) -> bool {
    match src {
        BoundSrc::Null => true,
        BoundSrc::Param(i) => plan_params::param_is_null(*i),
        _ => false,
    }
}

/// For each disjunct, whether an earlier one is the same equality: both `operand = literal`
/// (`estimator_equality_parts`) with structurally equal operands and literals (`rexpr_eq_shifted`).
/// Only an integer, boolean, text or NULL literal is ever structurally equal to another, so the
/// earlier equalities are bucketed by that literal and a disjunct is compared only with its bucket —
/// the same answer as comparing it with every earlier disjunct, without the quadratic walk over a
/// long `IN` list (cost.md §7f).
fn estimator_duplicate_equalities(disjuncts: &[&RExpr]) -> Vec<bool> {
    #[derive(PartialEq, Eq, Hash)]
    enum LiteralKey<'a> {
        Int(i64, Option<ScalarType>),
        Bool(bool),
        Text(&'a str),
        Null,
    }
    let mut seen: HashMap<LiteralKey<'_>, Vec<&RExpr>> = HashMap::new();
    let mut out = Vec::with_capacity(disjuncts.len());
    for disjunct in disjuncts {
        let Some((operand, literal)) = estimator_equality_parts(disjunct) else {
            out.push(false);
            continue;
        };
        let key = match literal {
            RExpr::ConstInt(n, ty) => LiteralKey::Int(*n, *ty),
            RExpr::ConstBool(b) => LiteralKey::Bool(*b),
            RExpr::ConstText(t) => LiteralKey::Text(t),
            RExpr::ConstNull => LiteralKey::Null,
            _ => {
                out.push(false);
                continue;
            }
        };
        let bucket = seen.entry(key).or_default();
        let duplicate = bucket
            .iter()
            .any(|prior| rexpr_eq_shifted(operand, prior, 0));
        if !duplicate {
            bucket.push(operand);
        }
        out.push(duplicate);
    }
    out
}

fn estimator_equality_parts(expr: &RExpr) -> Option<(&RExpr, &RExpr)> {
    let RExpr::Compare {
        op: CmpOp::Eq,
        lhs,
        rhs,
        ..
    } = expr
    else {
        return None;
    };
    if estimator_literal(rhs) && !rexpr_is_constant(lhs) {
        return Some((lhs, rhs));
    }
    if estimator_literal(lhs) && !rexpr_is_constant(rhs) {
        return Some((rhs, lhs));
    }
    None
}

pub(crate) struct EstimatorComparison<'a> {
    pub(crate) operand: &'a RExpr,
    literal: &'a RExpr,
    op: CmpOp,
}

pub(crate) fn estimator_comparison_parts(expr: &RExpr) -> Option<EstimatorComparison<'_>> {
    let RExpr::Compare { op, lhs, rhs, .. } = expr else {
        return None;
    };
    if !matches!(
        op,
        CmpOp::Eq | CmpOp::Lt | CmpOp::Le | CmpOp::Gt | CmpOp::Ge
    ) {
        return None;
    }
    if estimator_literal(rhs) && !rexpr_is_constant(lhs) {
        return Some(EstimatorComparison {
            operand: lhs,
            literal: rhs,
            op: *op,
        });
    }
    if estimator_literal(lhs) && !rexpr_is_constant(rhs) {
        return Some(EstimatorComparison {
            operand: rhs,
            literal: lhs,
            op: flip_cmp(*op),
        });
    }
    None
}

// Compare resolved, same-kind plan-time literals by their SQL total order. Open/unsupported
// literal kinds return None: missing a proof is safe, inventing one is not.
pub(crate) fn estimator_literal_cmp(a: &RExpr, b: &RExpr) -> Option<std::cmp::Ordering> {
    let a = estimator_value(a)?;
    let b = estimator_value(b)?;
    estimator_const_cmp(&a, &b)
}

/// The order of two host constants of one type, by their class (layout-classes.md §13.1): the
/// preloaded uuid's and bytea's inline values (host-types.md §2.2) by their bytes, any other host
/// value by [`HostValue::class_cmp`](crate::host_type::HostValue::class_cmp). `None` across two
/// types.
fn host_const_cmp(a: &Value, b: &Value) -> Option<std::cmp::Ordering> {
    match (a, b) {
        (Value::Uuid(x), Value::Uuid(y)) => Some(x.cmp(y)),
        (Value::Bytea(x), Value::Bytea(y)) => Some(x.cmp(y)),
        (Value::Host(x), Value::Host(y)) if x.type_name() == y.type_name() => Some(x.class_cmp(y)),
        _ => None,
    }
}

fn estimator_const_cmp(a: &RExpr, b: &RExpr) -> Option<std::cmp::Ordering> {
    match (a, b) {
        (RExpr::ConstInt(x, _), RExpr::ConstInt(y, _)) => Some(x.cmp(y)),
        (RExpr::ConstBool(x), RExpr::ConstBool(y)) => Some(x.cmp(y)),
        (RExpr::ConstText(x), RExpr::ConstText(y)) => Some(x.as_bytes().cmp(y.as_bytes())),
        (RExpr::ConstDecimal(x), RExpr::ConstDecimal(y)) => Some(x.cmp_value(y)),
        (RExpr::ConstFloat32(x), RExpr::ConstFloat32(y)) => {
            Some(crate::value::total_cmp_f32(*x, *y))
        }
        (RExpr::ConstFloat64(x), RExpr::ConstFloat64(y)) => {
            Some(crate::value::total_cmp_f64(*x, *y))
        }
        (RExpr::ConstTimestamp(x), RExpr::ConstTimestamp(y))
        | (RExpr::ConstTimestamptz(x), RExpr::ConstTimestamptz(y)) => Some(x.cmp(y)),
        (RExpr::ConstDate(x), RExpr::ConstDate(y)) => Some(x.cmp(y)),
        (RExpr::ConstTime(x), RExpr::ConstTime(y)) => Some(x.cmp(y)),
        (RExpr::ConstInterval(x), RExpr::ConstInterval(y)) => Some(x.span().cmp(&y.span())),
        // A host constant orders by its class within its own type (layout-classes.md §13.1).
        (RExpr::ConstHost(x), RExpr::ConstHost(y)) => host_const_cmp(x, y),
        _ => None,
    }
}

pub(crate) fn estimator_comparison_satisfied(order: std::cmp::Ordering, op: CmpOp) -> bool {
    use std::cmp::Ordering;
    match op {
        CmpOp::Eq => order == Ordering::Equal,
        CmpOp::Lt => order == Ordering::Less,
        CmpOp::Le => order != Ordering::Greater,
        CmpOp::Gt => order == Ordering::Greater,
        CmpOp::Ge => order != Ordering::Less,
        CmpOp::Ne => true,
    }
}

fn estimator_comparisons_contradict(
    a: &EstimatorComparison<'_>,
    b: &EstimatorComparison<'_>,
) -> bool {
    use std::cmp::Ordering;
    if !rexpr_eq_shifted(a.operand, b.operand, 0) {
        return false;
    }
    let (Some(a_value), Some(b_value)) = (estimator_value(a.literal), estimator_value(b.literal))
    else {
        return false;
    };
    // Text equality is byte identity, but range order may use a derived collation unavailable to
    // this structural fold. Decline that proof rather than applying raw UTF-8 order.
    if (matches!(a_value.as_ref(), RExpr::ConstText(_))
        || matches!(b_value.as_ref(), RExpr::ConstText(_)))
        && (a.op != CmpOp::Eq || b.op != CmpOp::Eq)
    {
        return false;
    }
    if a.op == CmpOp::Eq {
        return estimator_const_cmp(&a_value, &b_value)
            .is_some_and(|order| !estimator_comparison_satisfied(order, b.op));
    }
    if b.op == CmpOp::Eq {
        return estimator_const_cmp(&b_value, &a_value)
            .is_some_and(|order| !estimator_comparison_satisfied(order, a.op));
    }
    let a_lower = matches!(a.op, CmpOp::Gt | CmpOp::Ge);
    let b_lower = matches!(b.op, CmpOp::Gt | CmpOp::Ge);
    if a_lower == b_lower {
        return false;
    }
    let (lower, upper, lower_value, upper_value) = if a_lower {
        (a, b, &a_value, &b_value)
    } else {
        (b, a, &b_value, &a_value)
    };
    estimator_const_cmp(lower_value, upper_value).is_some_and(|order| {
        order == Ordering::Greater
            || (order == Ordering::Equal && (lower.op == CmpOp::Gt || upper.op == CmpOp::Lt))
    })
}

pub(crate) fn estimator_conjunction_contradictory(conjuncts: &[&RExpr]) -> bool {
    let mut comparisons = Vec::with_capacity(conjuncts.len());
    for conjunct in conjuncts {
        let Some(comparison) = estimator_comparison_parts(conjunct) else {
            continue;
        };
        if estimator_is_null(comparison.literal)
            || comparisons
                .iter()
                .any(|prior| estimator_comparisons_contradict(prior, &comparison))
        {
            return true;
        }
        comparisons.push(comparison);
    }
    false
}

fn estimator_range_operand(expr: &RExpr) -> Option<(&RExpr, bool)> {
    let RExpr::Compare { op, lhs, rhs, .. } = expr else {
        return None;
    };
    let lower = match op {
        CmpOp::Gt | CmpOp::Ge => true,
        CmpOp::Lt | CmpOp::Le => false,
        _ => return None,
    };
    // Pair by structure alone. An endpoint like $1 + 15 need not be a literal.
    match (rexpr_is_constant(lhs), rexpr_is_constant(rhs)) {
        (false, true) => Some((lhs, lower)),
        (true, false) => Some((rhs, !lower)),
        _ => None,
    }
}

fn estimator_paired_range(lhs: &RExpr, rhs: &RExpr) -> bool {
    let (Some((a, a_lower)), Some((b, b_lower))) =
        (estimator_range_operand(lhs), estimator_range_operand(rhs))
    else {
        return false;
    };
    a_lower != b_lower && rexpr_eq_shifted(a, b, 0)
}

fn estimator_bound_src_cmp(
    a: &BoundSrc,
    b: &BoundSrc,
    key_type: ScalarType,
) -> Option<std::cmp::Ordering> {
    let a = estimator_bound_value(a, key_type)?;
    let b = estimator_bound_value(b, key_type)?;
    match (a.as_ref(), b.as_ref()) {
        (BoundSrc::Int(x), BoundSrc::Int(y)) => Some(x.cmp(y)),
        (BoundSrc::Bool(x), BoundSrc::Bool(y)) => Some(x.cmp(y)),
        (BoundSrc::Timestamp(x), BoundSrc::Timestamp(y)) => Some(x.cmp(y)),
        (BoundSrc::Date(x), BoundSrc::Date(y)) => Some(x.cmp(y)),
        (BoundSrc::Time(x), BoundSrc::Time(y)) => Some(x.cmp(y)),
        (BoundSrc::Text(x), BoundSrc::Text(y)) => Some(x.as_bytes().cmp(y.as_bytes())),
        (BoundSrc::Decimal(x), BoundSrc::Decimal(y)) => Some(x.cmp_value(y)),
        (BoundSrc::Interval(x), BoundSrc::Interval(y)) => Some(x.span().cmp(&y.span())),
        (BoundSrc::Host(x), BoundSrc::Host(y)) => host_const_cmp(x, y),
        _ => None,
    }
}

fn estimator_bound_terms_contradict(a: &BoundTerm, b: &BoundTerm, key_type: ScalarType) -> bool {
    use std::cmp::Ordering;
    // Text range order may be collated; equality remains byte identity.
    if key_type.is_text_like() && (a.op != CmpOp::Eq || b.op != CmpOp::Eq) {
        return false;
    }
    if a.op == CmpOp::Eq {
        return estimator_bound_src_cmp(&a.src, &b.src, key_type)
            .is_some_and(|order| !estimator_comparison_satisfied(order, b.op));
    }
    if b.op == CmpOp::Eq {
        return estimator_bound_src_cmp(&b.src, &a.src, key_type)
            .is_some_and(|order| !estimator_comparison_satisfied(order, a.op));
    }
    let a_lower = matches!(a.op, CmpOp::Gt | CmpOp::Ge);
    let b_lower = matches!(b.op, CmpOp::Gt | CmpOp::Ge);
    if a_lower == b_lower {
        return false;
    }
    let (lower, upper) = if a_lower { (a, b) } else { (b, a) };
    estimator_bound_src_cmp(&lower.src, &upper.src, key_type).is_some_and(|order| {
        order == Ordering::Greater
            || (order == Ordering::Equal && (lower.op == CmpOp::Gt || upper.op == CmpOp::Lt))
    })
}

fn estimator_equality_sources_impossible(sources: &[BoundSrc], key_type: ScalarType) -> bool {
    sources.iter().enumerate().any(|(i, source)| {
        estimator_bound_is_null(source)
            || matches!(source, BoundSrc::Int(value) if key_type.is_integer() && !key_type.in_range(*value))
            || sources[..i].iter().any(|prior| {
                estimator_bound_src_cmp(prior, source, key_type)
                    .is_some_and(|order| order != std::cmp::Ordering::Equal)
            })
    })
}

fn estimator_range_terms(
    terms: &[BoundTerm],
    key_type: ScalarType,
) -> crate::estimator::Selectivity {
    use crate::estimator::Selectivity;
    use crate::estimator_constants::*;
    if terms.is_empty() {
        return Selectivity::All;
    }
    if terms.iter().any(|term| estimator_bound_is_null(&term.src)) {
        return Selectivity::Zero;
    }
    if terms.iter().enumerate().any(|(i, term)| {
        matches!(&term.src, BoundSrc::Int(value) if term.op == CmpOp::Eq && key_type.is_integer() && !key_type.in_range(*value))
            || terms[..i]
                .iter()
                .any(|prior| estimator_bound_terms_contradict(prior, term, key_type))
    }) {
        return Selectivity::Zero;
    }
    if terms.iter().any(|term| term.op == CmpOp::Eq) {
        return Selectivity::fraction(SELECTIVITY_EQUALITY);
    }
    let lower = terms
        .iter()
        .any(|term| matches!(term.op, CmpOp::Gt | CmpOp::Ge));
    let upper = terms
        .iter()
        .any(|term| matches!(term.op, CmpOp::Lt | CmpOp::Le));
    Selectivity::fraction(if lower && upper {
        SELECTIVITY_PAIRED_RANGE
    } else {
        SELECTIVITY_INEQUALITY
    })
}

fn estimator_equality_prefix(count: usize) -> crate::estimator::Selectivity {
    use crate::estimator::Selectivity;
    use crate::estimator_constants::SELECTIVITY_EQUALITY;
    let mut result = Selectivity::All;
    for _ in 0..count {
        result = result.and(Selectivity::fraction(SELECTIVITY_EQUALITY));
    }
    result
}

fn estimator_interval_selectivity(
    specs: &[IntervalSpec],
    clip: &[BoundTerm],
    unique_points: bool,
    key_type: ScalarType,
) -> crate::estimator::Selectivity {
    use crate::estimator::Selectivity;
    let mut parts = Vec::with_capacity(specs.len());
    for terms in estimator_interval_terms(specs, key_type) {
        let structural = estimator_range_terms(&terms, key_type);
        let term = if matches!(structural, Selectivity::Zero) {
            structural
        } else if unique_points
            && !terms.is_empty()
            && terms.iter().all(|term| term.op == CmpOp::Eq)
        {
            Selectivity::Unique
        } else {
            structural
        };
        parts.push(term);
    }
    let mut result = crate::estimator::or_selectivities(parts);
    if !clip.is_empty() {
        result = result.and(estimator_range_terms(clip, key_type));
    }
    result
}

/// Each interval-set disjunct's bound terms for the estimator, in order, with every
/// `key = ANY(array)` disjunct expanded into one `= element` disjunct per estimator element
/// ([`estimator_array_point_sources`]), so an array set estimates as the IN-list of its elements.
fn estimator_interval_terms(
    specs: &[IntervalSpec],
    key_type: ScalarType,
) -> Vec<Cow<'_, [BoundTerm]>> {
    let mut out = Vec::with_capacity(specs.len());
    for spec in specs {
        let Some(array) = &spec.array else {
            out.push(Cow::Borrowed(spec.terms.as_slice()));
            continue;
        };
        for src in estimator_array_point_sources(array, key_type) {
            let mut terms = vec![BoundTerm { op: CmpOp::Eq, src }];
            terms.extend(spec.terms.iter().cloned());
            out.push(Cow::Owned(terms));
        }
    }
    out
}

/// The element sources of an interval-set array spec for the estimator (estimator.md §7) — the
/// [`estimator_array_elements`] rule over the plan's owned form: an `ARRAY[...]` constructor's
/// element sources; a plan-time-readable array's elements, flattened in storage order (a NULL array
/// has none); otherwise — a parameter whose value is unavailable, a correlated outer column —
/// `default_array_elements` stand-ins of unknown value (the operand itself).
fn estimator_array_point_sources(array: &ArrayPointSource, key_type: ScalarType) -> Vec<BoundSrc> {
    use crate::estimator_constants::DEFAULT_ARRAY_ELEMENTS;
    let stand_in = match array {
        ArrayPointSource::Elements(elems) => return elems.clone(),
        ArrayPointSource::Null => return Vec::new(),
        ArrayPointSource::Const(a) => return estimator_array_value_sources(a, key_type),
        ArrayPointSource::Param(i) => {
            match plan_params::param_value(*i) {
                Some(RExpr::ConstNull) => return Vec::new(),
                Some(RExpr::ConstArray(a)) => return estimator_array_value_sources(&a, key_type),
                _ => {}
            }
            BoundSrc::Param(*i)
        }
        ArrayPointSource::Outer { level, index } => BoundSrc::Outer {
            level: *level,
            index: *index,
        },
        ArrayPointSource::List(values) => {
            return estimator_array_value_sources(
                &ArrayVal {
                    dims: vec![values.len()],
                    lbounds: vec![1],
                    elements: values.clone(),
                },
                key_type,
            );
        }
        // A membership subquery's list is known only after its fold: stand-ins of unknown value (a
        // sibling slot no relation has, which the estimator never reads).
        ArrayPointSource::Folded(_) => BoundSrc::Sibling(usize::MAX),
        ArrayPointSource::Sibling(i) => BoundSrc::Sibling(*i),
    };
    vec![stand_in; DEFAULT_ARRAY_ELEMENTS]
}

/// A plan-time array value's elements as the bound sources literals of the key type would produce,
/// each converted to the key's type exactly as execution converts it ([`point_value`]): an element
/// no key value can equal becomes a NULL source, contributing zero rows (estimator.md §7).
fn estimator_array_value_sources(arr: &ArrayVal, key_type: ScalarType) -> Vec<BoundSrc> {
    arr.elements
        .iter()
        .filter_map(|elem| match point_value(key_type, elem) {
            Some(point) => const_source(&value_to_rexpr(&point), key_type, None),
            None => Some(BoundSrc::Null),
        })
        .collect()
}

/// [`point_value`] over a known estimator element of a promoted `key = ANY(array)` (estimator.md
/// §7): the element converted to the key's type, or a NULL literal when no key value can equal it.
/// An element of unknown value is unchanged.
pub(crate) fn estimator_point_element(
    key_type: ScalarType,
    elem: EstimatorValue<'_>,
) -> EstimatorValue<'_> {
    let Some(value) = estimator_value(&elem).and_then(|c| rexpr_const_to_value(&c).ok()) else {
        return elem;
    };
    match point_value(key_type, &value) {
        None => EstimatorValue::Bound(RExpr::ConstNull),
        Some(Cow::Owned(point)) => EstimatorValue::Bound(value_to_rexpr(&point)),
        Some(Cow::Borrowed(_)) => elem,
    }
}

/// The element sources of an `= ANY` array operand for the estimator (estimator.md §7): an
/// `ARRAY[...]` constructor's element nodes; a plan-time-readable array's elements as literals,
/// flattened in storage order (a NULL array has none); otherwise — a parameter whose value is
/// unavailable, a correlated outer column — `default_array_elements` stand-ins of unknown value (the
/// operand itself).
pub(crate) fn estimator_array_elements(array: &RExpr) -> Vec<EstimatorValue<'_>> {
    use crate::estimator_constants::DEFAULT_ARRAY_ELEMENTS;
    if let RExpr::Array {
        elems,
        nested: false,
        ..
    } = array
    {
        return elems.iter().map(EstimatorValue::Literal).collect();
    }
    if let Some(c) = estimator_value(array) {
        match &*c {
            RExpr::ConstNull => return Vec::new(),
            RExpr::ConstArray(a) => {
                return a
                    .elements
                    .iter()
                    .map(|elem| EstimatorValue::Bound(value_to_rexpr(elem)))
                    .collect();
            }
            _ => {}
        }
    }
    (0..DEFAULT_ARRAY_ELEMENTS)
        .map(|_| EstimatorValue::Literal(array))
        .collect()
}

/// §7.1's OR of one equality per estimator element; a NULL element contributes zero true rows.
fn estimator_equality_disjunction(elems: &[EstimatorValue<'_>]) -> crate::estimator::Selectivity {
    use crate::estimator::Selectivity;
    use crate::estimator_constants::SELECTIVITY_EQUALITY;
    let parts = elems
        .iter()
        .map(|elem| {
            if estimator_is_null(elem) {
                Selectivity::Zero
            } else {
                Selectivity::fraction(SELECTIVITY_EQUALITY)
            }
        })
        .collect();
    crate::estimator::or_selectivities(parts)
}

/// Whether `e` is a `x = ANY(array)` the estimator reads as a disjunction of equalities: ANY (not
/// ALL) equality over an array operand constant for the whole relation.
pub(crate) fn estimator_any_array(e: &RExpr) -> bool {
    let RExpr::Quantified {
        op: CmpOp::Eq,
        all: false,
        row_wise: false,
        array,
        ..
    } = e
    else {
        return false;
    };
    estimator_array_operand(array)
}

/// Whether `e` is a `x <> ALL(array)` — the complement of `x = ANY(array)` — over an array operand
/// constant for the whole relation.
pub(crate) fn estimator_not_all_array(e: &RExpr) -> bool {
    let RExpr::Quantified {
        op: CmpOp::Ne,
        all: true,
        row_wise: false,
        array,
        ..
    } = e
    else {
        return false;
    };
    estimator_array_operand(array)
}

/// Whether the estimator reads an array operand as NULL.
pub(crate) fn estimator_null_array(array: &RExpr) -> bool {
    estimator_value(array).is_some_and(|c| matches!(&*c, RExpr::ConstNull))
}

/// The element count of a quantified comparison's array operand when the estimator knows it
/// (estimator.md §8.2): an `ARRAY[...]` constructor's elements, or a plan-time-readable array's
/// flattened elements (a NULL array has none). `None` for any other operand.
pub(super) fn estimator_known_array_len(array: &RExpr) -> Option<i64> {
    if let RExpr::Param(i) = array {
        return plan_params::param_array_len(*i);
    }
    if let RExpr::Array {
        elems,
        nested: false,
        ..
    } = array
    {
        return Some(elems.len() as i64);
    }
    match &*estimator_value(array)? {
        RExpr::ConstNull => Some(0),
        RExpr::ConstArray(a) => Some(a.elements.len() as i64),
        _ => None,
    }
}

/// Only a real empty array triggers the containment fallback. SQL NULL
/// also has zero estimated elements, but cannot match any input.
pub(super) fn estimator_empty_array(array: &RExpr) -> bool {
    estimator_known_array_len(array) == Some(0) && !estimator_is_null(array)
}

/// Whether an array operand is constant for the whole relation: a parameter, an array constant, a
/// NULL, a correlated outer column, or a one-dimensional `ARRAY[...]` of literals, parameters, and
/// outer columns.
fn estimator_array_operand(array: &RExpr) -> bool {
    match array {
        RExpr::Param(_) | RExpr::ConstArray(_) | RExpr::ConstNull | RExpr::OuterColumn { .. } => {
            true
        }
        RExpr::Array {
            elems,
            nested: false,
            ..
        } => elems
            .iter()
            .all(|elem| estimator_literal(elem) || matches!(elem, RExpr::OuterColumn { .. })),
        _ => false,
    }
}

fn estimator_candidate_selectivity(
    bound: Option<&ScanBound>,
    identity: &ScanCandidateIdentity,
    rel: &ScopeRel<'_>,
) -> crate::estimator::Selectivity {
    use crate::estimator::Selectivity;
    match bound {
        Some(ScanBound::Pk(bound)) => {
            if bound
                .eq_cols
                .iter()
                .any(|column| estimator_equality_sources_impossible(&column.srcs, column.col_type))
            {
                return Selectivity::Zero;
            }
            if bound.eq_cols.len() == bound.member_count && bound.range.is_none() {
                return Selectivity::Unique;
            }
            let mut result = estimator_equality_prefix(bound.eq_cols.len());
            if let Some(range) = &bound.range {
                result = result.and(estimator_range_terms(&range.terms, range.col_type));
            }
            result
        }
        Some(ScanBound::Index(bound)) => {
            if bound
                .eq_cols
                .iter()
                .any(|column| estimator_equality_sources_impossible(&column.srcs, column.col_type))
            {
                return Selectivity::Zero;
            }
            let unique = rel.table.indexes.iter().any(|index| {
                index.name == identity.index_name
                    && index.unique
                    && bound.eq_cols.len() == index.keys.len()
                    && bound.range.is_none()
            });
            if unique {
                return Selectivity::Unique;
            }
            let mut result = estimator_equality_prefix(bound.eq_cols.len());
            if let Some(range) = &bound.range {
                result = result.and(estimator_range_terms(&range.terms, range.col_type));
            }
            result
        }
        Some(ScanBound::Gist(bound)) => bound.structural_selectivity(),
        Some(ScanBound::Gin(bound)) => bound.structural_selectivity(),
        Some(ScanBound::PkSet(bound)) => pk_set_structural_selectivity(bound),
        Some(ScanBound::IndexSet(bound)) => {
            let unique = rel
                .table
                .indexes
                .iter()
                .any(|index| index.name == identity.index_name && index.unique);
            index_set_structural_selectivity(bound, unique)
        }
        None => Selectivity::All,
    }
}

/// An index interval set's structural access selectivity: the leading-column interval estimate, or
/// the tuple-set walk over the index's key columns. `unique` is the index's UNIQUE flag.
fn index_set_structural_selectivity(
    bound: &IndexKeySet,
    unique: bool,
) -> crate::estimator::Selectivity {
    if bound.tuple.len() > 1 {
        return tuple_set_selectivity(
            &bound.tuple,
            bound.slots.len(),
            unique,
            structural_tuple_member_selectivity,
        );
    }
    let lead = &bound.tuple[0];
    estimator_interval_selectivity(
        lead.specs.as_deref().unwrap_or_default(),
        &lead.clip,
        unique && bound.slots.len() == 1,
        lead.col_type,
    )
}

/// A PK interval set's point intervals counted as execution builds them (estimator.md §8.1): when
/// every source of the set is plan-time readable, its canonical intervals are built exactly as
/// execution builds them — deduplicated, clipped, and adjacent fixed-width points merged into ranges
/// — and each remaining whole-key point is one descent. `None` when any source is unreadable (a
/// correlated column, an unbound parameter, an unfolded subquery).
fn readable_key_set_points(ks: &PkKeySet) -> Option<i64> {
    let intervals = readable_key_set_intervals(ks)?;
    Some(intervals.iter().filter(|b| b.is_point()).count() as i64)
}

/// A PK interval set's canonical intervals built at plan time, exactly as execution builds them,
/// when every source of the set is readable ([`estimator_source_readable`]).
fn readable_key_set_intervals(ks: &PkKeySet) -> Option<Vec<KeyBound>> {
    let mut reads_params = false;
    let mut readable = |terms: &[BoundTerm], specs: &[IntervalSpec]| -> bool {
        for t in terms {
            if !estimator_source_readable(&t.src, &mut reads_params) {
                return false;
            }
        }
        for spec in specs {
            for t in &spec.terms {
                if !estimator_source_readable(&t.src, &mut reads_params) {
                    return false;
                }
            }
            if let Some(array) = &spec.array
                && !estimator_array_source_readable(array, &mut reads_params)
            {
                return false;
            }
        }
        true
    };
    if !readable(&ks.clip, &ks.specs) {
        return None;
    }
    for m in &ks.tuple {
        if !readable(&m.clip, m.specs.as_deref().unwrap_or_default()) {
            return None;
        }
    }
    let params = if reads_params {
        plan_params::custom_param_values()
    } else {
        Vec::new()
    };
    Some(ks.intervals(&params, &[], &[]))
}

/// Whether a key-set source's value is known at plan time: a literal, or a parameter whose bound
/// value a custom frame supplies (`reads_params` records it). The read goes through
/// [`plan_params::param_value`], so a probe frame records the statement as parameter-sensitive.
fn estimator_source_readable(src: &BoundSrc, reads_params: &mut bool) -> bool {
    match src {
        BoundSrc::Param(i) => {
            if plan_params::param_value(*i).is_none() {
                return false;
            }
            *reads_params = true;
            true
        }
        BoundSrc::ParamOffset(..) | BoundSrc::Outer { .. } | BoundSrc::Sibling(_) => false,
        _ => true,
    }
}

/// [`estimator_source_readable`] over an interval-set array operand: a constant or NULL array, a
/// parameter whose bound value a custom frame supplies, a folded membership subquery's values, or an
/// `ARRAY[…]` of readable elements.
fn estimator_array_source_readable(array: &ArrayPointSource, reads_params: &mut bool) -> bool {
    match array {
        ArrayPointSource::Elements(elems) => elems
            .iter()
            .all(|elem| estimator_source_readable(elem, reads_params)),
        ArrayPointSource::Param(i) => estimator_source_readable(&BoundSrc::Param(*i), reads_params),
        ArrayPointSource::Outer { .. } | ArrayPointSource::Sibling(_) => false,
        ArrayPointSource::Const(_) | ArrayPointSource::Null | ArrayPointSource::List(_) => true,
        ArrayPointSource::Folded(points) => points.values.get().is_some(),
    }
}

/// A PK candidate's estimated point descents (cost.md §3 "`index_fetch`", estimator.md §8.1). None
/// when the table's root is its only leaf. Otherwise 1 for a whole-key equality bound; for an
/// interval set whose sources are all readable, its point intervals as execution builds them; else
/// its structurally non-empty pure-equality disjuncts (a single-column key) or, for a composite
/// tuple set consuming every member as a point member, the product of the member counts. Any other
/// candidate makes none.
pub(crate) fn pk_point_probes(bound: Option<&ScanBound>, table_height: i64) -> i64 {
    // A descent into a tree whose root is its only leaf charges no index_fetch (cost.md §3).
    if table_height < 2 {
        return 0;
    }
    if let Some(ScanBound::PkSet(ks)) = bound
        && let Some(count) = readable_key_set_points(ks)
    {
        return count;
    }
    match bound {
        Some(ScanBound::Pk(bound)) => {
            let whole = bound.eq_cols.len() == bound.member_count && bound.range.is_none();
            let impossible = bound
                .eq_cols
                .iter()
                .any(|column| estimator_equality_sources_impossible(&column.srcs, column.col_type));
            i64::from(whole && !impossible)
        }
        Some(ScanBound::PkSet(bound)) if bound.tuple.is_empty() => {
            estimator_interval_terms(&bound.specs, bound.pk_type)
                .iter()
                .filter(|terms| {
                    !terms.is_empty()
                        && terms.iter().all(|term| term.op == CmpOp::Eq)
                        && !matches!(
                            estimator_range_terms(terms, bound.pk_type),
                            crate::estimator::Selectivity::Zero
                        )
                })
                .count() as i64
        }
        Some(ScanBound::PkSet(bound)) => {
            let mut product = 1i64;
            let mut consumed = 0usize;
            for (i, m) in bound.tuple.iter().enumerate() {
                if tuple_member_empty(m) {
                    return 0;
                }
                let count = tuple_member_count(m);
                if i > 0
                    && count > 1
                    && crate::estimator::sat_mul(product, count) > MAX_KEY_SET_PROBES as i64
                {
                    break;
                }
                if !m.point {
                    return 0;
                }
                product = crate::estimator::sat_mul(product, count);
                consumed += 1;
            }
            if consumed == bound.member_count {
                product
            } else {
                0
            }
        }
        _ => 0,
    }
}

/// A PK interval set's structural access selectivity: the single-key interval estimate, or the
/// composite tuple-set walk.
fn pk_set_structural_selectivity(bound: &PkKeySet) -> crate::estimator::Selectivity {
    if bound.tuple.is_empty() {
        estimator_interval_selectivity(&bound.specs, &bound.clip, true, bound.pk_type)
    } else {
        tuple_set_selectivity(
            &bound.tuple,
            bound.member_count,
            true,
            structural_tuple_member_selectivity,
        )
    }
}

/// A tuple-set member's estimated count (estimator.md §8.1): its structurally non-empty estimator
/// disjuncts, or 1 with no set.
fn tuple_member_count(m: &TupleMember) -> i64 {
    let Some(specs) = &m.specs else {
        return 1;
    };
    estimator_interval_terms(specs, m.col_type)
        .iter()
        .filter(|terms| {
            !matches!(
                estimator_range_terms(terms, m.col_type),
                crate::estimator::Selectivity::Zero
            )
        })
        .count() as i64
}

/// A structurally empty member: an impossible equality, a contradictory clip, or a set with no
/// non-empty disjunct.
fn tuple_member_empty(m: &TupleMember) -> bool {
    let eqs: Vec<BoundSrc> = m
        .clip
        .iter()
        .filter(|t| t.op == CmpOp::Eq)
        .map(|t| t.src.clone())
        .collect();
    estimator_equality_sources_impossible(&eqs, m.col_type)
        || (!m.clip.is_empty()
            && matches!(
                estimator_range_terms(&m.clip, m.col_type),
                crate::estimator::Selectivity::Zero
            ))
        || tuple_member_count(m) == 0
}

/// One consumed member's estimate without statistics: equality for an equality-only member, the
/// clipped interval-set estimate for a member with a set, and the clip's range estimate for a final
/// member with no set.
fn structural_tuple_member_selectivity(m: &TupleMember) -> crate::estimator::Selectivity {
    match &m.specs {
        Some(specs) => estimator_interval_selectivity(specs, &m.clip, false, m.col_type),
        None if m.point => crate::estimator::Selectivity::fraction(
            crate::estimator_constants::SELECTIVITY_EQUALITY,
        ),
        None => estimator_range_terms(&m.clip, m.col_type),
    }
}

/// [`structural_tuple_member_selectivity`] refined by the member column's statistics, as a
/// single-key bound is.
fn statistics_tuple_member_selectivity(
    m: &TupleMember,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
) -> crate::estimator::Selectivity {
    match &m.specs {
        Some(specs) => estimator_interval_selectivity_with_statistics(
            specs, &m.clip, false, m.col_type, m.column, rel, catalog,
        ),
        None if m.point => m
            .clip
            .iter()
            .find(|t| t.op == CmpOp::Eq)
            .and_then(|t| {
                statistics_bound_source_selectivity(rel, m.column, CmpOp::Eq, &t.src, catalog)
            })
            .unwrap_or(crate::estimator::Selectivity::fraction(
                crate::estimator_constants::SELECTIVITY_EQUALITY,
            )),
        None => statistics_bound_terms_selectivity(rel, m.column, &m.clip, catalog)
            .unwrap_or_else(|| estimator_range_terms(&m.clip, m.col_type)),
    }
}

/// Estimate a composite-PK or index tuple set (estimator.md §8.1): the execution's member walk over
/// estimated counts; zero if a consumed member is empty; otherwise the AND of member estimates in
/// key order, then — when the key is unique and every one of its `member_count` members is consumed
/// as a point — the OR of K full-key equalities over that, so the rows are min(AND, K).
fn tuple_set_selectivity(
    tuple: &[TupleMember],
    member_count: usize,
    unique: bool,
    member: impl Fn(&TupleMember) -> crate::estimator::Selectivity,
) -> crate::estimator::Selectivity {
    use crate::estimator::Selectivity;
    let mut product = 1i64;
    let mut consumed = 0usize;
    let mut all_points = true;
    for (i, m) in tuple.iter().enumerate() {
        if tuple_member_empty(m) {
            return Selectivity::Zero;
        }
        let count = tuple_member_count(m);
        if i > 0
            && count > 1
            && crate::estimator::sat_mul(product, count) > MAX_KEY_SET_PROBES as i64
        {
            break;
        }
        product = crate::estimator::sat_mul(product, count);
        consumed += 1;
        all_points = all_points && m.point;
    }
    let mut result = member(&tuple[0]);
    for m in &tuple[1..consumed] {
        result = result.and(member(m));
    }
    if unique && all_points && consumed == member_count {
        let parts = (0..product).map(|_| Selectivity::Unique).collect();
        result = result.and(crate::estimator::or_selectivities(parts));
    }
    result
}

fn estimator_interval_selectivity_with_statistics(
    specs: &[IntervalSpec],
    clip: &[BoundTerm],
    unique_points: bool,
    key_type: ScalarType,
    column: usize,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
) -> crate::estimator::Selectivity {
    use crate::estimator::Selectivity;
    let mut parts = Vec::with_capacity(specs.len());
    for terms in estimator_interval_terms(specs, key_type) {
        let structural = estimator_range_terms(&terms, key_type);
        let term = if matches!(structural, Selectivity::Zero) {
            structural
        } else if unique_points
            && !terms.is_empty()
            && terms.iter().all(|term| term.op == CmpOp::Eq)
        {
            Selectivity::Unique
        } else {
            statistics_bound_terms_selectivity(rel, column, &terms, catalog).unwrap_or(structural)
        };
        parts.push(term);
    }
    let mut result = crate::estimator::or_selectivities(parts);
    if !clip.is_empty() {
        result = result.and(
            statistics_bound_terms_selectivity(rel, column, clip, catalog)
                .unwrap_or_else(|| estimator_range_terms(clip, key_type)),
        );
    }
    result
}

fn estimator_candidate_selectivity_with_statistics(
    bound: Option<&ScanBound>,
    identity: &ScanCandidateIdentity,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
    structural: crate::estimator::Selectivity,
) -> crate::estimator::Selectivity {
    let access =
        estimator_access_selectivity_with_statistics(bound, identity, rel, catalog, structural);
    partial_index_scan_selectivity(access, bound, identity, rel, catalog)
}

/// A PARTIAL index holds only its qualifying rows (indexes.md §9), so its scan rows are the access
/// predicate's rows further narrowed by the index predicate (estimator.md §7): each top-level
/// predicate conjunct that reads no column of a key element the access predicate constrains applies
/// its selectivity, in predicate order — refined by the table's column statistics where they apply,
/// else structural, exactly as a WHERE leaf is (statistics.md §6). A conjunct over a constrained
/// column is skipped, since it usually restates the access predicate's own range.
fn partial_index_scan_selectivity(
    access: crate::estimator::Selectivity,
    bound: Option<&ScanBound>,
    identity: &ScanCandidateIdentity,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
) -> crate::estimator::Selectivity {
    use crate::estimator::Selectivity;
    if matches!(access, Selectivity::Zero | Selectivity::Unique) {
        return access;
    }
    let constrained = match bound {
        Some(ScanBound::Index(b)) => b.eq_cols.len() + usize::from(b.range.is_some()),
        Some(ScanBound::IndexSet(b)) => b.tuple.len(),
        // A GiST bound constrains every one of its key columns (gist.md §5.1/§5.2).
        Some(ScanBound::Gist(b)) => b.comps.len(),
        _ => return access,
    };
    let Some(idx) = rel
        .table
        .indexes
        .iter()
        .find(|index| index.name == identity.index_name)
    else {
        return access;
    };
    if idx.predicate.is_none() {
        return access;
    }
    let Ok(rindex) = catalog.resolve_index(rel.table, idx) else {
        return access;
    };
    let Some(pred) = &rindex.predicate else {
        return access;
    };
    let mut read = vec![false; rel.table.columns.len()];
    for key in rindex.keys.iter().take(constrained) {
        match key {
            ResolvedKey::Column(ci) => read[*ci] = true,
            ResolvedKey::Expr(e, ..) => collect_touched(e, 0, &mut read),
        }
    }
    let mut conjuncts = Vec::new();
    estimator_flatten_boolean(pred, true, &mut conjuncts);
    // The predicate reads the table's own columns (offset 0), wherever the relation sits in a join.
    let table_rel = ScopeRel {
        offset: 0,
        ..rel.clone()
    };
    let mut result = access;
    for conjunct in conjuncts {
        let mut touched = vec![false; rel.table.columns.len()];
        collect_touched(conjunct, 0, &mut touched);
        if touched.iter().zip(&read).any(|(t, r)| *t && *r) {
            continue;
        }
        result = result.and(estimator_predicate_selectivity_with_statistics(
            Some(conjunct),
            &table_rel,
            catalog,
        ));
    }
    result
}

fn estimator_access_selectivity_with_statistics(
    bound: Option<&ScanBound>,
    identity: &ScanCandidateIdentity,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
    structural: crate::estimator::Selectivity,
) -> crate::estimator::Selectivity {
    use crate::estimator::Selectivity;
    use crate::estimator_constants::SELECTIVITY_EQUALITY;
    if matches!(structural, Selectivity::Zero | Selectivity::Unique) {
        return structural;
    }
    match bound {
        Some(ScanBound::Pk(bound)) => {
            let mut result = Selectivity::All;
            for eq in &bound.eq_cols {
                let Some(column) = rel
                    .table
                    .columns
                    .iter()
                    .position(|column| column.name == eq.name)
                else {
                    return structural;
                };
                let estimate = eq.srcs.first().and_then(|source| {
                    statistics_bound_source_selectivity(rel, column, CmpOp::Eq, source, catalog)
                });
                result = result
                    .and(estimate.unwrap_or_else(|| Selectivity::fraction(SELECTIVITY_EQUALITY)));
            }
            if let Some(range) = &bound.range {
                let Some(column) = rel
                    .table
                    .columns
                    .iter()
                    .position(|column| column.name == range.name)
                else {
                    return structural;
                };
                result = result.and(
                    statistics_bound_terms_selectivity(rel, column, &range.terms, catalog)
                        .unwrap_or_else(|| estimator_range_terms(&range.terms, range.col_type)),
                );
            }
            result
        }
        Some(ScanBound::Index(bound)) => {
            let Some(index) = rel
                .table
                .indexes
                .iter()
                .find(|index| index.name == identity.index_name)
            else {
                return structural;
            };
            let mut result = Selectivity::All;
            for (position, eq) in bound.eq_cols.iter().enumerate() {
                let Some(column) = index.keys.get(position).and_then(IndexKey::as_column) else {
                    result = result.and(Selectivity::fraction(SELECTIVITY_EQUALITY));
                    continue;
                };
                let estimate = eq.srcs.first().and_then(|source| {
                    statistics_bound_source_selectivity(rel, column, CmpOp::Eq, source, catalog)
                });
                result = result
                    .and(estimate.unwrap_or_else(|| Selectivity::fraction(SELECTIVITY_EQUALITY)));
            }
            if let Some(range) = &bound.range {
                let Some(column) = index
                    .keys
                    .get(bound.eq_cols.len())
                    .and_then(IndexKey::as_column)
                else {
                    return result.and(estimator_range_terms(&range.terms, range.col_type));
                };
                result = result.and(
                    statistics_bound_terms_selectivity(rel, column, &range.terms, catalog)
                        .unwrap_or_else(|| estimator_range_terms(&range.terms, range.col_type)),
                );
            }
            result
        }
        Some(ScanBound::PkSet(bound)) if !bound.tuple.is_empty() => {
            tuple_set_selectivity(&bound.tuple, bound.member_count, true, |m| {
                statistics_tuple_member_selectivity(m, rel, catalog)
            })
        }
        Some(ScanBound::PkSet(bound)) => {
            let Some(column) = rel.table.primary_key_index() else {
                return structural;
            };
            estimator_interval_selectivity_with_statistics(
                &bound.specs,
                &bound.clip,
                true,
                bound.pk_type,
                column,
                rel,
                catalog,
            )
        }
        Some(ScanBound::IndexSet(bound)) => {
            let Some(index) = rel
                .table
                .indexes
                .iter()
                .find(|index| index.name == identity.index_name)
            else {
                return structural;
            };
            let Some(column) = index.keys.first().and_then(IndexKey::as_column) else {
                return structural;
            };
            if bound.tuple.len() > 1 {
                return tuple_set_selectivity(&bound.tuple, bound.slots.len(), index.unique, |m| {
                    statistics_tuple_member_selectivity(m, rel, catalog)
                });
            }
            let lead = &bound.tuple[0];
            estimator_interval_selectivity_with_statistics(
                lead.specs.as_deref().unwrap_or_default(),
                &lead.clip,
                index.unique && index.keys.len() == 1,
                lead.col_type,
                column,
                rel,
                catalog,
            )
        }
        _ => structural,
    }
}

pub(crate) fn estimator_operator_nodes(expr: Option<&RExpr>) -> i64 {
    use crate::estimator::sat_add;
    let Some(expr) = expr else { return 0 };
    let children: i64 = match expr {
        RExpr::Column(_)
        | RExpr::OuterColumn { .. }
        | RExpr::Param(_)
        | RExpr::ConstInt(..)
        | RExpr::ConstBool(_)
        | RExpr::ConstText(_)
        | RExpr::ConstBpchar(_)
        | RExpr::ConstDecimal(_)
        | RExpr::ConstFloat32(_)
        | RExpr::ConstFloat64(_)
        | RExpr::ConstEnum(_)
        | RExpr::ConstHost(_)
        | RExpr::ConstJsonPath(_)
        | RExpr::ConstJson(_)
        | RExpr::ConstJsonb(_)
        | RExpr::ConstTimestamp(_)
        | RExpr::ConstTimestamptz(_)
        | RExpr::ConstTime(_)
        | RExpr::ConstDate(_)
        | RExpr::ConstInterval(_)
        | RExpr::ConstArray(_)
        | RExpr::ConstRange(_)
        | RExpr::DateClock { .. }
        | RExpr::ConstNull => return 0,
        // An `IN` subquery that already ran counts as its folded list (one per value).
        RExpr::InitPlan { slot, lhs } if init_in_list(slot).is_some() => sat_add(
            estimator_operator_nodes(lhs.as_deref()),
            init_in_list(slot).map_or(0, |l| l.len() as i64),
        ),
        RExpr::Subquery { lhs, .. } | RExpr::InitPlan { lhs, .. } => {
            estimator_operator_nodes(lhs.as_deref())
        }
        // A folded IN list charges one operator_eval per value, and a quantified comparison one per
        // element it compares (cost.md §3); the estimator counts them when the elements are known.
        RExpr::InValues { lhs, list, .. } => {
            sat_add(estimator_operator_nodes(Some(lhs)), list.len() as i64)
        }
        RExpr::Quantified { lhs, array, .. } => sat_add(
            sat_add(
                estimator_operator_nodes(Some(lhs)),
                estimator_operator_nodes(Some(array)),
            ),
            estimator_known_array_len(array).unwrap_or(0),
        ),
        RExpr::WidthBucketArray {
            operand: lhs,
            thresholds: array,
            ..
        }
        | RExpr::Arith {
            lhs, rhs: array, ..
        }
        | RExpr::Compare {
            lhs, rhs: array, ..
        }
        | RExpr::Distinct {
            lhs, rhs: array, ..
        }
        | RExpr::Like {
            lhs, rhs: array, ..
        }
        | RExpr::Regex {
            lhs, rhs: array, ..
        } => sat_add(
            estimator_operator_nodes(Some(lhs)),
            estimator_operator_nodes(Some(array)),
        ),
        RExpr::And(lhs, rhs, _) | RExpr::Or(lhs, rhs, _) => {
            // A left-deep AND / OR chain (an IN list's desugar, grammar.md §20) is summed along
            // its left spine iteratively, not by recursing into each lhs, so the stack does not
            // grow with the chain (cost.md §7f); the saturating sum is the same.
            let is_and = matches!(expr, RExpr::And(..));
            let mut total = estimator_operator_nodes(Some(rhs));
            let mut spine: &RExpr = lhs;
            loop {
                let (l, r) = match spine {
                    RExpr::And(l, r, _) if is_and => (l, r),
                    RExpr::Or(l, r, _) if !is_and => (l, r),
                    _ => break,
                };
                total = sat_add(total, sat_add(1, estimator_operator_nodes(Some(r))));
                spine = l;
            }
            sat_add(total, estimator_operator_nodes(Some(spine)))
        }
        // The chain's `n − 1` OR nodes (this one is counted below) and every operand.
        RExpr::InList(operands) => operands
            .iter()
            .fold((operands.len() as i64).saturating_sub(2), |total, o| {
                sat_add(total, estimator_operator_nodes(Some(o)))
            }),
        RExpr::Cast { inner, .. }
        | RExpr::ArrayCast { inner, .. }
        | RExpr::CompositeCast { inner, .. }
        | RExpr::RowFloat { inner, .. }
        | RExpr::DomainCoerce { inner, .. }
        | RExpr::AssignCoerce { inner, .. }
        | RExpr::HostTypmod { inner, .. }
        | RExpr::DateConvert { inner, .. } => estimator_operator_nodes(Some(inner)),
        RExpr::Neg { operand, .. }
        | RExpr::IsNull { operand, .. }
        | RExpr::IsJson { operand, .. }
        | RExpr::IsBoolean { operand, .. }
        | RExpr::JsonCtor { operand, .. } => estimator_operator_nodes(Some(operand)),
        RExpr::Not(child, _) => estimator_operator_nodes(Some(child)),
        RExpr::Casing { arg, .. } => estimator_operator_nodes(Some(arg)),
        RExpr::AtTimeZone { zone, value, .. } => sat_add(
            estimator_operator_nodes(Some(zone)),
            estimator_operator_nodes(Some(value)),
        ),
        RExpr::DateTrunc {
            unit, value, zone, ..
        } => sat_add(
            sat_add(
                estimator_operator_nodes(Some(unit)),
                estimator_operator_nodes(Some(value)),
            ),
            estimator_operator_nodes(zone.as_deref()),
        ),
        RExpr::Extract { value, .. } => estimator_operator_nodes(Some(value)),
        RExpr::JsonGet { base, arg, .. }
        | RExpr::JsonHasKey { base, arg, .. }
        | RExpr::JsonDelete { base, arg, .. } => sat_add(
            estimator_operator_nodes(Some(base)),
            estimator_operator_nodes(Some(arg)),
        ),
        RExpr::JsonContains { a, b } | RExpr::JsonConcat { a, b } => sat_add(
            estimator_operator_nodes(Some(a)),
            estimator_operator_nodes(Some(b)),
        ),
        RExpr::Case { arms, els, .. } => arms.iter().fold(
            estimator_operator_nodes(Some(els)),
            |total, (condition, result)| {
                sat_add(
                    total,
                    sat_add(
                        estimator_operator_nodes(Some(condition)),
                        estimator_operator_nodes(Some(result)),
                    ),
                )
            },
        ),
        RExpr::Coalesce { args, .. }
        | RExpr::GreatestLeast { args, .. }
        | RExpr::NullIf { args, .. }
        | RExpr::ScalarFunc { args, .. }
        | RExpr::EnumFunc { args, .. }
        | RExpr::HostFunc { args, .. }
        | RExpr::ArrayFunc { args, .. }
        | RExpr::RangeFunc { args, .. }
        | RExpr::RegexFunc { args, .. }
        | RExpr::RangeCtor { args, .. }
        | RExpr::RangeOp { args, .. }
        | RExpr::RangeSetOp { args, .. }
        | RExpr::Variadic { args, .. }
        | RExpr::JsonBuild { args, .. }
        | RExpr::JsonSetInsert { args, .. }
        | RExpr::JsonObjectFromArrays { args, .. }
        | RExpr::JsonImage { args, .. }
        | RExpr::JsonPathFn { args, .. } => args.iter().fold(0, |total, arg| {
            sat_add(total, estimator_operator_nodes(Some(arg)))
        }),
        RExpr::JsonSqlFn {
            ctx,
            path,
            passing,
            on_empty_default,
            on_error_default,
            ..
        } => passing
            .iter()
            .chain(on_empty_default.as_deref())
            .chain(on_error_default.as_deref())
            .fold(
                sat_add(
                    estimator_operator_nodes(Some(ctx)),
                    estimator_operator_nodes(Some(path)),
                ),
                |total, p| sat_add(total, estimator_operator_nodes(Some(p))),
            ),
        RExpr::Row(fields) | RExpr::Array { elems: fields, .. } => {
            fields.iter().fold(0, |total, field| {
                sat_add(total, estimator_operator_nodes(Some(field)))
            })
        }
        RExpr::Field { base, .. } => estimator_operator_nodes(Some(base)),
        RExpr::Subscript {
            base, subscripts, ..
        } => subscripts
            .iter()
            .flat_map(subscript_bounds)
            .fold(estimator_operator_nodes(Some(base)), |total, bound| {
                sat_add(total, estimator_operator_nodes(Some(bound)))
            }),
    };
    // A host call charges its declared cost in place of one operator_eval (cost.md §6 design (a)),
    // so the estimate counts that, as the runtime meter does (estimator.md §2,
    // builtin-registration.md §3.3 item 5).
    let own = match expr {
        RExpr::HostFunc { cost, .. } => *cost,
        _ => 1,
    };
    sat_add(own, children)
}

/// Direct resolved-expression children in deterministic evaluation-tree order. P5 uses this to
/// find hidden scalar subplans without teaching the estimator a second expression layout.
pub(crate) fn estimator_expression_children(expr: &RExpr) -> Vec<&RExpr> {
    match expr {
        RExpr::Subquery { lhs, .. } | RExpr::InitPlan { lhs, .. } => {
            lhs.iter().map(Box::as_ref).collect()
        }
        RExpr::InValues { lhs, .. } => vec![lhs],
        RExpr::Quantified { lhs, array, .. }
        | RExpr::WidthBucketArray {
            operand: lhs,
            thresholds: array,
            ..
        }
        | RExpr::Arith {
            lhs, rhs: array, ..
        }
        | RExpr::Compare {
            lhs, rhs: array, ..
        }
        | RExpr::Distinct {
            lhs, rhs: array, ..
        }
        | RExpr::Like {
            lhs, rhs: array, ..
        }
        | RExpr::Regex {
            lhs, rhs: array, ..
        }
        | RExpr::And(lhs, array, _)
        | RExpr::Or(lhs, array, _) => vec![lhs, array],
        RExpr::Cast { inner, .. }
        | RExpr::ArrayCast { inner, .. }
        | RExpr::CompositeCast { inner, .. }
        | RExpr::RowFloat { inner, .. }
        | RExpr::DomainCoerce { inner, .. }
        | RExpr::AssignCoerce { inner, .. }
        | RExpr::HostTypmod { inner, .. }
        | RExpr::DateConvert { inner, .. } => vec![inner],
        RExpr::Neg { operand, .. }
        | RExpr::IsNull { operand, .. }
        | RExpr::IsJson { operand, .. }
        | RExpr::IsBoolean { operand, .. }
        | RExpr::JsonCtor { operand, .. } => vec![operand],
        RExpr::Not(child, _) => vec![child],
        RExpr::Casing { arg, .. } => vec![arg],
        RExpr::AtTimeZone { zone, value, .. } => vec![zone, value],
        RExpr::DateTrunc {
            unit, value, zone, ..
        } => {
            let mut children = vec![unit.as_ref(), value.as_ref()];
            children.extend(zone.iter().map(Box::as_ref));
            children
        }
        RExpr::Extract { value, .. } => vec![value],
        RExpr::JsonGet { base, arg, .. }
        | RExpr::JsonHasKey { base, arg, .. }
        | RExpr::JsonDelete { base, arg, .. } => vec![base, arg],
        RExpr::JsonContains { a, b } | RExpr::JsonConcat { a, b } => vec![a, b],
        RExpr::Case { arms, els, .. } => {
            let mut children = Vec::with_capacity(1 + arms.len() * 2);
            for (condition, result) in arms {
                children.push(condition);
                children.push(result);
            }
            children.push(els);
            children
        }
        RExpr::Coalesce { args, .. }
        | RExpr::GreatestLeast { args, .. }
        | RExpr::NullIf { args, .. }
        | RExpr::ScalarFunc { args, .. }
        | RExpr::EnumFunc { args, .. }
        | RExpr::HostFunc { args, .. }
        | RExpr::ArrayFunc { args, .. }
        | RExpr::RangeFunc { args, .. }
        | RExpr::RegexFunc { args, .. }
        | RExpr::RangeCtor { args, .. }
        | RExpr::RangeOp { args, .. }
        | RExpr::RangeSetOp { args, .. }
        | RExpr::Variadic { args, .. }
        | RExpr::JsonBuild { args, .. }
        | RExpr::JsonSetInsert { args, .. }
        | RExpr::JsonObjectFromArrays { args, .. }
        | RExpr::JsonImage { args, .. }
        | RExpr::JsonPathFn { args, .. } => args.iter().collect(),
        RExpr::JsonSqlFn {
            ctx,
            path,
            passing,
            on_empty_default,
            on_error_default,
            ..
        } => {
            let mut children = vec![ctx.as_ref(), path.as_ref()];
            children.extend(passing);
            children.extend(on_empty_default.as_deref());
            children.extend(on_error_default.as_deref());
            children
        }
        RExpr::Row(fields) | RExpr::Array { elems: fields, .. } | RExpr::InList(fields) => {
            fields.iter().collect()
        }
        RExpr::Field { base, .. } => vec![base],
        RExpr::Subscript {
            base, subscripts, ..
        } => {
            let mut children = vec![base.as_ref()];
            for subscript in subscripts {
                match subscript {
                    RSubscript::Index(index) => children.push(index),
                    RSubscript::Slice { lower, upper } => {
                        children.extend(lower.iter().map(Box::as_ref));
                        children.extend(upper.iter().map(Box::as_ref));
                    }
                }
            }
            children
        }
        RExpr::Column(_)
        | RExpr::OuterColumn { .. }
        | RExpr::Param(_)
        | RExpr::ConstInt(..)
        | RExpr::ConstBool(_)
        | RExpr::ConstText(_)
        | RExpr::ConstBpchar(_)
        | RExpr::ConstDecimal(_)
        | RExpr::ConstFloat32(_)
        | RExpr::ConstFloat64(_)
        | RExpr::ConstEnum(_)
        | RExpr::ConstHost(_)
        | RExpr::ConstJsonPath(_)
        | RExpr::ConstJson(_)
        | RExpr::ConstJsonb(_)
        | RExpr::ConstTimestamp(_)
        | RExpr::ConstTimestamptz(_)
        | RExpr::ConstTime(_)
        | RExpr::ConstDate(_)
        | RExpr::ConstInterval(_)
        | RExpr::ConstArray(_)
        | RExpr::ConstRange(_)
        | RExpr::DateClock { .. }
        | RExpr::ConstNull => Vec::new(),
    }
}

pub(crate) fn estimator_clamp_pages(rows: i64, nodes: i64, height: i64) -> i64 {
    if rows == 0 || nodes == 0 {
        0
    } else {
        rows.max(height).min(nodes)
    }
}

/// A GIN candidate's `(scan rows, gin_entry, index pages)` from its column's term statistics
/// (statistics.md §6.1), or `None` when the access-method default applies.
pub(super) fn gin_candidate_term_estimate(
    bound: Option<&ScanBound>,
    residual: Option<&RExpr>,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
) -> Option<(i64, i64, i64)> {
    let Some(ScanBound::Gin(bound)) = bound else {
        return None;
    };
    if !bound.and_cols.is_empty() {
        return gin_combined_term_estimate(bound, residual?, rel, catalog);
    }
    // A single-conjunct bound is one arm on its own index and column.
    let arms: Vec<(GinArm, &RExpr)> = if bound.or_arms.is_empty() {
        let (strategy, operand) = gin_match(residual?, bound.col_global, &bound.opclass)?;
        if strategy != bound.strategy {
            return None;
        }
        let arm = GinArm {
            strategy,
            name_key: bound.name_key.clone(),
            opclass: bound.opclass.clone(),
            col_global: bound.col_global,
            tag: bound.tag,
        };
        vec![(arm, operand)]
    } else {
        // A disjunctive bound (gin.md §6.3) prices every arm on its own column and sums them (the
        // OR rule's disjoint-union upper estimate, estimator.md §7.1); any arm without a term
        // estimate keeps the structural default for the whole bound.
        let or = gin_or_match_arms(residual?, &bound.or_arms)?;
        gin_or_arms(or)
            .into_iter()
            .zip(&bound.or_arms)
            .map(|(d, arm)| {
                let (_, operand) = gin_match(d, arm.col_global, &arm.opclass)?;
                Some((arm.clone(), operand))
            })
            .collect::<Option<_>>()?
    };
    let mut rows = 0i64;
    // Per distinct index, in first-arm order: its arms' summed entries and its total occurrences.
    let mut per_index: Vec<(String, i64, i64)> = Vec::new();
    let mut columns: Vec<usize> = Vec::new();
    for (arm, operand) in &arms {
        let column = arm.col_global.checked_sub(rel.offset)?;
        let e = statistics_gin_estimate(rel, column, &arm.opclass, arm.strategy, operand, catalog)?;
        rows = rows.saturating_add(e.rows);
        if !columns.contains(&column) {
            columns.push(column);
        }
        match per_index
            .iter_mut()
            .find(|(name, _, _)| *name == arm.name_key)
        {
            Some(entry) => entry.1 = entry.1.saturating_add(e.entries),
            None => {
                // A multi-column index's entries span every key column (gin.md §4.4): its total is
                // the sum of each column's term occurrences (a column without term facts
                // contributes none).
                let total = if arm.tag.is_some() {
                    rel.table
                        .indexes
                        .iter()
                        .find(|idx| idx.name == arm.name_key)
                        .and_then(IndexDef::column_ordinals)
                        .map_or(e.total_entries, |cols| {
                            cols.iter().fold(0i64, |acc, &c| {
                                crate::estimator::sat_add(
                                    acc,
                                    statistics_gin_total_entries(rel, c, catalog).unwrap_or(0),
                                )
                            })
                        })
                } else {
                    e.total_entries
                };
                per_index.push((arm.name_key.clone(), e.entries, total));
            }
        }
    }
    if !bound.or_arms.is_empty() {
        // The union holds at most every non-NULL row of the arms' columns, and the table's rows.
        let mut cap = 0i64;
        for &column in &columns {
            cap = cap.saturating_add(current_column_statistics(rel, column, catalog)?.nonnull_rows);
        }
        if columns.len() > 1 {
            let table_rows = catalog
                .store_scoped(rel.db.as_deref(), &rel.table.name)
                .count()
                .unwrap_or(0) as i64;
            cap = cap.min(table_rows);
        }
        rows = rows.min(cap);
    }
    let mut entries = 0i64;
    let mut pages = 0i64;
    for (name, index_entries, total) in &per_index {
        entries = entries.saturating_add(*index_entries);
        let index = catalog
            .relation_snap(rel.db.as_deref(), &rel.table.name)
            .index_store(name);
        let (nodes, height) = (index.node_count() as i64, index.height() as i64);
        pages = pages.saturating_add(estimator_clamp_pages(
            statistics_scale(nodes, *index_entries, (*total).max(1)),
            nodes,
            height,
        ));
    }
    Some((rows, entries, pages))
}

/// A combined multi-column bound's term estimate (gin.md §4.4, statistics.md §6.1): its key columns'
/// estimates folded in key order like a term tree's AND node — the first column's rows and entries,
/// then each later column adds its entries and scales the rows by its `rows / N` — or `None` when any
/// column has no term estimate. Pages scale the summed entries over the index's total occurrences.
fn gin_combined_term_estimate(
    bound: &GinBound,
    filter: &RExpr,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
) -> Option<(i64, i64, i64)> {
    let mut folded: Option<(i64, i64)> = None;

    for col in &bound.and_cols {
        let (strategy, operand) = gin_match(filter, col.col_global, &col.opclass)?;
        if strategy != col.strategy {
            return None;
        }
        let column = col.col_global.checked_sub(rel.offset)?;
        let e = statistics_gin_estimate(rel, column, &col.opclass, strategy, operand, catalog)?;
        let n = current_column_statistics(rel, column, catalog)?.rows;
        folded = Some(match folded {
            None => (e.rows, e.entries),
            Some((rows, entries)) => (
                statistics_scale(rows, e.rows, n),
                crate::estimator::sat_add(entries, e.entries),
            ),
        });
    }
    let (rows, entries) = folded?;
    let total = rel
        .table
        .indexes
        .iter()
        .find(|idx| idx.name == bound.name_key)
        .and_then(IndexDef::column_ordinals)
        .map_or(0, |cols| {
            cols.iter().fold(0i64, |acc, &c| {
                crate::estimator::sat_add(
                    acc,
                    statistics_gin_total_entries(rel, c, catalog).unwrap_or(0),
                )
            })
        });
    let index = catalog
        .relation_snap(rel.db.as_deref(), &rel.table.name)
        .index_store(&bound.name_key);
    let (nodes, height) = (index.node_count() as i64, index.height() as i64);
    let pages = estimator_clamp_pages(
        statistics_scale(nodes, entries, total.max(1)),
        nodes,
        height,
    );
    Some((rows, entries, pages))
}

/// A GIN bound's structural index pages (gin.md §6.3, estimator.md §8.1): for each distinct index it
/// reads, in first-arm order, `selectivity` applied to that index's node count and clamped to
/// `[height, node_count]`, summed with saturation.
pub(crate) fn gin_structural_pages(
    bound: &GinBound,
    selectivity: &crate::estimator::Selectivity,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
) -> i64 {
    bound.index_names().into_iter().fold(0i64, |acc, name| {
        let index = catalog
            .relation_snap(rel.db.as_deref(), &rel.table.name)
            .index_store(name);
        let (nodes, height) = (index.node_count() as i64, index.height() as i64);
        acc.saturating_add(estimator_clamp_pages(
            crate::estimator::estimate_rows(selectivity, nodes),
            nodes,
            height,
        ))
    })
}

/// Whether a candidate's access predicate selects no row before any statistic (estimator.md
/// §9.1): its structural selectivity is zero (a contradiction, a NULL or out-of-range equality), or
/// it is a PK interval set whose readable sources build no interval. Such a candidate reads nothing
/// at run time.
pub(crate) fn candidate_provably_empty(
    bound: Option<&ScanBound>,
    identity: &ScanCandidateIdentity,
    rel: &ScopeRel<'_>,
) -> bool {
    let structural = estimator_candidate_selectivity(bound, identity, rel);
    access_empty(bound, &structural)
}

fn access_empty(bound: Option<&ScanBound>, structural: &crate::estimator::Selectivity) -> bool {
    if let Some(ScanBound::PkSet(ks)) = bound
        && readable_key_set_intervals(ks).is_some_and(|intervals| intervals.is_empty())
    {
        return true;
    }
    matches!(structural, crate::estimator::Selectivity::Zero)
}

pub(crate) fn estimate_scan_candidates(
    candidates: &[ScanCandidate<'_>],
    rel: &ScopeRel<'_>,
    catalog: &Engine,
    produces_rows: bool,
) -> Vec<crate::estimator::CandidateEstimate> {
    estimate_scan_inventory(candidates, rel, catalog, produces_rows).paths
}

/// Facts for the current search. Only the per-path estimates survive it.
pub(super) struct ScanInventoryEstimates {
    pub paths: Vec<crate::estimator::CandidateEstimate>,
    pub population: i64,
    pub filter: Option<crate::estimator::Selectivity>,
}

pub(super) fn estimate_scan_inventory(
    candidates: &[ScanCandidate<'_>],
    rel: &ScopeRel<'_>,
    catalog: &Engine,
    produces_rows: bool,
) -> ScanInventoryEstimates {
    use crate::estimator::{CandidateInputs, estimate_candidate, estimate_rows};
    let store = catalog.store_scoped(rel.db.as_deref(), &rel.table.name);
    let row_count = store.count().unwrap_or(0);
    let selectivities: Vec<_> = candidates
        .iter()
        .map(|candidate| {
            let bound = candidate.bound.as_ref();
            let structural = estimator_candidate_selectivity(bound, &candidate.identity, rel);
            let empty = access_empty(bound, &structural);
            let selectivity = estimator_candidate_selectivity_with_statistics(
                bound,
                &candidate.identity,
                rel,
                catalog,
                structural,
            );
            (selectivity, empty)
        })
        .collect();
    // A zero inferred from one access is an inventory shortcut. No estimate
    // of the complete WHERE was made in that case (estimator.md §9.1).
    let filter = if selectivities
        .iter()
        .any(|(selectivity, _)| matches!(selectivity, crate::estimator::Selectivity::Zero))
    {
        None
    } else {
        Some(estimator_predicate_selectivity_with_statistics(
            candidates.first().and_then(|c| c.residual),
            rel,
            catalog,
        ))
    };
    let output_rows = filter
        .as_ref()
        .map_or(0, |sel| estimate_rows(sel, row_count));
    let table_height = store.height() as i64;
    let filter_nodes = estimator_operator_nodes(candidates.first().and_then(|c| c.residual));
    let paths = candidates
        .iter()
        .zip(selectivities)
        .map(|(candidate, (selectivity, empty))| {
            let kind = candidate.identity.kind;
            let scan_rows = estimate_rows(&selectivity, row_count);
            let (access_nodes, access_height) = match candidate.identity.kind {
                ScanCandidateKind::Btree | ScanCandidateKind::IndexInterval => {
                    let index = catalog
                        .relation_snap(rel.db.as_deref(), &rel.table.name)
                        .index_store(&candidate.identity.index_name);
                    (index.node_count() as i64, index.height() as i64)
                }
                _ => (store.node_count() as i64, table_height),
            };
            let access_pages = if candidate.identity.kind == ScanCandidateKind::Full {
                access_nodes
            } else if let Some(ScanBound::Gin(bound)) = &candidate.bound {
                gin_structural_pages(bound, &selectivity, rel, catalog)
            } else {
                estimator_clamp_pages(
                    estimate_rows(&selectivity, access_nodes),
                    access_nodes,
                    access_height,
                )
            };
            let access_work = match candidate.identity.kind {
                ScanCandidateKind::Gin => scan_rows,
                ScanCandidateKind::Gist => access_pages
                    .saturating_mul(crate::estimator_constants::DEFAULT_GIST_NODE_ENTRIES)
                    .min(row_count),
                _ => 0,
            };
            let (scan_rows, access_work, access_pages) = gin_candidate_term_estimate(
                candidate.bound.as_ref(),
                candidate.residual,
                rel,
                catalog,
            )
            .unwrap_or((scan_rows, access_work, access_pages));
            let mut estimate = estimate_candidate(CandidateInputs {
                kind,
                scan_rows,
                output_rows,
                access_pages,
                table_height,
                filter_nodes,
                access_work,
                point_probes: pk_point_probes(candidate.bound.as_ref(), table_height),
                produces_rows,
            });
            estimate.empty = empty;
            estimate
        })
        .collect();
    ScanInventoryEstimates {
        paths,
        population: row_count,
        filter,
    }
}

/// Estimate the access work owned by one already-selected scan. This keeps P5 observational: it
/// reads the legacy physical choice and never feeds an estimate back into selection.
pub(crate) fn estimate_selected_scan(
    bound: Option<&ScanBound>,
    residual: Option<&RExpr>,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
) -> crate::estimator::PlanEstimate {
    let (access, population) = estimate_selected_access(bound, residual, rel, catalog);
    candidate_scan(&access, population, bound, false)
}

pub(super) fn estimate_selected_access(
    bound: Option<&ScanBound>,
    residual: Option<&RExpr>,
    rel: &ScopeRel<'_>,
    catalog: &Engine,
) -> (crate::estimator::CandidateEstimate, i64) {
    use crate::estimator::{CandidateInputs, estimate_candidate, estimate_rows};

    let (kind, index_name) = match bound {
        None => (ScanCandidateKind::Full, ""),
        Some(ScanBound::Pk(_)) => (ScanCandidateKind::Pk, ""),
        Some(ScanBound::Index(bound)) => (ScanCandidateKind::Btree, bound.name_key.as_str()),
        Some(ScanBound::Gist(bound)) => (ScanCandidateKind::Gist, bound.name_key.as_str()),
        Some(ScanBound::Gin(bound)) => (ScanCandidateKind::Gin, bound.name_key.as_str()),
        Some(ScanBound::PkSet(_)) => (ScanCandidateKind::PkInterval, ""),
        Some(ScanBound::IndexSet(bound)) => {
            (ScanCandidateKind::IndexInterval, bound.name_key.as_str())
        }
    };
    let store = catalog.store_scoped(rel.db.as_deref(), &rel.table.name);
    let row_count = store.count().unwrap_or(0);
    let identity = ScanCandidateIdentity {
        kind,
        index_name: index_name.to_string(),
    };
    let structural = estimator_candidate_selectivity(bound, &identity, rel);
    let access_selectivity =
        estimator_candidate_selectivity_with_statistics(bound, &identity, rel, catalog, structural);
    // The selected scan falls back to structural work for an unconstrained estimate.
    let access_selectivity =
        if bound.is_some() && matches!(access_selectivity, crate::estimator::Selectivity::All) {
            estimator_candidate_selectivity(bound, &identity, rel)
        } else {
            access_selectivity
        };
    let scan_rows = estimate_rows(&access_selectivity, row_count);
    let output_rows = if matches!(access_selectivity, crate::estimator::Selectivity::Zero) {
        0
    } else {
        estimate_rows(
            &estimator_predicate_selectivity_with_statistics(residual, rel, catalog),
            row_count,
        )
    };
    let table_height = store.height() as i64;
    let (access_nodes, access_height) = match kind {
        ScanCandidateKind::Btree | ScanCandidateKind::IndexInterval => {
            let index = catalog
                .relation_snap(rel.db.as_deref(), &rel.table.name)
                .index_store(index_name);
            (index.node_count() as i64, index.height() as i64)
        }
        _ => (store.node_count() as i64, table_height),
    };
    let access_pages = if kind == ScanCandidateKind::Full {
        access_nodes
    } else if let Some(ScanBound::Gin(bound)) = bound {
        gin_structural_pages(bound, &access_selectivity, rel, catalog)
    } else {
        estimator_clamp_pages(
            estimate_rows(&access_selectivity, access_nodes),
            access_nodes,
            access_height,
        )
    };
    let (scan_rows, access_pages) = if matches!(bound, Some(ScanBound::Index(b)) if b.endpoint.is_some())
    {
        (scan_rows.min(1), access_height)
    } else {
        (scan_rows, access_pages)
    };
    let access_work = match kind {
        ScanCandidateKind::Gin => scan_rows,
        ScanCandidateKind::Gist => access_pages
            .saturating_mul(crate::estimator_constants::DEFAULT_GIST_NODE_ENTRIES)
            .min(row_count),
        _ => 0,
    };
    let (scan_rows, access_work, access_pages) = gin_candidate_term_estimate(
        bound, residual, rel, catalog,
    )
    .unwrap_or((scan_rows, access_work, access_pages));
    let candidate = estimate_candidate(CandidateInputs {
        kind,
        scan_rows,
        output_rows,
        access_pages,
        table_height,
        filter_nodes: estimator_operator_nodes(residual),
        access_work,
        point_probes: pk_point_probes(bound, table_height),
        produces_rows: false,
    });
    // The candidate path's provably-empty check reads the set's sources even when a one-leaf tree
    // skips the point count; read them here too, so a probe frame records the same parameter reads.
    if let Some(ScanBound::PkSet(ks)) = bound {
        let _ = readable_key_set_intervals(ks);
    }
    (candidate, row_count)
}

/// Apply the physical consumer to the original access estimate, both
/// for a cached trial and a freshly estimated selected scan.
pub(super) fn candidate_scan(
    candidate: &crate::estimator::CandidateEstimate,
    logical_rows: i64,
    bound: Option<&ScanBound>,
    covered: bool,
) -> crate::estimator::PlanEstimate {
    use crate::estimator_constants::*;
    let mut units = candidate.units;
    units[UNIT_OPERATOR_EVAL] = 0;
    units[UNIT_ROW_PRODUCED] = 0;
    let rows = units[UNIT_STORAGE_ROW_READ];
    let count_only = matches!(bound, Some(ScanBound::Index(b)) if b.count_only);
    if count_only || covered {
        units[UNIT_PAGE_READ] = candidate.access_pages;
        units[UNIT_INDEX_FETCH] = 0;
        if count_only {
            units[UNIT_STORAGE_ROW_READ] = rows.saturating_add(31) / 32;
        } else {
            units[UNIT_INDEX_COVER] = rows;
        }
    }
    crate::estimator::PlanEstimate {
        rows,
        logical_rows,
        units,
    }
}

fn candidate_index(
    candidates: &[ScanCandidate<'_>],
    kind: ScanCandidateKind,
    name: Option<&str>,
) -> Option<usize> {
    candidates.iter().position(|candidate| {
        candidate.identity.kind == kind
            && name.is_none_or(|name| candidate.identity.index_name == name)
    })
}

fn legacy_scan_candidate_index(candidates: &[ScanCandidate<'_>]) -> Option<usize> {
    if let Some(i) = candidate_index(candidates, ScanCandidateKind::PkInterval, None) {
        // A composite-PK tuple set is always contained in the contiguous PK bound, so it replaces it.
        if matches!(&candidates[i].bound, Some(ScanBound::PkSet(set)) if !set.clip.is_empty() || !set.tuple.is_empty())
        {
            return Some(i);
        }
    }
    if let Some(i) = candidate_index(candidates, ScanCandidateKind::Pk, None) {
        return Some(i);
    }
    for (i, candidate) in candidates.iter().enumerate() {
        if candidate.identity.kind != ScanCandidateKind::Btree {
            continue;
        }
        if let Some(set_i) = candidate_index(
            candidates,
            ScanCandidateKind::IndexInterval,
            Some(&candidate.identity.index_name),
        ) {
            // A same-index set with a clipped leading set, or one consuming more than the leading
            // column, is contained in the contiguous bound, so it replaces it.
            if matches!(&candidates[set_i].bound, Some(ScanBound::IndexSet(set)) if !set.tuple[0].clip.is_empty() || set.tuple.len() > 1)
            {
                return Some(set_i);
            }
        }
        return Some(i);
    }
    for kind in [
        ScanCandidateKind::Gist,
        ScanCandidateKind::Gin,
        ScanCandidateKind::PkInterval,
        ScanCandidateKind::IndexInterval,
    ] {
        if let Some(i) = candidate_index(candidates, kind, None) {
            return Some(i);
        }
    }
    candidate_index(candidates, ScanCandidateKind::Full, None)
}

/// Reproduce the pre-P3 fixed SELECT policy exactly for the barrier shapes that have not moved to
/// cost selection. This order deliberately differs from the canonical cost-tie order for clipped
/// same-key interval sets.
pub(crate) fn select_legacy_scan_candidate(
    mut candidates: Vec<ScanCandidate<'_>>,
) -> Option<ScanBound> {
    let winner = legacy_scan_candidate_index(&candidates)?;
    candidates[winner].bound.take()
}

/// Select the lowest base-access estimate across the complete P3 inventory. P6b's whole-pipeline
/// rule subsequently recomputes the eligible single-relation winner after composing ordering and
/// LIMIT/OFFSET. Retaining the first equal-cost entry applies canonical kind/name order.
pub(crate) fn select_costed_scan_candidate(
    mut candidates: Vec<ScanCandidate<'_>>,
    estimates: &[crate::estimator::CandidateEstimate],
) -> Option<ScanBound> {
    if candidates.is_empty() || candidates.len() != estimates.len() {
        return select_legacy_scan_candidate(candidates);
    }
    let mut winner: Option<usize> = None;
    for (i, _) in candidates.iter().enumerate() {
        // An exact tie goes to a provably empty access path, which reads nothing (estimator.md
        // §9.1).
        if winner.is_none_or(|prior| {
            estimates[i].cost < estimates[prior].cost
                || (estimates[i].cost == estimates[prior].cost
                    && estimates[i].empty
                    && !estimates[prior].empty)
        }) {
            winner = Some(i);
        }
    }
    winner.and_then(|i| candidates[i].bound.take())
}

/// The scan-order property consumed by the current ORDER BY rules. Full, PK, PK-interval, and
/// normalized GIN/GiST paths emit table storage-key order; B-tree and index-interval paths emit a
/// named secondary-index order instead.
pub(crate) fn scan_bound_has_storage_order(bound: Option<&ScanBound>) -> bool {
    matches!(
        bound,
        None | Some(
            ScanBound::Pk(_) | ScanBound::PkSet(_) | ScanBound::Gin(_) | ScanBound::Gist(_)
        )
    )
}

fn interval_plan_has_range(specs: &[IntervalSpec], clip: &[BoundTerm]) -> bool {
    specs
        .iter()
        .flat_map(|s| &s.terms)
        .chain(clip)
        .any(|t| !matches!(t.op, CmpOp::Eq))
}

fn build_index_interval_set_plan(
    filter: &RExpr,
    rel: &ScopeRel,
    idx: &IndexDef,
    catalog: &Engine,
) -> Option<IndexKeySet> {
    // A PARTIAL index serves the set only when the WHERE implies its predicate (indexes.md §9.1);
    // the set's own disjunction is a NULL-rejecting conjunct on this relation's key.
    let partial_ok = idx.predicate.is_none()
        || partial_index_implied(filter, rel.table, rel.offset, idx, catalog);
    build_index_interval_set_plan_conjuncts(
        &flatten_conjuncts(filter),
        rel,
        idx,
        catalog,
        None,
        partial_ok,
    )
}

/// [`build_index_interval_set_plan`] over an AND-chain's conjuncts; `siblings` admits a sibling
/// column as a member's source (an index-nested-loop inner). `partial_ok` is the caller's proof that
/// a PARTIAL index's predicate is implied (indexes.md §9.1, §9.3).
fn build_index_interval_set_plan_conjuncts(
    conjuncts: &[&RExpr],
    rel: &ScopeRel,
    idx: &IndexDef,
    catalog: &Engine,
    siblings: Option<&[(usize, usize)]>,
    partial_ok: bool,
) -> Option<IndexKeySet> {
    if idx.kind != IndexKind::Btree || (idx.predicate.is_some() && !partial_ok) {
        return None;
    }
    let cols = idx.column_ordinals()?;
    let (tuple, has_set) = walk_tuple_members(conjuncts, rel, &cols, catalog, siblings);
    if !has_set {
        return None;
    }
    // A key column's self-delimiting slot form (indexes.md §5.1): every scalar key type, collated
    // text included, can be stepped over without knowing its value.
    let slot_of = |c: usize| {
        let col = &rel.table.columns[c];
        KeySlot::for_type(&col.ty, col.collation.is_some(), catalog)
    };
    let skippable = |c: usize| slot_of(c).is_some();
    // A leading range, or a leading membership subquery (which widens to the whole index if it is
    // read before its fold), leaves the leading slot to be stepped over.
    let lead = &tuple[0];
    let lead_specs = lead.specs.as_deref().unwrap_or_default();
    if !skippable(cols[0])
        && (interval_plan_has_range(lead_specs, &lead.clip) || specs_have_subquery(lead_specs))
    {
        return None;
    }
    // Suffix eligibility (cost.md §3 "Multi-column secondary indexes"): every key column from the
    // first member after the leading one that may go unconsumed or be a range onward is skipped.
    let t = (1..tuple.len())
        .find(|&i| tuple[i].specs.is_some() || !tuple[i].point)
        .unwrap_or(tuple.len());
    let mut slots = Vec::with_capacity(cols.len());
    let orders: Vec<KeyOrder> = (0..cols.len()).map(|i| idx.key_order(i)).collect();
    let mut all_fixed = true;
    for (i, &c) in cols.iter().enumerate() {
        let slot = slot_of(c);
        if i >= t && slot.is_none() {
            return None;
        }
        all_fixed = all_fixed && rel.table.columns[c].ty.peel_width() > 0;
        slots.push(
            slot.unwrap_or(KeySlot::asc(KeySlotKind::Fixed(0)))
                .with_order(orders[i]),
        );
    }
    Some(IndexKeySet {
        name_key: idx.name.to_string(),
        tuple,
        slots,
        orders,
        all_fixed,
    })
}

impl Engine {
    /// Select an UPDATE/DELETE target access path by cost (estimator.md §9.3): every legal candidate
    /// in the shared inventory is estimated over the snapshot the scan reads, and the lowest
    /// scan-plus-residual estimate wins, the first in canonical kind/name order on an exact tie.
    /// Mutation-only work is per affected row and identical across candidates, so it cannot change
    /// the winner and is not added. Execution calls this after uncorrelated filter folding; EXPLAIN
    /// calls it on its resolved, unfolded filter.
    pub(crate) fn plan_mutation_scan(
        &self,
        db: Option<&str>,
        table: &Table,
        filter: Option<&RExpr>,
        contradiction: bool,
    ) -> MutationScanPlan {
        let bound = filter.and_then(|f| {
            let rel = ScopeRel {
                label: table.name.to_string(),
                table,
                offset: 0,
                qualifier_only: false,
                view: None,
                base: false,
                cte: None,
                db: db.map(str::to_owned),
                layer: None,
                presence: RowPresence::Always,
                row_names: None,
                join_hidden: None,
            };
            let candidates = inventory_single_relation_candidates(Some(f), &rel, self);
            let estimates = estimate_scan_candidates(&candidates, &rel, self, false);
            select_costed_scan_candidate(candidates, &estimates)
        });
        MutationScanPlan {
            bound,
            db: db.map(str::to_owned),
            contradiction,
        }
    }
}

/// Find the first top-level conjunct that is a pure OR of intervals on one key. A leaf is a single
/// comparison, an AND of same-key comparisons (BETWEEN's resolved shape), or a `key = ANY(array)`
/// (the array spelling of IN — one array spec, cost.md §3 "OR / IN-list"). Direct same-key
/// comparisons in the remaining top-level conjuncts become a global clip. The full predicate stays
/// residual, so rejecting any other shape is conservative and widening an unencodable endpoint is
/// sound.
pub(crate) fn detect_interval_set(
    filter: &RExpr,
    key_idx: usize,
    key_type: ScalarType,
    coll: Option<&Collation>,
) -> Option<(Vec<IntervalSpec>, Vec<BoundTerm>)> {
    detect_interval_set_conjuncts(&flatten_conjuncts(filter), key_idx, key_type, coll, None)
}

/// [`detect_interval_set`] over an AND-chain's conjuncts; `siblings` admits a sibling column as a
/// source (an index-nested-loop inner, cost.md §3 "JOIN").
fn detect_interval_set_conjuncts(
    conjuncts: &[&RExpr],
    key_idx: usize,
    key_type: ScalarType,
    coll: Option<&Collation>,
    siblings: Option<&[(usize, usize)]>,
) -> Option<(Vec<IntervalSpec>, Vec<BoundTerm>)> {
    let col_coll = coll.map(|c| c.name.as_str());
    let mut found = None;
    for (i, e) in conjuncts.iter().enumerate() {
        if !matches!(
            e,
            RExpr::Or(_, _, _)
                | RExpr::InList(_)
                | RExpr::Quantified { .. }
                | RExpr::Subquery { .. }
                | RExpr::InitPlan { .. }
                | RExpr::InValues { .. }
        ) {
            continue;
        }
        if let Some(specs) = reduce_interval_union(e, key_idx, key_type, col_coll, siblings) {
            found = Some((i, specs));
            break;
        }
    }
    let (found_idx, specs) = found?;
    let mut clip = Vec::new();
    for (i, e) in conjuncts.iter().enumerate() {
        if i != found_idx {
            collect_bound_terms(
                e,
                &KeyMatch::Column(key_idx),
                key_type,
                col_coll,
                siblings,
                &mut clip,
            );
        }
    }
    Some((specs, clip))
}

/// Build a composite-PK tuple interval set (cost.md §3 "Composite primary keys") over the PK
/// members. `None` unless some consumed member has a set.
pub(crate) fn detect_tuple_interval_set(
    filter: &RExpr,
    rel: &ScopeRel,
    catalog: &Engine,
) -> Option<PkKeySet> {
    detect_tuple_interval_set_conjuncts(&flatten_conjuncts(filter), rel, catalog, None)
}

/// [`detect_tuple_interval_set`] over an AND-chain's conjuncts; `siblings` admits a sibling column as
/// a member's source (an index-nested-loop inner).
fn detect_tuple_interval_set_conjuncts(
    conjuncts: &[&RExpr],
    rel: &ScopeRel,
    catalog: &Engine,
    siblings: Option<&[(usize, usize)]>,
) -> Option<PkKeySet> {
    let pk = rel.table.pk_indices();
    if pk.len() < 2 {
        return None;
    }
    let all_fixed = pk
        .iter()
        .all(|ci| rel.table.columns[*ci].ty.peel_width() > 0);
    let (tuple, has_set) = walk_tuple_members(conjuncts, rel, &pk, catalog, siblings);
    has_set.then(|| PkKeySet {
        pk_type: tuple[0].col_type,
        host: None,
        coll: None,
        specs: Vec::new(),
        clip: Vec::new(),
        tuple,
        member_count: pk.len(),
        all_fixed,
    })
}

/// The top-level AND-chain's conjuncts, in order.
fn flatten_conjuncts(filter: &RExpr) -> Vec<&RExpr> {
    fn flatten<'a>(e: &'a RExpr, out: &mut Vec<&'a RExpr>) {
        if let RExpr::And(l, r, _) = e {
            flatten(l, out);
            flatten(r, out);
        } else {
            out.push(e);
        }
    }
    let mut conjuncts = Vec::new();
    flatten(filter, &mut conjuncts);
    conjuncts
}

/// Walk key columns `cols` in key order as tuple-set members (cost.md §3 "Composite primary keys"),
/// each with its own set (the first reducing OR/IN/ANY conjunct) and clip (every direct
/// comparison). A direct equality is the member's exact point, so a set that is not all points is
/// dropped beside one and stays residual. A point member continues the walk; the first other member
/// with a set or clip is the final member and ends it. The flag reports that some consumed member
/// has a set.
fn walk_tuple_members(
    conjuncts: &[&RExpr],
    rel: &ScopeRel,
    cols: &[usize],
    catalog: &Engine,
    siblings: Option<&[(usize, usize)]>,
) -> (Vec<TupleMember>, bool) {
    let mut tuple = Vec::new();
    let mut has_set = false;
    for ci in cols {
        let Some(ty) = rel.table.columns[*ci].ty.key_scalar() else {
            break;
        };
        let Some(coll) = key_collation_ctx(catalog, &rel.table.columns[*ci]) else {
            break;
        };
        let col_coll = coll.as_ref().map(|c| c.name.as_str());
        let key_idx = rel.offset + *ci;
        let mut found = None;
        for (i, e) in conjuncts.iter().enumerate() {
            if !matches!(
                e,
                RExpr::Or(_, _, _)
                    | RExpr::InList(_)
                    | RExpr::Quantified { .. }
                    | RExpr::Subquery { .. }
                    | RExpr::InitPlan { .. }
                    | RExpr::InValues { .. }
            ) {
                continue;
            }
            if let Some(specs) = reduce_interval_union(e, key_idx, ty, col_coll, siblings) {
                found = Some((i, specs));
                break;
            }
        }
        let found_idx = found.as_ref().map(|(i, _)| *i);
        let mut specs = found.map(|(_, specs)| specs);
        let mut clip = Vec::new();
        for (i, e) in conjuncts.iter().enumerate() {
            if Some(i) != found_idx {
                collect_bound_terms(
                    e,
                    &KeyMatch::Column(key_idx),
                    ty,
                    col_coll,
                    siblings,
                    &mut clip,
                );
            }
        }
        let has_eq = clip.iter().any(|t| t.op == CmpOp::Eq);
        let points = specs.as_deref().is_some_and(point_specs);
        if has_eq && !points {
            specs = None;
        }
        let point = has_eq || points;
        if !point && specs.is_none() && clip.is_empty() {
            break;
        }
        has_set = has_set || specs.is_some();
        tuple.push(TupleMember {
            name: rel.table.columns[*ci].name.clone(),
            column: *ci,
            col_type: ty,
            host: host_key_use(&rel.table.columns[*ci].ty),
            coll,
            specs,
            clip,
            point,
        });
        if !point {
            break;
        }
    }
    (tuple, has_set)
}

/// Whether every disjunct is a point: an `= ANY` array or a conjunction of equalities.
fn point_specs(specs: &[IntervalSpec]) -> bool {
    specs.iter().all(|spec| {
        spec.array.is_some()
            || (!spec.terms.is_empty() && spec.terms.iter().all(|t| t.op == CmpOp::Eq))
    })
}

/// Reduce one pure OR tree to interval specs. Each non-OR leaf may be a conjunction, but every term
/// must bound this key with a matching type and collation.
pub(crate) fn reduce_interval_union(
    e: &RExpr,
    key_idx: usize,
    key_type: ScalarType,
    col_coll: Option<&str>,
    siblings: Option<&[(usize, usize)]>,
) -> Option<Vec<IntervalSpec>> {
    if let RExpr::Or(l, r, _) = e {
        let mut left = reduce_interval_union(l, key_idx, key_type, col_coll, siblings)?;
        let right = reduce_interval_union(r, key_idx, key_type, col_coll, siblings)?;
        left.extend(right);
        return Some(left);
    }
    if let RExpr::InList(operands) = e {
        let mut specs = Vec::with_capacity(operands.len());
        for operand in operands {
            specs.extend(reduce_interval_union(
                operand, key_idx, key_type, col_coll, siblings,
            )?);
        }
        return Some(specs);
    }
    if let Some(spec) = as_array_point_spec(e, key_idx, key_type, col_coll, siblings) {
        return Some(vec![spec]);
    }
    // A leaf is an AND of same-key comparisons (BETWEEN's resolved shape) and at most one `= ANY`
    // array, whose points those comparisons clip.
    fn leaf_terms(
        e: &RExpr,
        key_idx: usize,
        key_type: ScalarType,
        col_coll: Option<&str>,
        siblings: Option<&[(usize, usize)]>,
        out: &mut IntervalSpec,
    ) -> bool {
        if let RExpr::And(l, r, _) = e {
            return leaf_terms(l, key_idx, key_type, col_coll, siblings, out)
                && leaf_terms(r, key_idx, key_type, col_coll, siblings, out);
        }
        let before = out.terms.len();
        collect_bound_terms(
            e,
            &KeyMatch::Column(key_idx),
            key_type,
            col_coll,
            siblings,
            &mut out.terms,
        );
        if out.terms.len() == before + 1 {
            return true;
        }
        out.terms.truncate(before);
        if out.array.is_none()
            && let Some(spec) = as_array_point_spec(e, key_idx, key_type, col_coll, siblings)
        {
            out.array = spec.array;
            return true;
        }
        false
    }
    let mut spec = IntervalSpec {
        terms: Vec::new(),
        array: None,
    };
    leaf_terms(e, key_idx, key_type, col_coll, siblings, &mut spec).then(|| vec![spec])
}

/// Whether `e` is `key = ANY(array)` whose array elements are points of the key (cost.md §3
/// "OR / IN-list"): ANY (not ALL) equality on the bare key column, the key's own collation (as
/// `collect_bound_terms`), and an array that is constant for the whole scan. The element type is
/// exactly the key's type, or a promoted type whose values convert exactly to the key
/// (`elem_promoted`); a promoted array must be readable as a value, since its elements convert
/// through [`point_value`]. Returns that array as one array spec.
/// An interval or tuple set with a sibling column among its sources (a comparison source, an array
/// operand, or an `ARRAY[...]` element): an index-nested-loop set.
fn key_set_uses_sibling(specs: &[IntervalSpec], clip: &[BoundTerm], tuple: &[TupleMember]) -> bool {
    let terms_use =
        |terms: &[BoundTerm]| terms.iter().any(|t| matches!(t.src, BoundSrc::Sibling(_)));
    let specs_use = |specs: &[IntervalSpec]| {
        specs.iter().any(|spec| {
            terms_use(&spec.terms)
                || match &spec.array {
                    Some(ArrayPointSource::Sibling(_)) => true,
                    Some(ArrayPointSource::Elements(elems)) => {
                        elems.iter().any(|e| matches!(e, BoundSrc::Sibling(_)))
                    }
                    _ => false,
                }
        })
    };
    specs_use(specs)
        || terms_use(clip)
        || tuple
            .iter()
            .any(|m| specs_use(m.specs.as_deref().unwrap_or_default()) || terms_use(&m.clip))
}

/// A membership-subquery point source among an interval set's disjuncts.
fn specs_have_subquery(specs: &[IntervalSpec]) -> bool {
    specs.iter().any(|spec| {
        matches!(
            spec.array,
            Some(ArrayPointSource::Folded(_) | ArrayPointSource::List(_))
        )
    })
}

/// An uncorrelated membership subquery whose value list is a key's point source once folded (cost.md
/// §3 "OR / IN-list"): `key IN (SELECT …)` or `key = ANY(SELECT …)` with a single column of the key's
/// type (or a point-promotable one), on the bare key column, or the folded `IN` list a
/// mutation plans over. An IN compares by byte identity, so a collated key is left alone.
fn subquery_point_source(
    e: &RExpr,
    key_idx: usize,
    col_coll: Option<&str>,
) -> Option<ArrayPointSource> {
    match e {
        RExpr::InValues {
            lhs,
            list,
            negated: false,
            points: Some(_),
        } if is_column(lhs, key_idx) && col_coll.is_none() => {
            Some(ArrayPointSource::List(list.clone()))
        }
        RExpr::Subquery {
            plan,
            kind,
            lhs: Some(lhs),
            negated: false,
            row_valued: false,
            points: Some(points),
            ..
        } if is_column(lhs, key_idx) && !query_plan_references_outer(plan, 0) => {
            let ok = match kind {
                SubqueryKind::In => col_coll.is_none(),
                SubqueryKind::Quantified {
                    op: CmpOp::Eq,
                    all: false,
                    collation,
                } => collation.as_ref().map(|c| c.name.as_str()) == col_coll,
                _ => false,
            };
            ok.then(|| ArrayPointSource::Folded(points.clone()))
        }
        // The same subquery after the uncorrelated pass (a mutation plans its bound after it).
        RExpr::InitPlan {
            slot,
            lhs: Some(lhs),
        } if is_column(lhs, key_idx)
            && !slot.negated
            && !slot.row_valued
            && slot.points.is_some() =>
        {
            let ok = match &slot.kind {
                SubqueryKind::In => col_coll.is_none(),
                SubqueryKind::Quantified {
                    op: CmpOp::Eq,
                    all: false,
                    collation,
                } => collation.as_ref().map(|c| c.name.as_str()) == col_coll,
                _ => false,
            };
            // A bound-capable subquery already ran (`run_bound_capable_inits`), so its values are a
            // literal list here, as the folded `InValues` was.
            ok.then(|| match slot.points.as_ref().and_then(|p| p.values.get()) {
                Some(values) => ArrayPointSource::List(values.clone()),
                None => ArrayPointSource::Folded(slot.points.clone().expect("checked")),
            })
        }
        _ => None,
    }
}

fn as_array_point_spec(
    e: &RExpr,
    key_idx: usize,
    key_type: ScalarType,
    col_coll: Option<&str>,
    siblings: Option<&[(usize, usize)]>,
) -> Option<IntervalSpec> {
    if let Some(array) = subquery_point_source(e, key_idx, col_coll) {
        return Some(IntervalSpec {
            terms: Vec::new(),
            array: Some(array),
        });
    }
    let RExpr::Quantified {
        op: CmpOp::Eq,
        all: false,
        lhs,
        array,
        row_wise: false,
        elem_exact,
        elem_promoted,
        collation,
    } = e
    else {
        return None;
    };
    if !(*elem_exact || *elem_promoted)
        || !is_column(lhs, key_idx)
        || collation.as_ref().map(|c| c.name.as_str()) != col_coll
    {
        return None;
    }
    let array = array_point_source(array, key_type, *elem_exact, siblings)?;
    Some(IntervalSpec {
        terms: Vec::new(),
        array: Some(array),
    })
}

/// The array-point source of an `= ANY` array operand that is constant for the whole scan and
/// readable without evaluation: a bind parameter, a folded array constant, a NULL, a correlated
/// outer column, or — for an exact element type only — a one-dimensional `ARRAY[...]` whose every
/// element is a constant key source.
fn array_point_source(
    e: &RExpr,
    key_type: ScalarType,
    exact: bool,
    siblings: Option<&[(usize, usize)]>,
) -> Option<ArrayPointSource> {
    match e {
        // Index-nested-loop: a sibling array column of the selected physical-left relation.
        RExpr::Column(i)
            if siblings
                .is_some_and(|ranges| ranges.iter().any(|&(lo, hi)| *i >= lo && *i < hi)) =>
        {
            Some(ArrayPointSource::Sibling(*i))
        }
        RExpr::Param(i) => Some(ArrayPointSource::Param(*i)),
        RExpr::ConstArray(a) => Some(ArrayPointSource::Const(a.clone())),
        RExpr::ConstNull => Some(ArrayPointSource::Null),
        RExpr::OuterColumn { level, index } => Some(ArrayPointSource::Outer {
            level: *level,
            index: *index,
        }),
        RExpr::Array {
            elems,
            nested: false,
            ..
        } if exact => elems
            .iter()
            .map(|elem| const_source(elem, key_type, siblings))
            .collect::<Option<Vec<_>>>()
            .map(ArrayPointSource::Elements),
        _ => None,
    }
}

/// Whether `key = ANY(elem[])` over a key of type `key` and elements of a different type `elem`
/// still reads as key points (cost.md §3 "OR / IN-list"): every element value either converts
/// exactly to the key's type or equals no key value. That holds for integers of different widths,
/// integers against decimals, and floats of different widths. A membership subquery uses the
/// same rule as an array (memory.md §5.4).
pub(crate) fn point_promotable(key: ScalarType, elem: ScalarType) -> bool {
    if key.is_float() && elem.is_float() {
        return key != elem;
    }
    (key.is_integer() || key.is_decimal())
        && (elem.is_integer() || elem.is_decimal())
        && !(key.is_decimal() && elem.is_decimal())
}

/// Convert an element value of a `key = ANY(array)` to the key's type (cost.md §3 "OR / IN-list").
/// `None` means no key value can equal the element — an integer outside the key's width, a decimal
/// with a fractional part or outside `i64` — so it contributes no point. A NULL, and a value
/// already of the key's type, pass through unchanged. A float element of the other width widens
/// (`f32` → `f64`, always exact) or narrows (`f64` → `f32`, only when exact; a NaN maps to NaN).
pub(crate) fn point_value(key_type: ScalarType, v: &Value) -> Option<Cow<'_, Value>> {
    match v {
        Value::Int(n) if key_type.is_integer() => key_type.in_range(*n).then_some(Cow::Borrowed(v)),
        Value::Decimal(d) if key_type.is_integer() => {
            let n = d.to_i64_round()?;
            (Decimal::from_i64(n).cmp_value(d) == std::cmp::Ordering::Equal && key_type.in_range(n))
                .then_some(Cow::Owned(Value::Int(n)))
        }
        Value::Int(n) if key_type.is_decimal() => {
            Some(Cow::Owned(Value::Decimal(Decimal::from_i64(*n))))
        }
        Value::Float32(f) if key_type.is_float64() => {
            Some(Cow::Owned(Value::Float64(f64::from(*f))))
        }
        Value::Float64(f) if key_type.is_float32() => {
            let n = *f as f32;
            (f.is_nan() || f64::from(n) == *f).then_some(Cow::Owned(Value::Float32(n)))
        }
        _ => Some(Cow::Borrowed(v)),
    }
}

/// Encode an array spec's elements as key points, in element order: a NULL array, a NULL element,
/// and an element no key can equal (an out-of-range integer, a non-integral decimal against an
/// integer key, an unmapped collated text) contribute no point, exactly as the equivalent IN-list's
/// disjuncts would. A multidimensional array value's
/// elements are flat in storage order.
fn array_point_keys(
    key_type: ScalarType,
    host: Option<&HostKeyUse>,
    src: &ArrayPointSource,
    params: &[Value],
    outer: &[&[Value]],
    coll: Option<&Collation>,
    left: &[Value],
) -> Option<Vec<Vec<u8>>> {
    let value = match src {
        ArrayPointSource::Elements(elems) => {
            return Some(
                elems
                    .iter()
                    .filter_map(|elem| {
                        match encode_probe_key(key_type, host, elem, params, outer, coll, left) {
                            BoundKey::Key(k) => Some(k),
                            BoundKey::Null | BoundKey::OutOfRange => None,
                        }
                    })
                    .collect(),
            );
        }
        ArrayPointSource::Null => return Some(Vec::new()),
        // A membership subquery not yet folded has no value list: the caller widens to every key.
        ArrayPointSource::Folded(points) => {
            return points
                .values
                .get()
                .map(|values| value_point_keys(key_type, host, values, coll));
        }
        ArrayPointSource::List(values) => {
            return Some(value_point_keys(key_type, host, values, coll));
        }
        ArrayPointSource::Param(i) => &params[*i],
        ArrayPointSource::Outer { level, index } => &outer[outer.len() - level][*index],
        // Index-nested-loop: the sibling column of the current combined left-hand row.
        ArrayPointSource::Sibling(i) => match left.get(*i) {
            Some(v) => v,
            None => return Some(Vec::new()),
        },
        ArrayPointSource::Const(a) => {
            return Some(value_point_keys(key_type, host, &a.elements, coll));
        }
    };
    Some(match value {
        Value::Array(a) => value_point_keys(key_type, host, &a.elements, coll),
        _ => Vec::new(),
    })
}

/// Element values as key points, in order: a NULL element and one no key can equal contribute none
/// — under a host key use, one its class cannot hold (layout-classes.md §13.7 7i item 6).
fn value_point_keys(
    key_type: ScalarType,
    host: Option<&HostKeyUse>,
    elems: &[Value],
    coll: Option<&Collation>,
) -> Vec<Vec<u8>> {
    if let Some(hu) = host {
        return elems
            .iter()
            .filter_map(|elem| match elem {
                Value::Host(h) => match hu.probe(h, CmpOp::Eq) {
                    HostProbe::Key(k, _) => Some(k),
                    HostProbe::Empty | HostProbe::Drop => None,
                },
                _ => None,
            })
            .collect();
    }
    elems
        .iter()
        .filter_map(
            |elem| match encode_value_key(key_type, &*point_value(key_type, elem)?, coll) {
                BoundKey::Key(k) => Some(k),
                BoundKey::Null | BoundKey::OutOfRange => None,
            },
        )
        .collect()
}

/// Detect an **index-nested-loop** scan bound for a join inner relation `rel` (spec/design/cost.md
/// §3 "JOIN"): a primary-key (or leading secondary-index column) comparison to a **sibling** column
/// of an EARLIER join relation, taken from the join's `on` predicate OR the `where` filter. Unlike
/// [`detect_scan_bound`] (constants only), this admits a bare sibling column (`BoundSrc::Sibling`,
/// enabled by `sibling_cutoff = rel.offset`), resolved per outer row from the current combined
/// left-hand row — the join analog of a correlated subquery's outer reference
/// (`query.correlated_pushdown`). So the inner relation seeks per outer row instead of full-scanning
/// for every outer row: O(N·M) → O(N·log M).
///
/// Returns `Some` only when the resulting bound has **≥ 1 sibling term** — a constant-only bound is
/// the ordinary once-materialized `rel_bounds` path, not index-nested-loop. Constant terms on the
/// same key that co-occur (`b.pk = a.x AND b.pk = 5`) ride along and tighten the per-outer-row seek.
/// The whole `on`/`where` stays the residual filter (the bound is a superset of the matching rows),
/// so the **rows are unchanged**; only the inner re-scan cost drops. Caller restricts this to a base
/// table that is the right/nullable side of an INNER/CROSS/LEFT join (a RIGHT/FULL preserved side
/// cannot be bounded per outer row — it would drop rows matching no outer row).
pub(crate) fn detect_inl_bound(
    plan: &SelectPlan,
    on_index: usize,
    rel: &ScopeRel,
    catalog: &Engine,
) -> Option<ScanBound> {
    let sibling_columns = [(0, rel.offset)];
    inventory_inl_candidates(
        plan,
        Some(on_index),
        plan.filter.get(),
        rel,
        &sibling_columns,
        catalog,
    )
    .into_iter()
    .next()
    .and_then(|candidate| candidate.bound)
}

/// Whether the WHERE `filter` implies a partial index's resolved predicate (indexes.md §9.1). An
/// index whose predicate does not resolve (an unparsable one) is never implied.
pub(crate) fn partial_index_implied(
    filter: &RExpr,
    table: &Table,
    offset: usize,
    idx: &IndexDef,
    catalog: &Engine,
) -> bool {
    match catalog.resolve_index(table, idx) {
        Ok(rindex) => rindex
            .predicate
            .as_ref()
            .is_some_and(|pred| filter_implies_predicate(filter, pred, offset)),
        Err(_) => false,
    }
}

/// Whether a PARTIAL index may serve as an index-nested-loop inner (indexes.md §9.3): the join's own
/// `on` must imply its predicate, or `on` together with the `where` must imply a NULL-rejecting
/// predicate. A WHERE conjunct holds only for the final rows, and a later outer join may NULL-extend
/// this relation; a NULL-rejecting predicate makes every such row fail the implied WHERE anyway.
fn inl_partial_admissible(
    on: Option<&RExpr>,
    where_filter: Option<&RExpr>,
    rel: &ScopeRel,
    idx: &IndexDef,
    catalog: &Engine,
) -> bool {
    let Ok(rindex) = catalog.resolve_index(rel.table, idx) else {
        return false;
    };
    let Some(pred) = &rindex.predicate else {
        return false;
    };
    inl_predicate_implied(on, where_filter, pred, rel.offset)
}

fn inl_predicate_implied(
    on: Option<&RExpr>,
    where_filter: Option<&RExpr>,
    pred: &RExpr,
    offset: usize,
) -> bool {
    if on.is_some_and(|f| filter_implies_predicate(f, pred, offset)) {
        return true;
    }
    let filters: Vec<&RExpr> = on.into_iter().chain(where_filter).collect();
    predicate_rejects_null(pred) && filters_imply_predicate(&filters, pred, offset)
}

pub(crate) fn inventory_inl_candidates<'a>(
    plan: &'a SelectPlan,
    on_index: Option<usize>,
    where_filter: Option<&'a RExpr>,
    rel: &ScopeRel,
    sibling_columns: &[(usize, usize)],
    catalog: &Engine,
) -> Vec<ScanCandidate<'a>> {
    // A host-attached inner relation full-scans per outer row this slice (attached-databases.md §8):
    // the seek would resolve its index store unscoped. Index-nested-loop over an attachment is a
    // perf follow-on.
    if rel.is_attachment() {
        return Vec::new();
    }
    let on = on_index.and_then(|i| plan.joins[i].on.as_ref());
    let sibling_range = Some(sibling_columns);
    // Collect the key's bound terms from BOTH the ON and the WHERE (a NULL predicate contributes
    // none), with sibling columns admitted.
    let collect = |key_idx: usize, ty: ScalarType, ccoll: Option<&str>| -> Vec<BoundTerm> {
        let mut terms = Vec::new();
        let km = KeyMatch::Column(key_idx);
        if let Some(f) = on {
            collect_bound_terms(f, &km, ty, ccoll, sibling_range, &mut terms);
        }
        if let Some(f) = where_filter {
            collect_bound_terms(f, &km, ty, ccoll, sibling_range, &mut terms);
        }
        terms
    };
    // Primary-key tuple bound first (the row's own key — range-capable, strictly cheaper).
    let filters: Vec<&RExpr> = on.into_iter().chain(where_filter).collect();
    let mut candidates = Vec::with_capacity(1 + rel.table.indexes.len());
    if let Some(b) = detect_pk_bound(&filters, rel, sibling_range, catalog) {
        let has_sibling = b.eq_cols.iter().any(|ec| {
            ec.srcs.iter().any(|s| matches!(s, BoundSrc::Sibling(_)))
                || ec
                    .ranges
                    .iter()
                    .any(|t| matches!(t.src, BoundSrc::Sibling(_)))
        }) || b.range.as_ref().is_some_and(|r| {
            r.terms
                .iter()
                .any(|t| matches!(t.src, BoundSrc::Sibling(_)))
        });
        if has_sibling {
            candidates.push(storage_order_candidate(
                ScanCandidateKind::Pk,
                String::new(),
                Some(ScanBound::Pk(b)),
                where_filter,
            ));
        }
    }
    // Else a leading secondary-index equality bound to a sibling (indexes held in ascending
    // name byte order — the deterministic tie-break, matching detect_scan_bound).
    for idx in &rel.table.indexes {
        if idx.kind != IndexKind::Btree {
            continue;
        }
        // A PARTIAL index holds only its qualifying rows (indexes.md §9), so it is an INL inner only
        // when the join's conditions imply its predicate (§9.3). One whose predicate did not parse
        // never resolves, so it stays out.
        if idx.predicate.is_some() && !inl_partial_admissible(on, where_filter, rel, idx, catalog) {
            continue;
        }
        // The index-nested-loop sibling bound is column-only this slice (an expression index takes
        // the access-predicate path — indexes.md §5; an INL bound over an expression key is a follow-on).
        let Some(cols) = idx.column_ordinals() else {
            continue;
        };
        let ci = cols[0];
        let Some(ty) = rel.table.columns[ci].ty.key_scalar() else {
            continue;
        };
        // Every trailing column is skipped by its self-delimiting slot (indexes.md §5.1).
        let Some(suffix) = cols[1..]
            .iter()
            .enumerate()
            .map(|(j, &c)| {
                let col = &rel.table.columns[c];
                Some(
                    KeySlot::for_type(&col.ty, col.collation.is_some(), catalog)?
                        .with_order(idx.key_order(j + 1)),
                )
            })
            .collect::<Option<Vec<KeySlot>>>()
        else {
            continue;
        };
        let Some(coll) = key_collation_ctx(catalog, &rel.table.columns[ci]) else {
            continue;
        };
        let terms = collect(rel.offset + ci, ty, coll.as_ref().map(|c| c.name.as_str()));
        let eqs: Vec<BoundSrc> = terms
            .into_iter()
            .filter(|t| matches!(t.op, CmpOp::Eq))
            .map(|t| t.src)
            .collect();
        if eqs.iter().any(|s| matches!(s, BoundSrc::Sibling(_))) {
            // This slice keeps the index-nested-loop bound single-column-equality (a leading key
            // column bound to a sibling); a multi-column / range INL bound is a follow-on (cost.md
            // §3 "index-nested-loop"). `suffix` holds the trailing columns' slots (columns[1..]),
            // skipped past the single equality slot.
            let name_key = idx.name.to_string();
            candidates.push(index_order_candidate(
                ScanCandidateKind::Btree,
                name_key.clone(),
                ScanBound::Index(IndexBound {
                    count_only: false,
                    fold_column: None,
                    endpoint: None,
                    name_key,
                    eq_cols: vec![IndexEqCol {
                        col_type: ty,
                        host: host_key_use(&rel.table.columns[ci].ty),
                        coll,
                        srcs: eqs,
                        order: idx.key_order(0),
                    }],
                    range: None,
                    suffix,
                }),
                where_filter,
            ));
        }
    }
    // Interval and tuple sets bound to a sibling (cost.md §3 "JOIN"): a PK or index set one of whose
    // sources is a sibling column — `id = ANY(s.ids)`, `tenant = s.tenant AND id IN (1, 2)` — is
    // evaluated per outer row. A set with constant sources only is the ordinary relation bound.
    let conjuncts: Vec<&RExpr> = filters.iter().flat_map(|f| flatten_conjuncts(f)).collect();
    let pk_set = detect_tuple_interval_set_conjuncts(&conjuncts, rel, catalog, sibling_range)
        .or_else(|| {
            let pk_local = rel.table.primary_key_index()?;
            let sty = rel.table.columns[pk_local].ty.key_scalar()?;
            let coll = key_collation_ctx(catalog, &rel.table.columns[pk_local])?;
            let (specs, clip) = detect_interval_set_conjuncts(
                &conjuncts,
                rel.offset + pk_local,
                sty,
                coll.as_deref(),
                sibling_range,
            )?;
            Some(PkKeySet {
                pk_type: sty,
                host: host_key_use(&rel.table.columns[pk_local].ty),
                coll,
                specs,
                clip,
                tuple: Vec::new(),
                member_count: 1,
                all_fixed: sty.is_fixed_width(),
            })
        });
    if let Some(bound) = pk_set
        && key_set_uses_sibling(&bound.specs, &bound.clip, &bound.tuple)
    {
        candidates.push(storage_order_candidate(
            ScanCandidateKind::PkInterval,
            String::new(),
            Some(ScanBound::PkSet(bound)),
            where_filter,
        ));
    }
    for idx in &rel.table.indexes {
        if let Some(bound) = build_index_interval_set_plan_conjuncts(
            &conjuncts,
            rel,
            idx,
            catalog,
            sibling_range,
            idx.predicate.is_none() || inl_partial_admissible(on, where_filter, rel, idx, catalog),
        ) && key_set_uses_sibling(&[], &[], &bound.tuple)
        {
            let name = bound.name_key.clone();
            candidates.push(index_order_candidate(
                ScanCandidateKind::IndexInterval,
                name,
                ScanBound::IndexSet(bound),
                where_filter,
            ));
        }
    }
    // Opclass sibling bounds follow the cheaper primary-key and ordered-B-tree paths. GiST precedes
    // GIN, matching ordinary SELECT planning. Only a bare earlier-sibling column is admissible.
    for idx in &rel.table.indexes {
        if idx.kind != IndexKind::Gist || idx.keys.len() != 1 {
            continue;
        }
        let table = rel.catalog_table();
        let ty = idx.keys[0].gist_type(&table.columns);
        let scalar = is_gist_scalar_type(ty);
        let host = if let Type::Host(h) = ty
            && !h.gist_scalar()
        {
            if !crate::executor::ddl::opclass_deps_current(&table.columns, idx) {
                continue;
            }
            let name = idx.gist_key_names(&table.columns).next().flatten();
            h.entry
                .as_ref()
                .filter(|e| e.unavailable.is_none())
                .and_then(|e| e.gist_named(name))
                .filter(|g| g.usable())
                .cloned()
        } else {
            None
        };
        if !scalar && !ty.is_range() && host.is_none() {
            continue;
        }
        // A trapping ON rules out WHERE both as a probe and as a reason to
        // omit rows outside a partial host index, even for an ON probe.
        let probe_where = where_filter.filter(|_| host.is_none() || plan.safe_join_ons());
        let key = if let Some(ci) = idx.keys[0].as_column()
            && idx.predicate.is_none()
        {
            GistKey::Column(rel.offset + ci)
        } else {
            let Ok(rindex) = catalog.resolve_index(table, idx) else {
                continue;
            };
            if let Some(pred) = &rindex.predicate
                && !inl_predicate_implied(on, probe_where, pred, rel.offset)
            {
                continue;
            }
            match rindex.keys.into_iter().next().expect("a single GiST key") {
                ResolvedKey::Column(ci) => GistKey::Column(rel.offset + ci),
                ResolvedKey::Expr(expr, ..) => GistKey::Expr(std::rc::Rc::new(expr), rel.offset),
            }
        };
        // For a nullable inner relation, a functional WHERE match may depend on
        // NULL extension. Only ON can supply the probe in that case (§6.1).
        let allow_where = !rel.presence.nullable() || matches!(key, GistKey::Column(_));
        let mut host_on = None;
        let strategy = if let Some(g) = &host {
            let eligible = |f| gist_host_match(f, &key, g, Some(sibling_columns)).is_some();
            if on.is_some_and(eligible) {
                host_on = on_index;
            } else if !allow_where || !probe_where.is_some_and(eligible) {
                continue;
            }
            crate::gist::GistStrategy::Host
        } else {
            let Some((strategy, _)) = on
                .into_iter()
                .chain(probe_where.filter(|_| allow_where))
                .find_map(|filter| {
                    if scalar {
                        gist_scalar_sibling_match(filter, &key, sibling_columns)
                    } else {
                        gist_sibling_match(filter, &key, sibling_columns)
                    }
                })
            else {
                continue;
            };
            strategy
        };
        let name_key = idx.name.to_string();
        candidates.push(storage_order_candidate(
            ScanCandidateKind::Gist,
            name_key.clone(),
            Some(ScanBound::Gist(GistBound {
                name_key,
                host_on,
                comps: vec![GistComp {
                    strategy,
                    key,
                    scalar_type: scalar.then(|| ty.scalar()),
                    host_key: host_key_use(ty),
                    host,
                }],
            })),
            where_filter,
        ));
    }
    for idx in &rel.table.indexes {
        if idx.kind != IndexKind::Gin
            || !crate::executor::ddl::opclass_deps_current(&rel.table.columns, idx)
        {
            continue;
        }
        let Some(cols) = idx.column_ordinals() else {
            continue;
        };
        // Each key column in key order; the first with a sibling-operand conjunct is the bound.
        'columns: for (pos, &ci) in cols.iter().enumerate() {
            let col_global = rel.offset + ci;
            let Some(opclass) = GinOpclass::for_type(&rel.table.columns[ci].ty) else {
                continue;
            };
            for filter in &filters {
                if let Some((strategy, _)) =
                    gin_sibling_match(filter, col_global, &opclass, sibling_columns)
                {
                    let name_key = idx.name.to_string();
                    candidates.push(storage_order_candidate(
                        ScanCandidateKind::Gin,
                        name_key.clone(),
                        Some(ScanBound::Gin(GinBound {
                            name_key,
                            opclass: opclass.clone(),
                            strategy,
                            col_global,
                            or_arms: Vec::new(),
                            and_cols: Vec::new(),
                            tag: gin_column_tag(cols.len(), pos),
                        })),
                        where_filter,
                    ));
                    break 'columns;
                }
            }
        }
    }
    candidates.sort_by(|a, b| a.identity.cmp(&b.identity));
    candidates
}

/// The collation a key over `col` is STORED under, deciding whether — and how — a comparison bound
/// may push down to that key (spec/design/collation.md §8/§12). Three outcomes:
///   - `Some(None)`       — `col` is `C` (or non-text): the key is raw bytes (encoding.md §2.4),
///                          always pushable, the unchanged fast path.
///   - `Some(Some(coll))` — `col` is collated and the collation is `Full` (its file pin matches the
///                          loaded bundle): the key is the UCA sort key (encoding.md §2.12), pushable
///                          using `coll` to encode the probe in the same form.
///   - `None`             — `col` is collated but `Skewed` (the file's keys are at a DIFFERENT
///                          `(unicode, cldr)` than the loaded bundle provides): pushdown is REFUSED.
///                          The scan stays a full heap-scan that recomputes against the LOADED table
///                          (the read-safety rule §12; seeking a loaded-version probe in a
///                          file-version B-tree would mis-match — the regression tripwire
///                          suites/collation/skew.test stays green only because this refuses). An
///                          unresolvable collation likewise refuses rather than mis-encoding.
pub(crate) fn key_collation_ctx(
    catalog: &Engine,
    col: &Column,
) -> Option<Option<std::sync::Arc<Collation>>> {
    match &col.collation {
        None => Some(None),
        Some(name) => {
            let snap = catalog.read_snap();
            if snap.collation_skew(name).is_some() {
                None
            } else {
                snap.resolve_collation(name).map(Some)
            }
        }
    }
}

/// Whether a single base relation's `ORDER BY` is satisfied **by its primary-key scan order**
/// (spec/design/cost.md §3 "ORDER BY satisfied by primary-key order") — i.e. the table tree, walked
/// forward in storage-key order, already delivers rows in the requested order, so the sort is a
/// no-op. True iff the `ORDER BY` keys are a **prefix of the PK columns** (in key order), each
/// `ASC` (a `DESC` reverse scan is a follow-on) and sorting by the **same order the stored PK key
/// realizes** (collation.md §8/§12). The PK columns are NOT NULL, so a key's `NULLS FIRST|LAST` is
/// a no-op (no NULLs to place) and is ignored. Two coverage shapes both qualify: an `ORDER BY`
/// shorter than the PK is a prefix (ties are broken by the remaining PK columns — the canonical PK
/// tie-break, matching the eager stable sort); an `ORDER BY` longer than the PK matches the whole
/// PK and its extra keys are redundant (the PK is unique, so there are no ties left to break).
/// Reports whether a single base relation's `ORDER BY` is satisfied by its PRIMARY-KEY scan order
/// (spec/design/cost.md §3), and in which **direction** — `Some(false)` for a forward (`ASC`) scan,
/// `Some(true)` for a reverse (`DESC`) scan, `None` when the sort cannot be elided.
///
/// The direction is taken from the first `ORDER BY` key; every PK-prefix key must share it (a mixed
/// `ASC`/`DESC` order is no pure scan direction). Two asymmetric coverage rules, both grounded in the
/// eager sort being a **stable sort that breaks ties in input = PK-ascending order**:
/// - **Forward (`ASC`)** allows a strict **prefix** of the PK — the remaining PK columns tie-break
///   ascending, exactly the input order the stable sort preserves (so the forward scan's
///   continuation matches).
/// - **Reverse (`DESC`)** requires the **full PK** (`order.len() >= pk.len()`): a strict DESC prefix
///   of a composite PK would have the eager sort break ties in PK-**ascending** input order, which a
///   reverse scan inverts — so reverse is restricted to the unique full key, where no ties remain.
pub(crate) fn order_satisfied_by_pk(
    table: &Table,
    offset: usize,
    order: &[SortKey],
    catalog: &Engine,
) -> Option<bool> {
    let pk = table.pk_indices();
    if pk.is_empty() {
        return None; // no PK (synthetic rowid order is not a user-visible column)
    }
    let reverse = order[0].descending; // direction comes from the first ORDER BY key's `descending` flag
    if reverse && order.len() < pk.len() {
        return None; // a reverse scan needs the full (unique) PK so no ties remain (see above)
    }
    let m = order.len().min(pk.len());
    for (
        i,
        SortKey {
            col: slot,
            descending,
            collation: coll,
            ..
        },
    ) in order.iter().take(m).enumerate()
    {
        if *descending != reverse {
            return None; // every PK-prefix key must share the scan direction (no mixed ASC/DESC)
        }
        if *slot != offset + pk[i] {
            return None; // must be the i-th PK column, in key order
        }
        // The ORDER BY key must sort by the SAME order the stored PK key realizes. A raw-byte
        // (`C`/non-text) key matches a key with no collation; a `Full`-collated key matches the
        // SAME collation; a `Skewed`/unresolvable collation never matches (the stored keys are at
        // the file's pinned version, so the scan order would be wrong for the loaded one — the
        // read-safety rule §12; recompute via the eager/streaming sort instead).
        match key_collation_ctx(catalog, &table.columns[pk[i]]) {
            None => return None,
            Some(None) => {
                if coll.is_some() {
                    return None;
                }
            }
            Some(Some(c)) => match coll {
                Some(c2) if c2.name == c.name => {}
                _ => return None,
            },
        }
    }
    Some(reverse)
}

/// Whether a frame folds only rows at or before the current row in the scan order (spec/design/
/// window.md §5.2/§6). The frame END must not look forward; a RANGE/GROUPS CURRENT-ROW end spans the
/// current peer group, which pulls in later rows unless the ordering key is unique. A ROWS frame uses
/// physical position, so it never expands to peers. The default frame (`None`, with a window ORDER BY)
/// is RANGE UNBOUNDED PRECEDING TO CURRENT ROW — safe only when the key is unique.
pub(crate) fn frame_backward_safe(frame: &Option<ResolvedFrame>, unique: bool) -> bool {
    let Some(frame) = frame else {
        return unique;
    };
    match &frame.end {
        // Strictly before the current peer group.
        ResolvedBound::UnboundedPreceding | ResolvedBound::Preceding(_) => true,
        // ROWS = the physical current row; RANGE/GROUPS = the current peer group (forward peers unless
        // the key is unique).
        ResolvedBound::CurrentRow => matches!(frame.mode, crate::ast::FrameMode::Rows) || unique,
        // Look forward.
        ResolvedBound::Following(_) | ResolvedBound::UnboundedFollowing => false,
    }
}

/// The fixed byte width of a table's stored primary key (`encode_pk_key` = the bare per-column
/// order-preserving keys concatenated, no NULL tags — a PK is `NOT NULL`), or `None` when ANY PK
/// column is variable-width (`text`/`decimal`/`bytea`) or non-scalar (range/composite),
/// or the table has no PK. Used by the secondary-index-order scan to **peel the PK suffix off the
/// END of each index entry key** (the "key-suffix skip", cost.md §3) — sound only when that suffix
/// is a known fixed length, which is exactly when this returns `Some`.
pub(crate) fn pk_storage_width(table: &Table) -> Option<usize> {
    let pk = table.pk_indices();
    if pk.is_empty() {
        return None; // a no-PK table keys on a synthetic rowid — not handled this slice
    }
    let mut w = 0usize;
    for &ci in pk {
        // A non-scalar (range/composite) or variable-width (text/decimal/…) PK suffix is not a
        // fixed peel; a fixed-width host class is (host-types.md §8).
        match table.columns[ci].ty.peel_width() {
            0 => return None,
            pw => w += pw,
        }
    }
    Some(w)
}

/// The secondary-index-order plan: walk a B-tree index in key order to satisfy an `ORDER BY` without
/// a sort, point-looking-up each row by its primary key (cost.md §3 "secondary-index order").
#[derive(Clone)]
pub(crate) struct IndexOrder {
    /// The index store's key — the exact index name.
    pub(crate) name_key: String,
    /// Fixed PK suffix width for an order-only walk ([`pk_storage_width`]).
    /// Bounded walks locate the storage key from the bound and may leave this zero.
    pub(crate) pk_width: usize,
    /// A **backward** walk (indexes.md §11.1): the `ORDER BY` reverses every key element's declared
    /// order, so the walk visits the index's tie groups (entries with equal key bytes) from the high
    /// end, each group in ascending storage-key order — the eager stable sort's PK-ascending
    /// tie-break.
    pub(crate) reverse: bool,
}

/// Reports whether a single base relation's `ORDER BY` is satisfied by walking one of its **B-tree
/// secondary indexes** (cost.md §3 "secondary-index order"), and which index, in which direction.
/// The index store holds its entries in `(indexed columns, storage key)` order, so a forward walk
/// delivers rows in each key element's declared order, ties broken by the storage key (= the PK
/// columns ascending) — exactly the eager stable sort's tie-break.
///
/// Returns every index whose key elements (column keys only) are the leading `ORDER BY` keys, in key
/// order, sorting by the column's stored key collation (`Skewed`/unresolvable → refuse, the §12
/// read-safety rule), when the table's PK is fixed-width ([`pk_storage_width`]), where:
/// - **forward**: every element key matches the element's declared direction and effective NULL
///   placement (indexes.md §11);
/// - **reverse** (indexes.md §11.1): every element key is the element's order inverted (direction
///   and NULL placement both flipped). The walk is backward over tie groups, forward within each, so
///   ties still break PK-ascending.
///
/// Either direction admits trailing `ORDER BY` keys past the index elements only as a leading prefix
/// of the PK columns, each `ASC`, by the stored key collation: the walk breaks every index tie by
/// the storage key ascending, so those keys sort exactly as the walk already does. Any other trailing
/// key, or fewer keys than elements (a strict prefix of a multi-column index ties by the remaining
/// elements, not the PK), refuses.
pub(crate) fn order_satisfied_by_indexes(
    table: &Table,
    offset: usize,
    order: &[SortKey],
    filter: Option<&RExpr>,
    catalog: &Engine,
    rel: Option<&ScopeRel>,
) -> Vec<IndexOrder> {
    let Some(pk_width) = pk_storage_width(table) else {
        return Vec::new();
    };
    // Whether the ORDER BY key sorts by the stored key form of column `ci` (§12 read safety).
    let collation_matches =
        |ci: usize, coll: &Option<std::sync::Arc<Collation>>| match key_collation_ctx(
            catalog,
            &table.columns[ci],
        ) {
            None => false, // Skewed / unresolvable — never walked for order (§12)
            Some(None) => coll.is_none(),
            Some(Some(c)) => matches!(coll, Some(c2) if c2.name == c.name),
        };
    let pk = table.pk_indices();
    let mut matching_indexes = Vec::new();
    for idx in &table.indexes {
        if idx.kind != IndexKind::Btree {
            continue; // only an ordered B-tree realizes the column order (GIN/GiST do not)
        }
        // A PARTIAL index holds only its qualifying rows (indexes.md §9), so walking it for order
        // is sound only when the WHERE implies its predicate (§9.1). The caller is a single-relation
        // scan, so no row is NULL-extended.
        if idx.predicate.is_some() {
            let implied =
                filter.is_some_and(|f| partial_index_implied(f, table, offset, idx, catalog));
            if !implied {
                continue;
            }
        }
        // ORDER-BY skip-sort is column-only this slice (matching ORDER BY against an expression
        // index key is a follow-on — indexes.md §5).
        let Some(cols) = idx.column_ordinals() else {
            continue;
        };
        // A fixed equality prefix cannot break ties or change direction.
        let mut skip = 0;
        if let (Some(rel), Some(f), Some(lead)) = (rel, filter, order.first())
            && cols.len() > 1
            && lead.col != offset + cols[0]
            && let Some(b) = build_index_access_predicate(f, rel, idx, None, catalog)
        {
            while skip < b.eq_cols.len()
                && skip + 1 < cols.len()
                && offset + cols[skip] != lead.col
                && rel.table.columns[cols[skip]].ty.is_integer()
            {
                skip += 1;
            }
        }
        let cols = &cols[skip..];
        if order.len() < cols.len() || order.len() - cols.len() > pk.len() {
            continue; // every element, then at most the PK columns (see the doc — tie-break)
        }
        // The direction comes from the first element: forward iff its key matches the declared
        // order, reverse iff it matches the inverted order.
        let first = idx.key_order(skip);
        let reverse = if order[0].descending == first.desc
            && order[0].nulls_first == first.nulls_first
        {
            false
        } else if order[0].descending != first.desc && order[0].nulls_first != first.nulls_first {
            true
        } else {
            continue;
        };
        let elements_match = cols.iter().enumerate().all(|(i, &ci)| {
            let key = &order[i];
            let declared = idx.key_order(i + skip);
            // A forward walk realizes each element's declared order, a backward walk its inverse
            // (indexes.md §11/§11.1): direction and effective NULL placement must both match.
            key.descending == (declared.desc != reverse)
                && key.nulls_first == (declared.nulls_first != reverse)
                && key.col == offset + ci
                && collation_matches(ci, &key.collation)
        });
        // Trailing keys: a leading PK prefix, ascending — the walk's tie-break (PK columns are NOT
        // NULL, so the NULL placement is a no-op).
        let tail_matches = order[cols.len()..].iter().enumerate().all(|(j, key)| {
            !key.descending && key.col == offset + pk[j] && collation_matches(pk[j], &key.collation)
        });
        if elements_match && tail_matches {
            matching_indexes.push(IndexOrder {
                name_key: idx.name.to_string(),
                pk_width,
                reverse,
            });
        }
    }
    matching_indexes.sort_by(|a, b| a.name_key.as_bytes().cmp(b.name_key.as_bytes()));
    matching_indexes
}

pub(crate) fn order_satisfied_by_index(
    table: &Table,
    offset: usize,
    order: &[SortKey],
    filter: Option<&RExpr>,
    catalog: &Engine,
) -> Option<IndexOrder> {
    order_satisfied_by_indexes(table, offset, order, filter, catalog, None)
        .into_iter()
        .next()
}

/// Inventory one GIN index when its column has an accelerable conjunct — `col @> const`,
/// `col && const`, `const = ANY(col)`, or `col = const` on an array; `col @> const`, `col ? const`,
/// `col ?| const`, or `col ?& const` on a jsonb column. Legacy selection later picks a winner.
pub(crate) fn build_gin_bound_for_index(
    filter: &RExpr,
    idx: &IndexDef,
    columns: &[Column],
    offset: usize,
) -> Option<GinBound> {
    if idx.kind != IndexKind::Gin || !crate::executor::ddl::opclass_deps_current(columns, idx) {
        // A host opclass no longer the one that built the terms: never read (§7 step 7e).
        return None;
    }
    let cols = idx.column_ordinals()?;
    // A multi-column index serves a query on any of its columns (gin.md §4.4): the first key column,
    // in key order, with a single accelerable conjunct is the bound; failing that, the first with a
    // disjunctive one (§6.3).
    let keyed: Vec<(Option<u8>, usize, GinOpclass)> = cols
        .iter()
        .enumerate()
        .filter_map(|(pos, &ci)| {
            let opclass = GinOpclass::for_type(&columns[ci].ty)?;
            Some((gin_column_tag(cols.len(), pos), offset + ci, opclass))
        })
        .collect();
    // Every key column with an accelerable conjunct, in key order: one is the ordinary bound, two or
    // more one combined gather (gin.md §4.4).
    let matched: Vec<GinArm> = keyed
        .iter()
        .filter_map(|(tag, col_global, opclass)| {
            gin_match(filter, *col_global, opclass).map(|(strategy, _)| GinArm {
                strategy,
                name_key: idx.name.to_string(),
                opclass: opclass.clone(),
                col_global: *col_global,
                tag: *tag,
            })
        })
        .collect();
    if let Some(first) = matched.first() {
        return Some(GinBound {
            name_key: idx.name.to_string(),
            opclass: first.opclass.clone(),
            strategy: first.strategy,
            col_global: first.col_global,
            or_arms: Vec::new(),
            tag: first.tag,
            and_cols: if matched.len() > 1 {
                matched
            } else {
                Vec::new()
            },
        });
    }
    // No single accelerable conjunct: an `OR` conjunct whose every arm is one (an `IN` list over the
    // column) bounds the scan by the union of the arms' gathers (gin.md §6.3).
    for (tag, col_global, opclass) in keyed {
        let Some(or) = gin_or_match(filter, col_global, &opclass) else {
            continue;
        };
        let or_arms: Vec<GinArm> = gin_or_arms(or)
            .into_iter()
            .map(|arm| {
                gin_match(arm, col_global, &opclass).map(|(strategy, _)| GinArm {
                    strategy,
                    name_key: idx.name.to_string(),
                    opclass: opclass.clone(),
                    col_global,
                    tag,
                })
            })
            .collect::<Option<_>>()?;
        return Some(GinBound {
            name_key: idx.name.to_string(),
            opclass,
            strategy: or_arms[0].strategy,
            col_global,
            or_arms,
            and_cols: Vec::new(),
            tag,
        });
    }
    None
}

/// The most key columns a GIN index takes (gin.md §4.4) — PostgreSQL's `INDEX_MAX_KEYS`; each
/// entry's column tag is one byte.
pub(crate) const GIN_MAX_KEY_COLUMNS: usize = 32;

/// The column tag a GIN index over `key_count` columns prefixes to the terms of its key position
/// `pos` (gin.md §4.4): none for a single-column index (its entries are bare terms), else the
/// position as one byte — PostgreSQL's per-entry attribute number, 0-based.
pub(crate) fn gin_column_tag(key_count: usize, pos: usize) -> Option<u8> {
    (key_count > 1).then(|| u8::try_from(pos).expect("a GIN index has at most 32 key columns"))
}

/// The `array_ops` category byte of an element term (gin.md §4, format v64): PostgreSQL's
/// `GIN_CAT_NORM_KEY`.
pub(crate) const GIN_CAT_NORM_KEY: u8 = 0x00;
/// The `array_ops` empty item's whole posting prefix (gin.md §4, format v64): PostgreSQL's
/// `GIN_CAT_EMPTY_ITEM`, carried by a row whose array has no element.
pub(crate) const GIN_CAT_EMPTY_ITEM: u8 = 0x02;

/// An opclass `term`'s posting prefix in an index (gin.md §4/§4.4): a multi-column index's column
/// `tag`, then — for `array_ops` — the element category byte, then the term. A `jsonb_ops` term is
/// its own prefix.
pub(crate) fn gin_posting_prefix(tag: Option<u8>, opclass: &GinOpclass, term: &[u8]) -> Vec<u8> {
    let mut prefix = gin_entry_start(tag, opclass, term.len());
    prefix.extend_from_slice(term);
    prefix
}

/// Reserve room for the entire entry, including the storage key on writes.
fn gin_entry_start(tag: Option<u8>, opclass: &GinOpclass, body_len: usize) -> Vec<u8> {
    let mut prefix = Vec::with_capacity(body_len + 2);
    prefix.extend(tag);
    if let GinOpclass::Array = opclass {
        prefix.push(GIN_CAT_NORM_KEY);
    }
    prefix
}

/// The empty item's posting prefix under a multi-column index's column `tag` (gin.md §4/§4.4).
pub(crate) fn gin_empty_item_prefix(tag: Option<u8>) -> Vec<u8> {
    let mut prefix = Vec::with_capacity(2);
    prefix.extend(tag);
    prefix.push(GIN_CAT_EMPTY_ITEM);
    prefix
}

/// The disjunctive GIN conjunct (gin.md §6.3): the first conjunct of the `WHERE` AND-chain that is an
/// `OR` (an `IN` list over the column desugars to one) every one of whose disjuncts — flattened left
/// to right — holds a constant accelerable conjunct on the indexed column (`gin_match`). Returns the
/// `OR` node; [`gin_or_arms`] lists its disjuncts.
pub(crate) fn gin_or_match<'a>(
    filter: &'a RExpr,
    col_global: usize,
    opclass: &GinOpclass,
) -> Option<&'a RExpr> {
    match filter {
        RExpr::And(l, r, _) => {
            gin_or_match(l, col_global, opclass).or_else(|| gin_or_match(r, col_global, opclass))
        }
        RExpr::Or(..) | RExpr::InList(..) => gin_or_arms(filter)
            .into_iter()
            .all(|arm| gin_match(arm, col_global, opclass).is_some())
            .then_some(filter),
        _ => None,
    }
}

/// The disjuncts of an `OR` node, flattened in source order.
pub(crate) fn gin_or_arms(or: &RExpr) -> Vec<&RExpr> {
    let mut arms = Vec::new();
    estimator_flatten_boolean(or, false, &mut arms);
    arms
}

/// The query node a constant GIN bound gathers from, recovered from the plan's filter at execution:
/// the single conjunct's query operand, or a disjunctive bound's `OR` node (gin.md §6.3). Plan time
/// and execution use the same matchers, so they agree on the conjunct by construction.
pub(crate) fn gin_bound_query<'a>(filter: &'a RExpr, gb: &GinBound) -> Option<&'a RExpr> {
    if !gb.and_cols.is_empty() {
        // A combined bound re-finds each column's conjunct in the whole filter (gin.md §4.4).
        return gb
            .and_cols
            .iter()
            .all(|col| gin_match(filter, col.col_global, &col.opclass).is_some())
            .then_some(filter);
    }
    if gb.or_arms.is_empty() {
        gin_match(filter, gb.col_global, &gb.opclass).map(|(_, q)| q)
    } else {
        gin_or_match_arms(filter, &gb.or_arms)
    }
}

/// The `OR` conjunct a disjunctive bound was built from, recovered at execution (gin.md §6.3): the
/// first conjunct of the AND-chain that is an `OR` whose disjuncts, flattened left to right, are
/// exactly the bound's arms, each accepted by its arm's (index, column) under the arm's strategy.
/// Plan time takes the first `OR` every arm of which resolves, so the two agree by construction.
pub(crate) fn gin_or_match_arms<'a>(filter: &'a RExpr, arms: &[GinArm]) -> Option<&'a RExpr> {
    match filter {
        RExpr::And(l, r, _) => gin_or_match_arms(l, arms).or_else(|| gin_or_match_arms(r, arms)),
        RExpr::Or(..) | RExpr::InList(..) => {
            let disjuncts = gin_or_arms(filter);
            (disjuncts.len() == arms.len()
                && disjuncts.iter().zip(arms).all(|(d, arm)| {
                    gin_match(d, arm.col_global, &arm.opclass)
                        .is_some_and(|(strategy, _)| strategy == arm.strategy)
                }))
            .then_some(filter)
        }
        _ => None,
    }
}

/// The multi-arm GIN bound of a relation with no other GIN candidate (gin.md §6.3,
/// `query.gin_bitmap_or`): the first `OR` conjunct of the AND-chain every disjunct of which resolves
/// to a GIN (index, key column) — the indexes in name byte order, each one's key columns in key
/// order, the first the single-bound matcher accepts. Each arm gathers through its own index.
pub(crate) fn build_gin_multi_arm_bound(filter: &RExpr, rel: &ScopeRel) -> Option<GinBound> {
    let mut serving: Vec<(&IndexDef, Vec<(Option<u8>, usize, GinOpclass)>)> = Vec::new();
    for idx in &rel.table.indexes {
        if idx.kind != IndexKind::Gin
            || !crate::executor::ddl::opclass_deps_current(&rel.table.columns, idx)
        {
            continue;
        }
        let Some(cols) = idx.column_ordinals() else {
            continue;
        };
        let keyed = cols
            .iter()
            .enumerate()
            .filter_map(|(pos, &ci)| {
                let opclass = GinOpclass::for_type(&rel.table.columns[ci].ty)?;
                Some((gin_column_tag(cols.len(), pos), rel.offset + ci, opclass))
            })
            .collect();
        serving.push((idx, keyed));
    }
    serving.sort_by(|a, b| a.0.name.as_bytes().cmp(b.0.name.as_bytes()));
    let resolve = |arm: &RExpr| -> Option<GinArm> {
        serving.iter().find_map(|(idx, keyed)| {
            keyed.iter().find_map(|(tag, col_global, opclass)| {
                gin_match(arm, *col_global, opclass).map(|(strategy, _)| GinArm {
                    strategy,
                    name_key: idx.name.to_string(),
                    opclass: opclass.clone(),
                    col_global: *col_global,
                    tag: *tag,
                })
            })
        })
    };
    let mut conjuncts = Vec::new();
    estimator_flatten_boolean(filter, true, &mut conjuncts);
    for conjunct in conjuncts {
        if !matches!(conjunct, RExpr::Or(..) | RExpr::InList(..)) {
            continue;
        }
        let Some(or_arms) = gin_or_arms(conjunct)
            .into_iter()
            .map(resolve)
            .collect::<Option<Vec<GinArm>>>()
        else {
            continue;
        };
        let first = &or_arms[0];
        let mut bound = GinBound {
            name_key: String::new(),
            opclass: first.opclass.clone(),
            strategy: first.strategy,
            col_global: first.col_global,
            or_arms: Vec::new(),
            and_cols: Vec::new(),
            tag: first.tag,
        };
        bound.or_arms = or_arms;
        bound.name_key = bound.index_names().join(", ");
        return Some(bound);
    }
    None
}

/// Inventory one GiST index. Every key column must have an accelerable WHERE conjunct — `&&` / `@>`
/// against a constant range for a range column, `=` against a constant for a scalar column (the first
/// such conjunct in AND-chain order, per column) — because an index row exists only when every key
/// column is non-NULL (gist.md §4.1), so a bound leaving a column unconstrained would miss rows whose
/// value there is NULL (gist.md §5.2). The bound is then the per-column conjunction. A PARTIAL GiST
/// index — a `CREATE INDEX … USING gist … WHERE`, or the backing index of a partial `EXCLUDE … WHERE`
/// — holds only its qualifying rows, so it is a candidate only when the WHERE implies its predicate
/// (gist.md §5.1, the indexes.md §9.1 prover). A strict probe on a column rejects NULL-extended
/// rows. A functional key needs the additional outer-join guard below.
pub(crate) fn build_gist_bound_for_index(
    filter: &RExpr,
    idx: &IndexDef,
    rel: &ScopeRel,
    catalog: &Engine,
) -> Option<GistBound> {
    if idx.kind != IndexKind::Gist {
        return None;
    }
    let table = rel.catalog_table();
    let has_expr = !idx.all_columns();
    // A constructor or COALESCE can turn a NULL-extended row into a match.
    if has_expr && rel.presence.nullable() {
        return None;
    }
    let mut resolved = if has_expr || idx.predicate.is_some() {
        // Also checks stored function, time zone, result type and opclass dependencies.
        let rindex = catalog.resolve_index(table, idx).ok()?;
        if let Some(pred) = &rindex.predicate
            && !filter_implies_predicate(filter, pred, rel.offset)
        {
            return None;
        }
        Some(rindex.keys.into_iter())
    } else {
        crate::executor::ddl::verify_opclass_deps(table, idx).ok()?;
        None
    };
    let columns = &table.columns;
    let mut comps = Vec::with_capacity(idx.keys.len());
    for (k, name) in idx.keys.iter().zip(idx.gist_key_names(columns)) {
        let col_ty = k.gist_type(columns);
        let key = match resolved.as_mut().and_then(Iterator::next) {
            Some(ResolvedKey::Expr(expr, ..)) => GistKey::Expr(std::rc::Rc::new(expr), rel.offset),
            _ => GistKey::Column(rel.offset + k.as_column()?),
        };
        if let Type::Host(h) = col_ty
            && !h.gist_scalar()
        {
            // A host operator or scalar predicate listed on the selected class.
            let e = h.entry.as_ref()?;
            if e.unavailable.is_some() {
                return None;
            }
            let g = e.gist_named(name)?.clone();
            gist_host_match(filter, &key, &g, None)?;
            comps.push(GistComp {
                strategy: crate::gist::GistStrategy::Host,
                key,
                scalar_type: None,
                host_key: None,
                host: Some(g),
            });
        } else if col_ty.range_element().is_some() {
            let (strategy, _) = gist_match(filter, &key)?;
            comps.push(GistComp {
                strategy,
                key,
                scalar_type: None,
                host_key: None,
                host: None,
            });
        } else if is_gist_scalar_type(col_ty) {
            gist_scalar_match(filter, &key)?;
            comps.push(GistComp {
                strategy: crate::gist::GistStrategy::Equal,
                key,
                scalar_type: Some(col_ty.scalar()),
                host_key: host_key_use(col_ty),
                host: None,
            });
        } else {
            return None;
        }
    }
    Some(GistBound {
        name_key: idx.name.to_string(),
        host_on: None,
        comps,
    })
}

/// Find the first WHERE AND-chain conjunct that a GiST `range_ops` index on `key`
/// accelerates (spec/design/gist.md §5): `col && Q` (overlap) or `col @> Q` (contains), or either
/// written with the column on the right through the operator's commutator (`Q && col`,
/// `Q <@ col`). `Q @> col` is `col <@ Q`, which range_ops does not accelerate. `Q` must be a
/// **constant** (re-evaluable per scan, not per row). The other range operators stay full-scan this
/// slice (gist.md §5). Returns the descent strategy and a reference to the constant query operand —
/// used at plan time (the strategy) and exec time (recover the operand from `plan.filter`), so the
/// two agree on the same conjunct by construction.
pub(crate) fn gist_match<'a>(
    filter: &'a RExpr,
    key: &GistKey,
) -> Option<(crate::gist::GistStrategy, &'a RExpr)> {
    gist_match_operand(filter, key, rexpr_is_constant)
}

/// A bare column of a physical-left relation. A reordered join can have gaps
/// in its prefix's logical column slots.
pub(crate) fn gist_sibling_column(q: &RExpr, ranges: &[(usize, usize)]) -> bool {
    matches!(q, RExpr::Column(i) if ranges.iter().any(|(start, end)| *i >= *start && *i < *end))
}

pub(crate) fn gist_sibling_match<'a>(
    filter: &'a RExpr,
    key: &GistKey,
    sibling_columns: &[(usize, usize)],
) -> Option<(crate::gist::GistStrategy, &'a RExpr)> {
    gist_match_operand(filter, key, |q| gist_sibling_column(q, sibling_columns))
}

fn gist_match_operand<'a, F>(
    filter: &'a RExpr,
    key: &GistKey,
    query_ok: F,
) -> Option<(crate::gist::GistStrategy, &'a RExpr)>
where
    F: Fn(&RExpr) -> bool + Copy,
{
    match filter {
        RExpr::And(l, r, _) => {
            gist_match_operand(l, key, query_ok).or_else(|| gist_match_operand(r, key, query_ok))
        }
        // `col OP Q` takes OP's strategy (&& or @>); `Q OP col` is `col OP' Q` for OP's commutator
        // OP' (catalog data: `Q && col` is `col && Q`, `Q <@ col` is `col @> Q` —
        // builtin-registration.md §3.3 item 6).
        RExpr::RangeOp { op, args, .. } if args.len() == 2 => {
            let sym = range_op_symbol(*op)?;
            if key.matches(&args[0])
                && query_ok(&args[1])
                && let Some(s) = gist_range_strategy(sym)
            {
                return Some((s, &args[1]));
            }
            let c = commutator_symbol(sym)?;
            if key.matches(&args[1]) && query_ok(&args[0]) {
                return gist_range_strategy(c).map(|s| (s, &args[0]));
            }
            None
        }
        _ => None,
    }
}

/// The range_ops strategy serving `col op Q` (gist.md §5): `&&` and `@>` over two ranges.
fn gist_range_strategy(symbol: &str) -> Option<crate::gist::GistStrategy> {
    use crate::gist::GistStrategy;
    match symbol {
        "&&" => Some(GistStrategy::Overlaps),
        "@>" => Some(GistStrategy::Contains),
        _ => None,
    }
}

/// The array_ops strategy serving `col op Q` (gin.md §2).
fn gin_array_strategy(symbol: &str) -> Option<GinStrategy> {
    match symbol {
        "@>" => Some(GinStrategy::Contains),
        "<@" => Some(GinStrategy::ContainedBy),
        "&&" => Some(GinStrategy::Overlaps),
        _ => None,
    }
}

/// Find the first WHERE AND-chain conjunct that a GiST scalar `=` opclass on `key`
/// accelerates (spec/design/gist.md §6): `col = Q` where `Q` is a **constant** (re-evaluable per
/// scan, not per row). Equality is commutative — the column may be either operand. `<>` and the
/// inequalities are not accelerated (a GiST `=` opclass has only the equal strategy). Returns the
/// `Equal` strategy and a reference to the constant operand (recovered at exec from `plan.filter`,
/// so plan and exec agree on the same conjunct by construction — the `gist_match` precedent).
pub(crate) fn gist_scalar_match<'a>(
    filter: &'a RExpr,
    key: &GistKey,
) -> Option<(crate::gist::GistStrategy, &'a RExpr)> {
    gist_scalar_match_operand(filter, key, rexpr_is_constant)
}

pub(crate) fn gist_scalar_sibling_match<'a>(
    filter: &'a RExpr,
    key: &GistKey,
    sibling_columns: &[(usize, usize)],
) -> Option<(crate::gist::GistStrategy, &'a RExpr)> {
    gist_scalar_match_operand(filter, key, |q| gist_sibling_column(q, sibling_columns))
}

fn gist_scalar_match_operand<'a, F>(
    filter: &'a RExpr,
    key: &GistKey,
    query_ok: F,
) -> Option<(crate::gist::GistStrategy, &'a RExpr)>
where
    F: Fn(&RExpr) -> bool + Copy,
{
    use crate::gist::GistStrategy;
    match filter {
        RExpr::And(l, r, _) => gist_scalar_match_operand(l, key, query_ok)
            .or_else(|| gist_scalar_match_operand(r, key, query_ok)),
        RExpr::Compare {
            op: CmpOp::Eq,
            lhs,
            rhs,
            ..
        } => {
            if key.matches(lhs) && query_ok(rhs) {
                Some((GistStrategy::Equal, rhs.as_ref()))
            } else if key.matches(rhs) && query_ok(lhs) {
                Some((GistStrategy::Equal, lhs.as_ref()))
            } else {
                None
            }
        }
        _ => None,
    }
}

/// Query inputs borrowed from the current filter. A host predicate prepares one bound
/// test over its non-key arguments. No argument values live in the cached plan.
pub(crate) enum GistOperand<'a> {
    Native(&'a RExpr),
    Operator {
        query: &'a RExpr,
        symbol: &'a str,
        slot: Option<&'a SigType>,
    },
    Predicate {
        function: usize,
        args: Vec<&'a RExpr>,
        indexed: usize,
        prepare: &'a crate::HostGistPrepare,
    },
}

/// Recover every component's operands in key order for SELECT, UPDATE and DELETE.
pub(crate) fn gist_query_operands<'a>(
    filter: &'a RExpr,
    gb: &'a GistBound,
) -> Vec<Option<GistOperand<'a>>> {
    gb.comps
        .iter()
        .map(|c| match c.strategy {
            crate::gist::GistStrategy::Host => {
                gist_host_match(filter, &c.key, c.host.as_ref()?, None)
            }
            crate::gist::GistStrategy::Equal => {
                gist_scalar_match(filter, &c.key).map(|(_, q)| GistOperand::Native(q))
            }
            _ => gist_match(filter, &c.key).map(|(_, q)| GistOperand::Native(q)),
        })
        .collect()
}

/// Find the first WHERE AND-chain conjunct that a GIN index on `col_global` accelerates
/// (spec/design/gin.md §6): for `array_ops`, `col @> Q` (contains), `col && Q` (overlaps),
/// `c = ANY(col)` (membership), or `col = Q` (exact array equality); for `jsonb_ops` (§2.1),
/// `col @> Q` / `Q <@ col`, `col ? k`, `col ?| K`, or `col ?& K` — where the query operand is a **constant**
/// (references no column / outer / subquery — re-evaluable per scan, not per row). `@>` is
/// asymmetric (the indexed column must be the LEFT operand — `Q @> col` is the non-accelerated
/// `<@`); `&&` and array `=` are symmetric (the column may be either operand). Returns the
/// strategy and a reference to the constant query operand. Used both at plan time (for the
/// strategy) and exec time (to recover the operand from `plan.filter`), so the two agree on the
/// same conjunct by construction.
pub(crate) fn gin_match<'a>(
    filter: &'a RExpr,
    col_global: usize,
    opclass: &GinOpclass,
) -> Option<(GinStrategy, &'a RExpr)> {
    match opclass {
        // A correlated subquery's outer columns are fixed for one execution (gin.md §6).
        GinOpclass::Array => gin_match_operand(filter, col_global, rexpr_is_correlated_constant),
        GinOpclass::Jsonb => {
            gin_jsonb_match_operand(filter, col_global, rexpr_is_correlated_constant)
        }
        GinOpclass::Host(g) => {
            gin_host_match_operand(filter, col_global, g, rexpr_is_correlated_constant)
        }
    }
}

pub(crate) fn gin_sibling_match<'a>(
    filter: &'a RExpr,
    col_global: usize,
    opclass: &GinOpclass,
    sibling_columns: &[(usize, usize)],
) -> Option<(GinStrategy, &'a RExpr)> {
    // An expression over earlier-sibling columns (and outer columns, params, literals) reading at
    // least one sibling column (gin.md §6.1).
    let is_sibling = |i: usize| {
        sibling_columns
            .iter()
            .any(|(start, end)| i >= *start && i < *end)
    };
    let sibling = |q: &RExpr| rexpr_is_sibling_expression(q, &is_sibling);
    match opclass {
        GinOpclass::Array => gin_match_operand(filter, col_global, sibling),
        GinOpclass::Jsonb => gin_jsonb_match_operand(filter, col_global, sibling),
        GinOpclass::Host(g) => gin_host_match_operand(filter, col_global, g, sibling),
    }
}

/// A host GIN opclass's conjunct shapes (builtin-registration.md §7 step 7e): `col SYM q` over an
/// operator it lists, or `q SYM' col` for the commutator SYM' of one. The strategy is the
/// operator's position in the opclass.
fn gin_host_match_operand<'a, F>(
    filter: &'a RExpr,
    col_global: usize,
    g: &crate::host_type::HostGinEntry,
    query_ok: F,
) -> Option<(GinStrategy, &'a RExpr)>
where
    F: Fn(&RExpr) -> bool + Copy,
{
    match filter {
        RExpr::And(l, r, _) => gin_host_match_operand(l, col_global, g, query_ok)
            .or_else(|| gin_host_match_operand(r, col_global, g, query_ok)),
        // GIN skips NULL inputs and calls on rejected rows. Check the actual
        // operator even when the strategy belongs to its commutator.
        RExpr::HostFunc {
            name,
            args,
            op: Some(op),
            strict: true,
            volatile: false,
            ..
        } if args.len() == 2 => {
            if is_column(&args[0], col_global)
                && query_ok(&args[1])
                && let Some(i) = g.op_index(name, &op.right)
            {
                return Some((GinStrategy::Host(i), &args[1]));
            }
            // The commutator of `q SYM col` is registered over (col's type, q's type).
            match &op.commutator {
                Some(c) if is_column(&args[1], col_global) && query_ok(&args[0]) => g
                    .op_index(c, &op.left)
                    .map(|i| (GinStrategy::Host(i), &args[0])),
                _ => None,
            }
        }
        _ => None,
    }
}

/// The `jsonb_ops` conjunct shapes (gin.md §2.1): the containment node with the indexed column as
/// the CONTAINING operand (`col @> Q`, and `Q <@ col`, which resolves to the same node), and the
/// key-existence operators with the column as the base. The recovered operand is `Q` / `k` / `K`.
fn gin_jsonb_match_operand<F>(
    filter: &RExpr,
    col_global: usize,
    query_ok: F,
) -> Option<(GinStrategy, &RExpr)>
where
    F: Fn(&RExpr) -> bool + Copy,
{
    match filter {
        RExpr::And(l, r, _) => gin_jsonb_match_operand(l, col_global, query_ok)
            .or_else(|| gin_jsonb_match_operand(r, col_global, query_ok)),
        RExpr::JsonContains { a, b } => (is_column(a, col_global) && query_ok(b))
            .then_some((GinStrategy::JsonContains, b.as_ref())),
        RExpr::JsonHasKey { kind, base, arg } if is_column(base, col_global) && query_ok(arg) => {
            let strategy = match kind {
                HasKeyKind::One => GinStrategy::JsonHasKey,
                HasKeyKind::Any => GinStrategy::JsonHasAnyKey,
                HasKeyKind::All => GinStrategy::JsonHasAllKeys,
            };
            Some((strategy, arg.as_ref()))
        }
        // `col @? P` / `col @@ P` (gin.md §2.2): only the operators — the jsonpath functions take
        // vars and a silent flag, and PostgreSQL indexes neither.
        RExpr::JsonPathFn {
            kind: kind @ (JsonPathFnKind::ExistsSilent | JsonPathFnKind::MatchSilent),
            tz: false,
            args,
        } if args.len() == 2 && is_column(&args[0], col_global) && query_ok(&args[1]) => {
            let strategy = if *kind == JsonPathFnKind::ExistsSilent {
                GinStrategy::JsonPathExists
            } else {
                GinStrategy::JsonPathMatch
            };
            Some((strategy, &args[1]))
        }
        _ => None,
    }
}

fn gin_match_operand<F>(
    filter: &RExpr,
    col_global: usize,
    query_ok: F,
) -> Option<(GinStrategy, &RExpr)>
where
    F: Fn(&RExpr) -> bool + Copy,
{
    match filter {
        RExpr::And(l, r, _) => gin_match_operand(l, col_global, query_ok)
            .or_else(|| gin_match_operand(r, col_global, query_ok)),
        // `col OP Q` takes OP's strategy; `Q OP col` is `col OP' Q` for OP's commutator OP'
        // (catalog data: @> and <@ commute, && commutes with itself — gin.md §2,
        // builtin-registration.md §3.3 item 6).
        RExpr::ArrayFunc { func, args, .. }
            if args.len() == 2 && array_func_symbol(func).is_some() =>
        {
            let sym = array_func_symbol(func)?;
            if is_column(&args[0], col_global)
                && query_ok(&args[1])
                && let Some(s) = gin_array_strategy(sym)
            {
                return Some((s, &args[1]));
            }
            let c = commutator_symbol(sym)?;
            if is_column(&args[1], col_global) && query_ok(&args[0]) {
                return gin_array_strategy(c).map(|s| (s, &args[0]));
            }
            None
        }
        // `col = Q` — exact array equality (gin.md §6). Commutative: the column may be either
        // operand, the constant array `Q` the other. Recovered query operand is `Q`; `gin_bound_rows`
        // reads it via `Equal` (the @>-superset gather + the residual `=`). `<>` is NOT matched
        // (only `CmpOp::Eq`). When the column is an array, the other constant operand is necessarily
        // an array too (resolve rejects an array/scalar `=`), so `Q` is always an array here.
        RExpr::Compare {
            op: CmpOp::Eq,
            lhs,
            rhs,
            ..
        } => {
            if is_column(lhs, col_global) && query_ok(rhs) {
                Some((GinStrategy::Equal, rhs.as_ref()))
            } else if is_column(rhs, col_global) && query_ok(lhs) {
                Some((GinStrategy::Equal, lhs.as_ref()))
            } else {
                None
            }
        }
        // `c = ANY(col)` — the array spelling of membership (gin.md §6): the GIN column must be
        // ANY's ARRAY operand and `c` (the scalar `lhs`) a constant. Only `= ANY` (not `= ALL`,
        // not any other comparison/quantifier — those are not a single-term posting gather). The
        // recovered query operand is the scalar `c`; `gin_bound_rows` reads it via `Member`.
        RExpr::Quantified {
            op: CmpOp::Eq,
            all: false,
            lhs,
            array,
            ..
        } if is_column(array, col_global) && query_ok(lhs) => {
            Some((GinStrategy::Member, lhs.as_ref()))
        }
        _ => None,
    }
}

/// Is `e` a reference to the column at global scope index `col_global`?
pub(crate) fn is_column(e: &RExpr, col_global: usize) -> bool {
    matches!(e, RExpr::Column(i) if *i == col_global)
}

/// Is `e` a **constant** expression — evaluable without a current/outer row (so its value is the
/// same for every scanned row, computable once)? False for any column, correlated outer column, or
/// subquery; true for literals, params, and pure operations over them. Used to admit a GIN query
/// operand `Q` (spec/design/gin.md §6: a constant query only this slice).
pub(crate) fn rexpr_is_constant(e: &RExpr) -> bool {
    rexpr_available(e, &|_| false, false)
}

/// Is `e` a **correlated constant** — constant except for outer columns of an enclosing query
/// (spec/design/gin.md §6, `query.gin_correlated`)? An outer column is fixed for one execution of a
/// correlated subquery, so a GIN bound evaluates such an operand once per execution, at scan open.
pub(crate) fn rexpr_is_correlated_constant(e: &RExpr) -> bool {
    rexpr_available(e, &|_| false, true)
}

/// Is `e` an earlier-sibling **expression** of an index-nested-loop inner (gin.md §6.1,
/// `query.gin_sibling_expression`): every column it reads is an earlier sibling's (`col_ok`), it may
/// read outer columns, and it reads at least one sibling column (else it is a constant operand)?
pub(crate) fn rexpr_is_sibling_expression(e: &RExpr, col_ok: &dyn Fn(usize) -> bool) -> bool {
    rexpr_available(e, col_ok, true) && !rexpr_is_correlated_constant(e)
}

/// Is `e` evaluable once before the scan — reading only the columns `col_ok` admits, outer columns
/// when `outer`, literals, params, and non-volatile operations over them, built-in or host?
pub(crate) fn rexpr_available(e: &RExpr, col_ok: &dyn Fn(usize) -> bool, outer: bool) -> bool {
    match e {
        RExpr::Column(i) => col_ok(*i),
        RExpr::OuterColumn { .. } => outer,
        RExpr::Subquery { .. } => false,
        // An uncorrelated subquery is one value per statement, as its folded constant was; an IN /
        // quantified one is constant when its left operand is.
        RExpr::InitPlan { lhs, .. } => lhs
            .as_deref()
            .is_none_or(|x| rexpr_available(x, col_ok, outer)),
        // A DateClock is row-independent but EXECUTION-scoped (the transaction clock + session
        // zone) — conservatively not a "constant", so no plan-time consumer ever evaluates it
        // without a live statement environment (date.md §6).
        RExpr::DateClock { .. } => false,
        // A host function, operator or registered cast is a plan-time constant over constant
        // arguments exactly as a built-in call is: unless it is declared volatile (planner.md §3.7,
        // builtin-registration.md §3.3 item 2).
        RExpr::HostFunc { volatile: true, .. } => false,
        // A volatile built-in (entropy, the per-call clock, the sequence functions — the catalog
        // volatility of the resolved overload) yields a new value per evaluation, so it is never a
        // one-time constant: an index operand built from it would be evaluated once for the gather
        // and again per row by the residual (gin.md §6).
        RExpr::ScalarFunc { volatile: true, .. } => false,
        RExpr::ConstInt(..)
        | RExpr::ConstBool(_)
        | RExpr::ConstText(_)
        | RExpr::ConstBpchar(_)
        | RExpr::ConstDecimal(_)
        | RExpr::ConstFloat32(_)
        | RExpr::ConstFloat64(_)
        | RExpr::ConstEnum(_)
        | RExpr::ConstHost(_)
        | RExpr::ConstJsonPath(_)
        | RExpr::ConstJson(_)
        | RExpr::ConstJsonb(_)
        | RExpr::ConstTimestamp(_)
        | RExpr::ConstTimestamptz(_)
        | RExpr::ConstTime(_)
        | RExpr::ConstDate(_)
        | RExpr::ConstInterval(_)
        | RExpr::ConstNull
        | RExpr::ConstArray(_)
        | RExpr::ConstRange(_)
        | RExpr::Param(_) => true,
        RExpr::Row(xs) | RExpr::Array { elems: xs, .. } => {
            xs.iter().all(|x| rexpr_available(x, col_ok, outer))
        }
        RExpr::Field { base, .. } => rexpr_available(base, col_ok, outer),
        RExpr::Subscript {
            base, subscripts, ..
        } => {
            rexpr_available(base, col_ok, outer)
                && subscripts
                    .iter()
                    .flat_map(subscript_bounds)
                    .all(|x| rexpr_available(x, col_ok, outer))
        }
        // A domain cast is never folded: its check runs where it is evaluated (domain.md §4).
        RExpr::DomainCoerce { .. } | RExpr::AssignCoerce { .. } => false,
        RExpr::Cast { inner, .. }
        | RExpr::ArrayCast { inner, .. }
        | RExpr::CompositeCast { inner, .. }
        | RExpr::RowFloat { inner, .. }
        | RExpr::HostTypmod { inner, .. } => rexpr_available(inner, col_ok, outer),
        RExpr::Neg { operand, .. } => rexpr_available(operand, col_ok, outer),
        RExpr::Not(x, _) => rexpr_available(x, col_ok, outer),
        RExpr::Casing { arg, .. } => rexpr_available(arg, col_ok, outer),
        RExpr::AtTimeZone { zone, value, .. } => {
            rexpr_available(zone, col_ok, outer) && rexpr_available(value, col_ok, outer)
        }
        RExpr::DateTrunc {
            unit, value, zone, ..
        } => {
            rexpr_available(unit, col_ok, outer)
                && rexpr_available(value, col_ok, outer)
                && zone
                    .as_ref()
                    .is_none_or(|z| rexpr_available(z, col_ok, outer))
        }
        RExpr::Extract { value, .. } => rexpr_available(value, col_ok, outer),
        RExpr::DateConvert { inner, .. } => rexpr_available(inner, col_ok, outer),
        RExpr::Arith { lhs, rhs, .. }
        | RExpr::Compare { lhs, rhs, .. }
        | RExpr::Distinct { lhs, rhs, .. }
        | RExpr::Like { lhs, rhs, .. }
        | RExpr::Regex { lhs, rhs, .. }
        | RExpr::And(lhs, rhs, _)
        | RExpr::Or(lhs, rhs, _) => {
            rexpr_available(lhs, col_ok, outer) && rexpr_available(rhs, col_ok, outer)
        }
        RExpr::InList(operands) => operands.iter().all(|x| rexpr_available(x, col_ok, outer)),
        RExpr::JsonGet { base, arg, .. }
        | RExpr::JsonHasKey { base, arg, .. }
        | RExpr::JsonDelete { base, arg, .. } => {
            rexpr_available(base, col_ok, outer) && rexpr_available(arg, col_ok, outer)
        }
        RExpr::JsonContains { a, b } | RExpr::JsonConcat { a, b } => {
            rexpr_available(a, col_ok, outer) && rexpr_available(b, col_ok, outer)
        }
        RExpr::IsNull { operand, .. }
        | RExpr::IsJson { operand, .. }
        | RExpr::IsBoolean { operand, .. }
        | RExpr::JsonCtor { operand, .. } => rexpr_available(operand, col_ok, outer),
        RExpr::Case { arms, els, .. } => {
            arms.iter().all(|(c, r)| {
                rexpr_available(c, col_ok, outer) && rexpr_available(r, col_ok, outer)
            }) && rexpr_available(els, col_ok, outer)
        }
        RExpr::Coalesce { args, .. }
        | RExpr::GreatestLeast { args, .. }
        | RExpr::NullIf { args, .. }
        | RExpr::ScalarFunc { args, .. }
        | RExpr::HostFunc { args, .. }
        | RExpr::EnumFunc { args, .. }
        | RExpr::ArrayFunc { args, .. }
        | RExpr::RangeFunc { args, .. }
        | RExpr::RegexFunc { args, .. }
        | RExpr::RangeCtor { args, .. }
        | RExpr::RangeOp { args, .. }
        | RExpr::RangeSetOp { args, .. }
        | RExpr::Variadic { args, .. }
        | RExpr::JsonBuild { args, .. }
        | RExpr::JsonSetInsert { args, .. }
        | RExpr::JsonObjectFromArrays { args, .. }
        | RExpr::JsonImage { args, .. }
        | RExpr::JsonPathFn { args, .. } => args.iter().all(|x| rexpr_available(x, col_ok, outer)),
        RExpr::JsonSqlFn {
            ctx,
            path,
            passing,
            on_empty_default,
            on_error_default,
            ..
        } => {
            rexpr_available(ctx, col_ok, outer)
                && rexpr_available(path, col_ok, outer)
                && passing
                    .iter()
                    .chain(on_empty_default.as_deref())
                    .chain(on_error_default.as_deref())
                    .all(|x| rexpr_available(x, col_ok, outer))
        }
        RExpr::InValues { lhs, .. } => rexpr_available(lhs, col_ok, outer),
        RExpr::Quantified { lhs, array, .. }
        | RExpr::WidthBucketArray {
            operand: lhs,
            thresholds: array,
            ..
        } => rexpr_available(lhs, col_ok, outer) && rexpr_available(array, col_ok, outer),
    }
}

/// A secondary-index entry key (spec/design/indexes.md §3): each indexed column as the
/// One key element of an index resolved for a statement's maintenance (spec/design/indexes.md §4):
/// a plain column (by ordinal — encoded from `columns[ord].ty` + `colls[ord]`), or a resolved
/// **expression** carrying its `RExpr`, its encoding [`Type`], and its collation (evaluated against
/// each row, unmetered, to yield the key value). Built once per statement by
/// [`Engine::resolve_index`](super::Engine) from an [`IndexDef`].
pub(crate) enum ResolvedKey {
    Column(usize),
    Expr(RExpr, Type, Option<std::sync::Arc<Collation>>),
}

/// An index resolved for one statement's maintenance: the def's identity (name / unique / kind)
/// plus its per-element [`ResolvedKey`]s. Owned (no borrow of the catalog) so the write paths can
/// mutate stores while holding it. GIN indexes always use column keys.
pub(crate) struct ResolvedIndex {
    pub name: String,
    pub unique: bool,
    pub kind: IndexKind,
    pub keys: Vec<ResolvedKey>,
    /// Selected bound codecs, one per GiST key (empty for other methods).
    pub gist_ops: Vec<crate::gist::GistOpclass>,
    /// Each key element's sort order (indexes.md §11), parallel to `keys` (always full length here):
    /// the entry slot of element `i` is the encoding.md §2.16 ordered slot under `orders[i]`.
    pub orders: Vec<KeyOrder>,
    /// A **partial** index's resolved `WHERE predicate` (spec/design/indexes.md §9): evaluated
    /// against each row (unmetered, like a key expression), a row is indexed / constrained **only**
    /// when it is TRUE. `None` for an ordinary (full) index — every row is indexed.
    pub predicate: Option<RExpr>,
}

impl ResolvedIndex {
    /// The plain-column ordinals of a GIN index.
    fn column_ordinals(&self) -> Vec<usize> {
        self.keys
            .iter()
            .map(|k| match k {
                ResolvedKey::Column(c) => *c,
                ResolvedKey::Expr(..) => unreachable!("GIN index keys are plain columns"),
            })
            .collect()
    }
}

/// The order-preserving key [`Type`] an index-expression result encodes under, or `None` when the
/// result type is not key-encodable (a composite / json / unknown result — `0A000` at CREATE INDEX).
/// Every scalar is keyable (encoding.md §2); a keyable-scalar-element array/range is too.
pub(crate) fn resolved_to_key_type(rt: &ResolvedType) -> Option<Type> {
    Some(match rt {
        ResolvedType::Int(st) | ResolvedType::Float(st) => Type::Scalar(*st),
        ResolvedType::Bool => Type::Scalar(ScalarType::Bool),
        ResolvedType::Text => Type::Scalar(ScalarType::Text),
        ResolvedType::Bpchar => Type::Scalar(ScalarType::Bpchar),
        ResolvedType::Decimal => Type::Scalar(ScalarType::Decimal),
        ResolvedType::Array(elem) => {
            let et = resolved_to_key_type(elem)?;
            if !is_keyable_scalar(&et) && !et.is_enum() && !et.is_host() {
                return None; // a composite-element array is not keyable
            }
            Type::Array(Box::new(et))
        }
        // A host value keys by its class or custom key (host-types.md §8); a non-comparable one
        // (json) has none, nor yet does the jsonb class (host-types.md §2.3; layout-classes.md
        // §13.7 7j item 3).
        ResolvedType::Host(h) if !h.keyable() => return None,
        ResolvedType::Host(h) => Type::of_entry(h),
        // An enum keys by its label's sort key (encoding.md §2.17).
        ResolvedType::Enum(e) => Type::Enum(crate::types::EnumRef {
            name: e.name.clone(),
        }),
        ResolvedType::Range(elem) => Type::Range(Box::new(resolved_to_key_type(elem)?)),
        ResolvedType::Null | ResolvedType::Composite(_) => return None,
    })
}

/// One key element's value + encoding type + collation for a row: the column value (a column key)
/// or the evaluated expression (an expression key — unmetered, `env` for the immutable eval).
/// Index key evaluation is unmetered (cost.md §3), so a throwaway [`Meter`] absorbs the eval charge.
/// The **bare** order-preserving key bytes for one index-key slot (a column ordinal or an
/// expression key) of `row`, or `None` when the slot value is SQL-NULL (the caller writes the §2.2
/// tag: `0x01` NULL for an entry key, or short-circuits to `None` for a uniqueness prefix). A column
/// key uses the store's resolved [`ColType`] (`col_types[ci]`), so a **composite** column recurses
/// into its field codec (encoding.md §2.15); an expression key is never composite, so it stays on
/// the by-name [`encode_typed_key`]. Maintenance eval is unmetered (cost.md §3).
fn index_slot_key(
    key: &ResolvedKey,
    col_types: &[ColType],
    colls: &[Option<std::sync::Arc<Collation>>],
    row: &Row,
    env: &EvalEnv,
) -> Result<Option<Vec<u8>>> {
    match key {
        ResolvedKey::Column(ci) => match &row[*ci] {
            Value::Null => Ok(None),
            v => Ok(Some(encode_key_ct(
                &col_types[*ci],
                v,
                colls[*ci].as_deref(),
            )?)),
        },
        ResolvedKey::Expr(rx, ty, coll) => {
            let mut m = env.exec.session.scratch_meter(); // maintenance eval is unmetered (cost.md §3)
            match rx.eval(row, env, &mut m)? {
                Value::Null => Ok(None),
                v => Ok(Some(encode_typed_key(ty, &v, coll.as_deref())?)),
            }
        }
    }
}

/// encoding.md §2.2 nullable slot — `0x00` + the type's bare order-preserving key bytes when
/// present, the lone `0x01` for NULL (always tagged, even for a NOT NULL column) — then the
/// row's storage key as the suffix. A column key's value may be **deferred** (`Unfetched`): a
/// variable-width key column (`text`/`bytea`/`decimal`/a container) whose value spilled when its
/// table record exceeded `RECORD_MAX` is lazily fetched once its leaf faults in from disk, and an
/// UPDATE's new row carries unassigned columns over from the old row still deferred. The key
/// encoders resolve it through [`resident`], so maintenance computes the same entry bytes the
/// INSERT wrote. An expression key evaluates against the row (spec/design/indexes.md §4); a
/// referenced spilled value faults in through the evaluator's `Unfetched` backstop.
pub(crate) fn index_entry_key(
    col_types: &[ColType],
    colls: &[Option<std::sync::Arc<Collation>>],
    rindex: &ResolvedIndex,
    storage_key: &[u8],
    row: &Row,
    env: &EvalEnv,
) -> Result<Vec<u8>> {
    let mut out = Vec::new();
    for (key, &order) in rindex.keys.iter().zip(&rindex.orders) {
        // The §2.16 ordered slot: the order's presence tag + the slot's order-preserving key
        // (range-aware §2.11, composite §2.15, collated-text-aware §2.12), inverted for DESC — or
        // the order's NULL byte.
        let bytes = index_slot_key(key, col_types, colls, row, env)?;
        order.push_slot(&mut out, bytes.as_deref());
    }
    out.extend_from_slice(storage_key);
    Ok(out)
}

/// Whether a row is indexed by `rindex` (spec/design/indexes.md §9): always for an ordinary index,
/// and for a **partial** index iff its `WHERE predicate` evaluates to **TRUE** (the 3VL WHERE rule —
/// FALSE and NULL are excluded). The predicate eval is unmetered maintenance work (like a key
/// expression's — cost.md §3), so a throwaway [`Meter`] absorbs its charge.
pub(crate) fn index_row_qualifies(
    rindex: &ResolvedIndex,
    row: &Row,
    env: &EvalEnv,
) -> Result<bool> {
    match &rindex.predicate {
        None => Ok(true),
        Some(pred) => {
            let mut m = env.exec.session.scratch_meter(); // maintenance eval is unmetered (cost.md §3)
            pred.eval_filter(row, env, &mut m)
        }
    }
}

/// The index entries a row contributes (spec/design/gin.md §4/§5): exactly one for an ordered
/// (B-tree) index — the §3 nullable-slot entry key — or one per DISTINCT non-NULL element for a
/// GIN index. Every write path (build, INSERT, DELETE, UPDATE) treats an index uniformly as "a
/// row maps to a set of entries." A **partial** index contributes the **empty** set for a row whose
/// predicate is not TRUE (spec/design/indexes.md §9), which is what makes INSERT/DELETE/UPDATE
/// maintenance uniform (the UPDATE old-set/new-set diff handles a row entering/leaving/moving for
/// free). `colls` (column-ordinal-indexed) selects each text key column's collated form (§2.12);
/// a GIN term is always the `C` key (gin.md §4.2), so a GIN index never collates. `env` evaluates any expression key
/// element or the partial predicate (B-tree and GiST).
pub(crate) fn index_entry_keys(
    columns: &[Column],
    col_types: &[ColType],
    colls: &[Option<std::sync::Arc<Collation>>],
    rindex: &ResolvedIndex,
    storage_key: &[u8],
    row: &Row,
    env: &EvalEnv,
) -> Result<Vec<Vec<u8>>> {
    if !index_row_qualifies(rindex, row, env)? {
        return Ok(Vec::new()); // partial index: a non-qualifying row contributes no entry
    }
    Ok(match rindex.kind {
        IndexKind::Btree => vec![index_entry_key(
            col_types,
            colls,
            rindex,
            storage_key,
            row,
            env,
        )?],
        IndexKind::Gin => gin_entries(
            columns,
            col_types,
            &rindex.column_ordinals(),
            storage_key,
            row,
        )?,
        IndexKind::Gist => gist_entries(
            rindex.keys.iter().map(|key| match key {
                ResolvedKey::Column(ci) => Ok((&columns[*ci].ty, resident(&row[*ci])?)),
                ResolvedKey::Expr(expr, ty, _) => {
                    let value = expr.eval(row, env, &mut env.exec.session.scratch_meter())?;
                    Ok((ty, Cow::Owned(value)))
                }
            }),
            &rindex.gist_ops,
            storage_key,
        )?,
    })
}

/// Entry keys for a COLUMN-ONLY index, without an eval env (spec/design/indexes.md §4) — the
/// collation-realign rebuild path, which runs on a `Snapshot` with no `Engine` to evaluate an
/// expression key. An expression index is C-collated (its keys never change on a collation
/// upgrade — indexes.md §1), so it is rebuilt at the Engine level instead; this asserts the
/// index is plain-column.
pub(crate) fn index_entry_keys_columns(
    columns: &[Column],
    col_types: &[ColType],
    colls: &[Option<std::sync::Arc<Collation>>],
    def: &IndexDef,
    gist_ops: &[crate::gist::GistOpclass],
    storage_key: &[u8],
    row: &Row,
) -> Result<Vec<Vec<u8>>> {
    let cols = def
        .column_ordinals()
        .expect("index_entry_keys_columns called on an expression index");
    Ok(match def.kind {
        IndexKind::Btree => {
            let mut out = Vec::new();
            for (i, &ci) in cols.iter().enumerate() {
                let order = def.key_order(i);
                match &row[ci] {
                    Value::Null => out.push(order.null_tag()),
                    v => {
                        let body = encode_key_ct(&col_types[ci], v, colls[ci].as_deref())?;
                        order.push_present(&mut out, &body);
                    }
                }
            }
            out.extend_from_slice(storage_key);
            vec![out]
        }
        IndexKind::Gin => gin_entries(columns, col_types, &cols, storage_key, row)?,
        IndexKind::Gist => gist_entries(
            cols.iter()
                .map(|&ci| Ok((&columns[ci].ty, resident(&row[ci])?))),
            gist_ops,
            storage_key,
        )?,
    })
}

/// A GiST index's entry keys for one row (spec/design/gist.md §4.1/§7): exactly one leaf key, the
/// per-column component bounds concatenated then `‖ storage_key` ([`gist::leaf_key_multi`]) — the
/// GIN `term ‖ skey` pattern, so all existing index maintenance (insert/update/delete) reuses it
/// unchanged. A single-column GX1/GX2 index has one component; an EXCLUDE backing index one per
/// `WITH` column. A NULL in **any** indexed column produces NO entry (the §7 exclusion NULL rule —
/// a row with a NULL excluded column never conflicts and is left out of the tree; the GIN NULL-skip
/// precedent). The empty range is a real value and IS indexed.
fn gist_entries<'a>(
    components: impl Iterator<Item = Result<(&'a Type, Cow<'a, Value>)>>,
    gist_ops: &[crate::gist::GistOpclass],
    storage_key: &[u8],
) -> Result<Vec<Vec<u8>>> {
    // Evaluate in key order, stopping at the first NULL. Keep the range values alive
    // until leaf_key_multi writes the borrowed bounds.
    let mut vals = Vec::with_capacity(gist_ops.len());
    // Pre-encode scalar key bytes (and host leaf bounds) so the borrowed `GistLeafComp::Scalar(&[u8])`
    // outlives the build.
    let mut scalar_keys: Vec<Vec<u8>> = Vec::new();
    for (component, op) in components.zip(gist_ops) {
        let (ty, value) = component?;
        let v = value.as_ref();
        if matches!(v, Value::Null) {
            return Ok(Vec::new()); // any NULL excluded column → row not indexed (NULL rule)
        }
        if let Type::Host(h) = ty
            && !h.gist_scalar()
        {
            // A host opclass: the row body's leaf key (host-types.md §7.1).
            let crate::gist::GistOpclass::Host(g) = op else {
                unreachable!("host GiST column has a host codec")
            };
            if !g.usable() {
                return Err(crate::host_type::missing_gist_err(h));
            }
            // A bytes-class type's routines see its stored body, an integer- or bool-class type's
            // its class's key bytes (the order-preserving key image a B-tree keys it by —
            // builtin-registration.md §7 step 7c).
            let hb = if matches!(
                h.layout.class(),
                crate::layout_gen::LayoutClass::Bytes | crate::layout_gen::LayoutClass::Varbytes
            ) {
                let body = v
                    .host_body()
                    .expect("a host GiST column holds a host value or NULL");
                g.leaf_bound(body)
            } else {
                let k = encode_key_value(ty.scalar(), v, None)
                    .expect("an integer or bool key is infallible (no collation)");
                g.leaf_bound(&k)
            };
            scalar_keys.push(hb);
        } else if ty.range_element().is_none() {
            // scalar `=` opclass: the value's order-preserving KEY bytes (gist.md §6). The column
            // is a FIXED-WIDTH keyable (the gate), so the key encoding is collation-free/infallible.
            let k = encode_key_value(ty.scalar(), v, None)
                .expect("a fixed-width GiST scalar key is infallible (no collation)");
            scalar_keys.push(k);
        }
        vals.push((ty, value));
    }
    let mut comps = Vec::with_capacity(vals.len());
    let mut next_scalar = 0usize;
    for (ty, v) in &vals {
        if matches!(ty, Type::Host(h) if !h.gist_scalar()) {
            comps.push(crate::gist::GistLeafComp::Host(&scalar_keys[next_scalar]));
            next_scalar += 1;
            continue;
        }
        match ty
            .range_element()
            .and_then(crate::range::RangeElem::of_type)
        {
            Some(elem) => match &**v {
                Value::Range(rv) => comps.push(crate::gist::GistLeafComp::Range(elem, rv)),
                _ => unreachable!("a GiST range index column holds a range or NULL"),
            },
            None => {
                comps.push(crate::gist::GistLeafComp::Scalar(&scalar_keys[next_scalar]));
                next_scalar += 1;
            }
        }
    }
    Ok(vec![crate::gist::leaf_key_multi(&comps, storage_key)])
}

/// Build a row's `EXCLUDE` conjunction probe (spec/design/gist.md §7): one GiST query operand +
/// strategy per excluded column, in the backing index's column order. Returns `None` (the row is
/// **exempt**, never conflicts) when the **NULL rule** fires (any excluded column is NULL) or when a
/// `&&` element holds the **empty range** (`empty && anything` is FALSE, so the conjunction can
/// never be TRUE — this also sidesteps the empty-range overlap-descend trap, gist.md §5). The query
/// is fed to the resident GiST tree's `search`, whose leaf recheck IS the full conjunction, so a hit
/// is a genuine conflict.
pub(crate) fn exclusion_probe_query(
    columns: &[Column],
    exc: &ExclusionConstraint,
    row: &Row,
) -> Result<Option<(Vec<crate::gist::GistQuery>, Vec<crate::gist::GistStrategy>)>> {
    use crate::gist::{GistQuery, GistStrategy};
    let mut q = Vec::with_capacity(exc.elements.len());
    let mut strats = Vec::with_capacity(exc.elements.len());
    for el in &exc.elements {
        let ci = el.column;
        let v = resident(&row[ci])?; // an UPDATE's carried-over spilled range may be deferred
        match (&*v, &el.op) {
            (Value::Null, _) => return Ok(None), // NULL rule: exempt
            (v, ExclusionOp::Host { symbol, .. }) => {
                // A host opclass's operator (builtin-registration.md §7 step 7d): descend by its
                // consistent; every candidate is rechecked by evaluating the operator.
                q.push(GistQuery::Host {
                    symbol: symbol.clone(),
                    query: v.clone(),
                });
                strats.push(GistStrategy::Host);
            }
            (Value::Range(rv), ExclusionOp::Overlaps) => {
                if rv.empty {
                    return Ok(None); // empty && anything is FALSE → exempt
                }
                q.push(GistQuery::Range(rv.clone()));
                strats.push(GistStrategy::Overlaps);
            }
            (v, ExclusionOp::Equal) => {
                let key = encode_key_value(columns[ci].ty.scalar(), v, None)
                    .expect("a fixed-width GiST scalar key is infallible (no collation)");
                q.push(GistQuery::Scalar(key));
                strats.push(GistStrategy::Equal);
            }
            _ => unreachable!("an && exclusion column holds a range or NULL"),
        }
    }
    Ok(Some((q, strats)))
}

/// Does the `(expr_i op_i)` conjunction hold between two rows (spec/design/gist.md §7)? Used for the
/// in-batch new-row-vs-new-row check (the resident GiST tree holds only stored rows). A NULL in any
/// excluded column of either row, or an empty range under `&&` (`range_overlaps` of an empty range
/// is FALSE), makes that element not-TRUE → no conflict. Returns `true` only when EVERY element is
/// definitely TRUE.
/// One `EXCLUDE` constraint resolved for a statement (spec/design/gist.md §7): the constraint and
/// its backing index resolved — the partial predicate (§7.1) and, for `USING btree` (§7.2), the
/// ordered key the equality probe builds.
pub(crate) struct ExclusionCheck {
    pub(crate) exc: ExclusionConstraint,
    pub(crate) rindex: ResolvedIndex,
    /// The constrained table's name and column count; `recheck[i]` is element i's host operator
    /// (builtin-registration.md §7 step 7d) resolved over (its column, the synthetic column
    /// `ncols`), `None` for a built-in element — empty when no element is a host operator.
    pub(crate) table: String,
    pub(crate) ncols: usize,
    pub(crate) recheck: Vec<Option<RExpr>>,
}

/// A participating row's exclusion probe key (gist.md §7): the backing ordered index's slot prefix
/// for a btree exclusion (§7.2 — two rows conflict iff the prefixes are equal), or the GiST
/// conjunction query — with the probing row when a host operator's recheck needs it.
pub(crate) enum ExclusionKey {
    Btree(Vec<u8>),
    Gist(
        Vec<crate::gist::GistQuery>,
        Vec<crate::gist::GistStrategy>,
        Option<Row>,
    ),
}

/// Whether two participating rows conflict under one exclusion constraint, given their probe keys
/// (gist.md §7): equal prefixes for a btree exclusion, the full `(expr_i op_i)` conjunction for a
/// GiST one.
pub(crate) fn exclusion_keys_conflict(
    exec: &Engine,
    columns: &[Column],
    chk: &ExclusionCheck,
    ka: &ExclusionKey,
    a: &Row,
    kb: &ExclusionKey,
    b: &Row,
) -> Result<bool> {
    match (ka, kb) {
        (ExclusionKey::Btree(pa), ExclusionKey::Btree(pb)) => Ok(pa == pb),
        _ => exclusion_pair_conflicts(exec, columns, chk, a, b),
    }
}

/// Evaluate element `i`'s host operator between two non-NULL values (builtin-registration.md §7
/// step 7d): true only when it yields TRUE. Maintenance eval, unmetered (cost.md §3).
pub(crate) fn exclusion_host_holds(
    exec: &Engine,
    chk: &ExclusionCheck,
    i: usize,
    a: &Value,
    b: &Value,
) -> Result<bool> {
    let Some(Some(r)) = chk.recheck.get(i) else {
        unreachable!("a host exclusion element has its recheck");
    };
    let mut row: Row = vec![Value::Null; chk.ncols + 1];
    row[chk.exc.elements[i].column] = a.clone();
    row[chk.ncols] = b.clone();
    let rng = exec.session.statement_rng();
    let env = EvalEnv {
        exec,
        params: &[],
        outer: &[],
        rng: &rng,
        ctes: CteCtx::empty(),
        host_batch: None,
    };
    let mut m = exec.session.scratch_meter();
    r.eval_filter(&row, &env, &mut m)
}

/// Whether a candidate stored row the GiST probe found conflicts with the probing row on every host
/// element: the recheck a host opclass's lossy consistent needs (the built-in elements' leaf match
/// is exact).
pub(crate) fn exclusion_row_conflicts(
    exec: &Engine,
    chk: &ExclusionCheck,
    other: &Row,
    row: &Row,
) -> Result<bool> {
    for (i, r) in chk.recheck.iter().enumerate() {
        if r.is_none() {
            continue;
        }
        let ci = chk.exc.elements[i].column;
        let (a, b) = (resident(&other[ci])?, resident(&row[ci])?);
        if matches!(&*a, Value::Null) || matches!(&*b, Value::Null) {
            return Ok(false);
        }
        if !exclusion_host_holds(exec, chk, i, &a, &b)? {
            return Ok(false);
        }
    }
    Ok(true)
}

pub(crate) fn exclusion_pair_conflicts(
    exec: &Engine,
    columns: &[Column],
    chk: &ExclusionCheck,
    a: &Row,
    b: &Row,
) -> Result<bool> {
    for (i, el) in chk.exc.elements.iter().enumerate() {
        let ci = el.column;
        let (va, vb) = (resident(&a[ci])?, resident(&b[ci])?);
        let (va, vb) = (&*va, &*vb);
        if matches!(va, Value::Null) || matches!(vb, Value::Null) {
            return Ok(false);
        }
        let ok = match &el.op {
            ExclusionOp::Host { .. } => exclusion_host_holds(exec, chk, i, va, vb)?,
            ExclusionOp::Overlaps => match (va, vb) {
                (Value::Range(ra), Value::Range(rb)) => crate::range::range_overlaps(ra, rb),
                _ => unreachable!("an && exclusion column holds a range or NULL"),
            },
            ExclusionOp::Equal => {
                let ka = encode_key_value(columns[ci].ty.scalar(), va, None)
                    .expect("a fixed-width GiST scalar key is infallible");
                let kb = encode_key_value(columns[ci].ty.scalar(), vb, None)
                    .expect("a fixed-width GiST scalar key is infallible");
                ka == kb
            }
        };
        if !ok {
            return Ok(false);
        }
    }
    Ok(true)
}

/// Is `elem` (a resolved array element type) one a GIN (`array_ops`) index admits (spec/design/gin.md
/// §3)? Every key scalar — the integers, `boolean`, `uuid`, `date`, `timestamp`, `timestamptz`,
/// `f32`, `f64`, `interval`, `text`, `bpchar`, `bytea`, `decimal` — plus an enum, a keyable
/// composite (every field, recursively, a key type), and `jsonb`. The GIN term IS the element's
/// order-preserving key encoding (§4), self-delimiting for every one of them. A float term is the
/// canonicalizing `float-order-preserving` key (encoding.md §2.8: `-0 → +0`, every NaN → one NaN),
/// and an interval term the 16-byte `interval-span-i128` span key (encoding.md §2.10: `1 mon`,
/// `30 days`, `720:00:00` share one key), so term equality is exactly SQL `=` for both. A text term
/// is the `C` (byte) key of its first 128 bytes (§4.2) whatever the column's collation — every
/// collation is deterministic, so text `=` is byte identity — and a bpchar term the same over the
/// value with its trailing spaces stripped. A bytea term is its key over its first
/// 128 bytes, and a decimal term its value-based key (`1.5` and `1.50` share it) cut at 128 bytes
/// (§4.3). An enum, composite, or `jsonb` term is its key cut at 128 bytes (§4.6).
pub(crate) fn gin_element_admitted(elem: &ColType) -> bool {
    match elem {
        // Every key scalar, and `jsonb` (its key is authored, §4.6): every scalar with an equality
        // (`json` and `jsonpath` have none, layout-classes.md §13.3 item 4; §13.7 7j item 3).
        ColType::Scalar(s) => s.has_equality(),
        ColType::Enum(_) => true,
        // A host element of any class: its terms are its class's (layout-classes.md §13.1). A
        // built-in with no scalar member whose inline values have no equality (json, jsonpath;
        // builtin-registration.md §3.6 item 5) has no term, as its scalar had none.
        ColType::Host(h) => h.entry.inline_scalarless().is_none() || h.entry.comparable(),
        ColType::Composite { .. } => elem.keyable(),
        _ => false,
    }
}

/// Does the scalar `=` GiST opclass admit this column type (spec/design/gist.md §6)? A type with an
/// equality whose layout class has a constant key width (bool, int*, float*, bytes(n), interval —
/// layout-classes.md §3), so the bound is `[min, max]` over the key bytes compared raw (no decode,
/// no collation). Each such key is an equality key: equal values share it (-0 and +0, every NaN,
/// '1 month' and '30 days'), so a bracket over key bytes finds every equal row.
pub(crate) fn is_gist_scalar_type(ty: &Type) -> bool {
    if let Type::Host(h) = ty {
        // A host type of a constant-width class with no opclass of its own (host-types.md §4).
        return h.gist_scalar();
    }
    matches!(ty.as_scalar(), Some(s) if s.has_equality() && s.class_key_width() > 0)
}

/// A keyable scalar the GiST scalar `=` opclass will eventually admit but defers this slice
/// (spec/design/gist.md §6/§11): a type with an equality of the varbytes or decimal class (`text`,
/// `bpchar`, `bytea`, `decimal`), whose key is variable-width or collation-sensitive. A column of
/// one is `0A000` ("not supported yet"), not `42704` (it is on the roadmap, like each GIN element
/// type before it).
pub(crate) fn is_gist_deferred_scalar_type(ty: &Type) -> bool {
    let s = match ty {
        // A preloaded type with no scalar member (bytea) answers as the built-in type it was
        // (layout-classes.md §13.7), by its class's carrier (builtin-registration.md §3.6 item 5),
        // when it has an equality (json has none).
        // A host type of a decimal class as decimal does (builtin-registration.md §7 step 6c item
        // 6d).
        Type::Host(h)
            if h.entry
                .as_ref()
                .is_some_and(|e| e.scalarless_builtin() || e.carries_class()) =>
        {
            ty.equatable().then(|| h.layout.carrier())
        }
        _ => ty.builtin_scalar(),
    };
    matches!(s, Some(s) if s.has_equality()
        && (s.is_class(LayoutClass::Varbytes) || s.is_class(LayoutClass::Decimal)))
}

/// A GIN index's entry keys for one row (spec/design/gin.md §4): one entry per DISTINCT non-NULL
/// array element — `[tag] ‖ 0x00 ‖ element_key ‖ storage_key`, with NO presence tag (a term is never
/// NULL) and an empty payload — or one `jsonb_ops` term each. An array with no element carries the
/// empty item `[tag] ‖ 0x02 ‖ storage_key` instead (format v64, so `<@` can enumerate it); a NULL
/// array column value and an array of only NULL elements yield no entries (no accelerated operator
/// can be TRUE on them). Returned sorted by posting prefix, so the per-row order is deterministic.
pub(crate) fn gin_entries(
    columns: &[Column],
    col_types: &[ColType],
    cols: &[usize],
    storage_key: &[u8],
    row: &Row,
) -> Result<Vec<Vec<u8>>> {
    let mut entries = Vec::new();
    for (pos, &ci) in cols.iter().enumerate() {
        // A large value spills like any variable-width value, so a stored row's array/document may
        // be deferred; it must be resolved — skipping it would silently drop (or fail to remove) its
        // posting entries.
        let opclass = GinOpclass::for_type(&columns[ci].ty)
            .expect("a GIN index column has an operator class (CREATE INDEX / ALTER gate)");
        let tag = gin_column_tag(cols.len(), pos);
        let value = resident(&row[ci])?;
        // An array with no element at all carries the empty item (gin.md §4, format v64); an array
        // of only NULL elements and a NULL value carry nothing.
        if let (GinOpclass::Array, Value::Array(arr), ColType::Array(elem)) =
            (&opclass, &*value, &col_types[ci])
        {
            if arr.elements.is_empty() {
                let mut entry = gin_empty_item_prefix(tag);
                entry.extend_from_slice(storage_key);
                entries.push(entry);
                continue;
            }
            if let ColType::Scalar(ty) = elem.as_ref()
                && ty.is_integer()
                && small_integer_entries(&mut entries, tag, *ty, &arr.elements, storage_key)
            {
                continue;
            }
        }
        let terms = if let GinOpclass::Host(g) = &opclass {
            // A host GIN opclass (builtin-registration.md §7 step 7e): extract_value's terms,
            // framed, with no category byte.
            if matches!(&*value, Value::Null) {
                Vec::new()
            } else {
                gin_host_terms((g.extract_value)(&host_opclass_body(
                    &columns[ci].ty,
                    &value,
                )))
            }
        } else {
            gin_value_terms(&opclass, &col_types[ci], &value)?
        };
        entries.extend(terms.iter().map(|term| {
            let mut entry = gin_entry_start(tag, &opclass, term.len() + storage_key.len());
            entry.extend_from_slice(term);
            entry.extend_from_slice(storage_key);
            entry
        }));
    }
    // A multi-column index's entries ascend by tag, then term; a duplicate key column yields the
    // same terms under two tags, so the per-row set stays distinct.
    Ok(entries)
}

/// Integer order is the encoded term order. Sort in bounded scratch
/// and emit only distinct terms, each directly into its final entry.
fn small_integer_entries(
    entries: &mut Vec<Vec<u8>>,
    tag: Option<u8>,
    ty: ScalarType,
    elements: &[Value],
    storage_key: &[u8],
) -> bool {
    let mut buf = [0i64; 32];
    if elements.len() > buf.len() {
        return false;
    }
    let mut n = 0;
    for element in elements {
        match element {
            Value::Null => continue,
            Value::Int(v) => buf[n] = *v,
            _ => return false,
        }
        n += 1;
    }
    let values = &mut buf[..n];
    values.sort_unstable();
    entries.reserve(n);
    for group in values.chunk_by(|a, b| a == b) {
        let mut entry = gin_entry_start(
            tag,
            &GinOpclass::Array,
            ty.width_bytes() + storage_key.len(),
        );
        crate::encoding::append_int(&mut entry, ty, group[0]);
        entry.extend_from_slice(storage_key);
        entries.push(entry);
    }
    true
}

/// One value's GIN term set (gin.md §4): its distinct terms in ascending byte order — an array's
/// non-NULL element terms, or a `jsonb` document's `jsonb_ops` terms. A NULL value has none. The
/// entries of a GIN index and ANALYZE's term counts (statistics.md §4.5) share this one extraction.
pub(crate) fn gin_value_terms(
    opclass: &GinOpclass,
    col: &ColType,
    value: &Value,
) -> Result<Vec<Vec<u8>>> {
    Ok(match (opclass, value, col) {
        (GinOpclass::Jsonb, Value::Jsonb(doc), _) => crate::json::gin_jsonb_index_terms(doc),
        (GinOpclass::Array, Value::Array(arr), ColType::Array(elem)) => {
            // a NULL element contributes no term; a non-admitted element is impossible under the gate
            let mut terms = Vec::with_capacity(arr.elements.len());
            for el in &arr.elements {
                if !matches!(el, Value::Null) {
                    terms.push(gin_element_term(elem, el)?);
                }
            }
            // Dedup by the encoded term: the key is canonical under SQL `=` (a float -0/+0 or two
            // NaNs, or span-equal intervals like `1 mon`/`30 days`, share one key), so byte-dedup ==
            // `=`-dedup. Each distinct term yields one entry.
            terms.sort_unstable();
            terms.dedup();
            terms
        }
        _ => Vec::new(),
    })
}

/// The `array_ops` term of one non-NULL element (gin.md §4): the element type's order-preserving key
/// encoding. A text element keys its `C` (byte) form over its first [`GIN_MAX_TERM_BYTES`] bytes
/// (§4.2) — never the column collation's sort key, since text `=` is byte identity under every
/// collation — so the key encoding never collates. A bytea element keys its first
/// [`GIN_MAX_TERM_BYTES`] raw bytes the same way, and a decimal element keeps the first
/// [`GIN_MAX_TERM_BYTES`] bytes of its value-based key (§4.3); a bpchar element is stripped of its
/// trailing spaces before the text rule; an enum, composite (its fields from
/// `elem`), or `jsonb` element the first [`GIN_MAX_TERM_BYTES`] bytes of its key (§4.6). It fails
/// only on a value whose kind disagrees with `elem` (`XX001`, a corrupt page).
///
/// [`GIN_MAX_TERM_BYTES`]: crate::encoding::GIN_MAX_TERM_BYTES
pub(crate) fn gin_element_term(elem: &ColType, v: &Value) -> Result<Vec<u8>> {
    const MAX: usize = crate::encoding::GIN_MAX_TERM_BYTES;
    if let Value::Host(h) = v
        && let Some(c) = h.carried()
    {
        // A float, decimal, interval or jsonb class's element: its class's built-in term
        // (builtin-registration.md §7 step 6c item 6d).
        return gin_element_term(&ColType::Scalar(h.ty.carrier()), &c);
    }
    let mut key = match (elem, v) {
        // A bpchar element keys its value with the trailing spaces stripped (gin.md §4.2), and so
        // does a text query value against one: equal under either comparison, equal stripped.
        (ColType::Scalar(ScalarType::Bpchar), Value::Bpchar(s) | Value::Text(s)) => {
            let bytes = crate::value::bpchar_trim(s).as_bytes();
            return Ok(crate::encoding::encode_terminated(
                &bytes[..bytes.len().min(MAX)],
            ));
        }
        (_, Value::Text(s)) => {
            let bytes = s.as_bytes();
            return Ok(crate::encoding::encode_terminated(
                &bytes[..bytes.len().min(MAX)],
            ));
        }
        (_, Value::Bytea(b)) => {
            return Ok(crate::encoding::encode_terminated(&b[..b.len().min(MAX)]));
        }
        // A host element's term is its class's built-in term (layout-classes.md §13.1): an
        // integer class's integer term, a bool class's boolean term, a bytes(n) body as uuid's
        // fixed term, a varbytes body as bytea's (cut at MAX before framing). A custom-key element's
        // term is its key as a bytea term (host-types.md §2.3).
        // The element's use decides terminated or raw (layout-classes.md §13.7 7i): a varbytes
        // use's element is terminated, a bytes(n) use's its n raw bytes, whatever its type's class.
        (ColType::Host(u), Value::Host(h))
            if h.inline_num().is_none() && u.class() != LayoutClass::Bytes =>
        {
            if h.ty.custom_key() && h.ty.key.is_none() {
                return Err(h.ty.unavailable_err());
            }
            if let Some(k) = h.custom_key_bytes() {
                return Ok(crate::encoding::encode_terminated(&k[..k.len().min(MAX)]));
            }
            let b = h.body();
            return Ok(crate::encoding::encode_terminated(&b[..b.len().min(MAX)]));
        }
        // A bytes(n) use's element: its n raw bytes, uncut, the key of the use's class (gin.md §1).
        (ColType::Host(u), Value::Host(h)) if h.inline_num().is_none() => {
            return h.key_in(&u.layout);
        }
        (ColType::Host(u), Value::Host(h)) => h.key_in(&u.layout)?,
        (_, Value::Host(h)) if h.inline_num().is_none() && h.ty.class() != LayoutClass::Bytes => {
            if h.ty.custom_key() && h.ty.key.is_none() {
                return Err(h.ty.unavailable_err());
            }
            if let Some(k) = h.custom_key_bytes() {
                return Ok(crate::encoding::encode_terminated(&k[..k.len().min(MAX)]));
            }
            let b = h.body();
            return Ok(crate::encoding::encode_terminated(&b[..b.len().min(MAX)]));
        }
        (_, Value::Host(h)) => h.key()?,
        (_, Value::Decimal(d)) => d.encode_key(),
        (_, Value::Jsonb(doc)) => crate::json::jsonb_key(doc),
        (ColType::Composite { .. } | ColType::Enum(_), _) => encode_key_ct(elem, v, None)?,
        (_, _) => encode_key_value(elem.scalar(), v, None)?,
    };
    // A decimal, enum, composite, or jsonb key keeps its first MAX bytes (gin.md §4.3/§4.6); every
    // other key is fixed-width and shorter.
    key.truncate(MAX);
    Ok(key)
}

/// One index's phase-2 entry moves for one row: the `(entry key, storage-key length)` pairs to remove
/// and to insert.
pub(crate) type IndexMoves = Vec<(Vec<(Vec<u8>, usize)>, Vec<(Vec<u8>, usize)>)>;

/// Insert one logical index entry (`entry` ends in a `skey_len`-byte storage key). A GIN entry
/// `term ‖ storage_key` joins its term's posting runs (gin.md §4.5); every other entry is its own
/// record. `false` when the entry is already present.
pub(crate) fn index_entry_insert(
    istore: &mut TableStore,
    kind: IndexKind,
    entry: Vec<u8>,
    skey_len: usize,
    meter: &mut Meter,
) -> Result<bool> {
    if kind == IndexKind::Gin {
        let split = entry.len() - skey_len;
        crate::gin_runs::gin_insert(istore, &entry[..split], &entry[split..])
    } else {
        if kind == IndexKind::Gist {
            check_gist_entry(istore, &entry, skey_len)?;
        }
        istore.insert_index_entry(entry, meter)
    }
}

/// A GiST bound or entry over its limit is refused here, before the flat store's own cap can be (gist.md §4.1).
fn check_gist_entry(istore: &TableStore, entry: &[u8], skey_len: usize) -> Result<()> {
    let node_cap = istore.cap().gist_node();
    crate::gist::check_size(entry.len() - skey_len, crate::gist::max_cover(node_cap))?;
    crate::gist::check_size(4 + entry.len(), node_cap)
}

/// Fill an empty index store from its complete entry list, sorted by entry key (indexes.md §1): each
/// entry its own record, or for GIN each term's storage keys packed greedily into posting runs
/// (gin.md §4.5). Every insert is a right-edge append, so the built tree's shape is a function of the
/// entry set — part of the byte contract.
pub(crate) fn index_build_insert(
    istore: &mut TableStore,
    kind: IndexKind,
    entries: Vec<(Vec<u8>, usize)>,
) -> Result<()> {
    let duplicate = || {
        crate::error::EngineError::data_corrupted(
            "index entry keys are unique (storage-key suffix)",
        )
    };
    if kind != IndexKind::Gin {
        for (ek, skey_len) in entries {
            if kind == IndexKind::Gist {
                check_gist_entry(istore, &ek, skey_len)?;
            }
            if !istore.insert(ek, Vec::new())? {
                return Err(duplicate());
            }
        }
        return Ok(());
    }
    let mut i = 0;
    while i < entries.len() {
        let term = &entries[i].0[..entries[i].0.len() - entries[i].1];
        let mut keys = Vec::new();
        let mut j = i;
        while j < entries.len() {
            let (ek, skey_len) = &entries[j];
            let split = ek.len() - skey_len;
            if &ek[..split] != term {
                break;
            }
            keys.push(ek[split..].to_vec());
            j += 1;
        }
        for run in crate::gin_runs::pack_runs(term, &keys) {
            if !istore.insert(run, Vec::new())? {
                return Err(duplicate());
            }
        }
        i = j;
    }
    Ok(())
}

/// Remove one logical index entry (see [`index_entry_insert`]). `false` when it is absent.
pub(crate) fn index_entry_remove(
    istore: &mut TableStore,
    kind: IndexKind,
    entry: &[u8],
    skey_len: usize,
    meter: &mut Meter,
) -> Result<bool> {
    if kind == IndexKind::Gin {
        let split = entry.len() - skey_len;
        crate::gin_runs::gin_remove(istore, &entry[..split], &entry[split..])
    } else {
        istore.remove_index_entry(entry, meter)
    }
}

/// A row's PRIMARY-KEY STORAGE KEY (spec/design/encoding.md §2.3): the concatenation of the
/// members' order-preserving encodings in key order. Every keyable type is self-delimiting (the
/// scalars fixed-width or `0x00`-terminated, a `range` container framed §2.11, a `composite`
/// container framed §2.15), so the concatenation is self-delimiting and `memcmp` equals the tuple's
/// logical order. Each member is encoded by the resolved-type [`encode_key_ct`] (so a range/array/
/// composite PK member recurses into its element/field codec); `col_types` is the table's resolved
/// column types (column-ordinal-indexed, from the store), the vehicle that carries a composite
/// member's field list (the by-name `Type` cannot — composite.md §2). Shared by the INSERT duplicate
/// check and the ON CONFLICT arbiter probe (spec/design/upsert.md §3); a PK column is NOT NULL, so
/// there is no presence tag and no NULL arm at the top level (a composite member's *fields* still
/// take §2.2 slots, §2.15). `float`/`array`-of-composite PKs are rejected at CREATE TABLE, so those
/// never reach here. `colls` (column-ordinal-indexed) selects a text PK member's collated form
/// (§2.12); a non-`C` collated member can fail the sort-key build (`0A000`), propagated here.
pub(crate) fn encode_pk_key(
    pk: &[(usize, Type)],
    col_types: &[ColType],
    colls: &[Option<std::sync::Arc<Collation>>],
    row: &Row,
) -> Result<Vec<u8>> {
    let mut k = Vec::new();
    for (i, _pk_ty) in pk {
        k.extend_from_slice(&encode_key_ct(
            &col_types[*i],
            &row[*i],
            colls[*i].as_deref(),
        )?);
    }
    Ok(k)
}

/// A row's UNIQUENESS PROBE KEY for one unique index (spec/design/indexes.md §8): the §3
/// entry key's slot prefix — without the storage-key suffix — or `None` when any component
/// is NULL (*NULLS DISTINCT*: such a tuple never conflicts). Two rows conflict iff they
/// yield the same `Some` prefix. `colls` (column-ordinal-indexed) selects each text column's
/// collated form (§2.12).
pub(crate) fn index_prefix_key(
    col_types: &[ColType],
    colls: &[Option<std::sync::Arc<Collation>>],
    rindex: &ResolvedIndex,
    row: &Row,
    env: &EvalEnv,
) -> Result<Option<Vec<u8>>> {
    // A partial index constrains only its qualifying rows (indexes.md §9): a non-qualifying row is
    // exempt from uniqueness, exactly like a NULL-bearing prefix (returns `None`).
    if !index_row_qualifies(rindex, row, env)? {
        return Ok(None);
    }
    let mut out = Vec::new();
    for (key, &order) in rindex.keys.iter().zip(&rindex.orders) {
        match index_slot_key(key, col_types, colls, row, env)? {
            None => return Ok(None),
            // the order's present slot (§2.16) — the same bytes the entry key carries
            Some(bytes) => order.push_present(&mut out, &bytes),
        }
    }
    Ok(Some(out))
}

/// The half-open byte range `[prefix, byte-successor(prefix))` — every index entry whose
/// slot prefix equals `prefix` (the suffix makes tree keys unique, so equal prefixes sit
/// adjacent). The uniqueness probes range over it (spec/design/indexes.md §8).
pub(crate) fn unique_probe_bound(prefix: &[u8]) -> KeyBound {
    KeyBound {
        lo: Some(prefix.to_vec()),
        lo_inc: true,
        hi: prefix_successor(prefix),
        hi_inc: false,
    }
}

/// The byte-successor of a prefix: the smallest byte string greater than every string that
/// extends `p`. Increment the last non-0xFF byte and truncate after it; an all-0xFF prefix
/// has no successor (`None` ⇒ unbounded high end).
pub(crate) fn prefix_successor(p: &[u8]) -> Option<Vec<u8>> {
    let mut out = None;
    prefix_successor_into(p, &mut out);
    out
}

fn prefix_successor_into(p: &[u8], out: &mut Option<Vec<u8>>) {
    let Some(i) = p.iter().rposition(|&b| b != 0xff) else {
        *out = None;
        return;
    };
    let s = out.get_or_insert_default();
    s.clear();
    s.extend_from_slice(&p[..=i]);
    s[i] += 1;
}

/// The order-preserving key bytes for one keyable value (encoding.md §2), matching the PK / index
/// encoders. `value` is non-NULL and of a keyable scalar type — every key site's column/expression
/// type passes a keyability gate (PRIMARY KEY / CREATE INDEX / UNIQUE, and a foreign-key column's
/// type equals its PK/UNIQUE parent column's, CREATE TABLE §6.2). A **deferred** value (a spilled
/// large value of a lazily-decoded row) is resolved first ([`resident`]). `coll` is the text
/// component's frozen collation: `None` (the fast path, and every non-text type) keys a `text` by
/// its raw UTF-8 (`text-terminated-escape` §2.4); `Some(c)` keys it by the collation's UCA sort key
/// (`text-collated-sortkey` §2.12), which can fail (`0A000`) on a code point the collation does not
/// map — propagated, so a collated INSERT of an unmapped string aborts the write.
pub(crate) fn encode_key_value(
    ty: ScalarType,
    value: &Value,
    coll: Option<&Collation>,
) -> Result<Vec<u8>> {
    // The integer codec takes its width from `ty`, which must then be a fixed-width integer-coded type.
    let int_key = |n: i64| match ty {
        ScalarType::Int16 | ScalarType::Int32 | ScalarType::Int64 => Ok(encode_int(ty, n)),
        _ => Err(key_kind_mismatch()),
    };
    Ok(match value {
        Value::Int(n) => int_key(*n)?,
        Value::Bool(b) => encode_bool(*b),
        Value::Uuid(u) => u.to_vec(),
        Value::Timestamp(m) | Value::Timestamptz(m) => int_key(*m)?,
        Value::Date(d) => int_key(*d as i64)?,
        Value::Time(t) => int_key(*t)?,
        Value::Text(s) => match coll {
            Some(c) => collation::sort_key(c, s)?,
            None => encode_terminated(s.as_bytes()),
        },
        // A bpchar keys its value with the trailing spaces stripped (encoding.md §2.18).
        Value::Bpchar(s) => {
            let s = crate::value::bpchar_trim(s);
            match coll {
                Some(c) => collation::sort_key(c, s)?,
                None => encode_terminated(s.as_bytes()),
            }
        }
        Value::Bytea(b) => encode_terminated(b),
        // A host value keys as the built-in value of its class (host-types.md §8), a custom-key
        // value as its key (§2.3) — in the class of the slot `ty` names when it is one a class rule
        // can make differ from the value's (an integer width, `uuid` for `bytes(n)`; layout-classes.md
        // §13.7 7i), the caller having checked the value fits it.
        Value::Host(h) => match (ty, h.as_int(), h.bytes()) {
            (ScalarType::Int16 | ScalarType::Int32 | ScalarType::Int64, Some(n), _) => {
                encode_int(ty, n)
            }
            (ScalarType::CarrierBytes, _, Some(b)) => b.to_vec(),
            _ => h.key()?,
        },
        Value::Decimal(d) => d.encode_key(),
        Value::Interval(iv) => iv.encode_key(),
        Value::Float64(f) => encode_f64_key(*f),
        Value::Float32(f) => encode_f32_key(*f),
        Value::Enum(e) => encode_enum_key(e),
        Value::Unfetched(u) => {
            return encode_key_value(ty, &crate::format::resolve_unfetched_self(u)?, coll);
        }
        // Every key site's type passes a keyability gate, so a value of another kind came from a
        // page that disagrees with its column type.
        _ => return Err(key_kind_mismatch()),
    })
}

/// The `enum-sortkey-terminated` key body of an enum value (encoding.md §2.17): its label's sort
/// key, then `0x00`. A sort key holds no `0x00`, so the body needs no escape.
pub(crate) fn encode_enum_key(e: &crate::enum_type::EnumLabel) -> Vec<u8> {
    let mut out = Vec::with_capacity(e.sort_key.len() + 1);
    out.extend_from_slice(&e.sort_key);
    out.push(0x00);
    out
}

/// `XX001` for a key value whose kind does not match its column type (storage.md §7).
fn key_kind_mismatch() -> EngineError {
    EngineError::data_corrupted("a key value does not match its column type")
}

/// `value` with a lazily-**deferred** large value (`Value::Unfetched` — a spilled/compressed column
/// of a faulted Packed leaf, spec/design/lazy-record.md) resolved from its own carried handles, or
/// borrowed unchanged. Every key encoder and index-entry builder routes a column value through this:
/// a stored row's variable-width key column (`text`/`bytea`/`decimal`/a container) spills once its
/// record exceeds `RECORD_MAX`, and an UPDATE's new row carries its unassigned columns over from
/// the old row still deferred — so index maintenance, uniqueness/FK probes, and EXCLUDE checks fault
/// the value in to compute the same key bytes the INSERT wrote (never a panic, never a skipped
/// entry). The fetch is unmetered, like the evaluator's backstop it shares.
pub(crate) fn resident(value: &Value) -> Result<Cow<'_, Value>> {
    match value {
        Value::Unfetched(u) => Ok(Cow::Owned(crate::format::resolve_unfetched_self(u)?)),
        v => Ok(Cow::Borrowed(v)),
    }
}

/// The `float-order-preserving` key body for an `f64` (encoding.md §2.8): canonicalize via
/// [`canon_f64_bits`] (`-0 → +0`, every NaN → one quiet pattern), take the bits big-endian, then
/// **if the sign bit is set flip all 64 bits, else flip just the sign bit** — mapping the binary64
/// total order (§3, `-Inf < finite < +Inf < NaN`) onto unsigned byte order. Fixed 8 bytes, so
/// self-delimiting by width (no escape/terminator). `-0`/`+0` and any two NaNs canonicalize to one
/// key, so a `UNIQUE` float key treats them as one. Infallible.
pub(crate) fn encode_f64_key(f: f64) -> Vec<u8> {
    let mut bits = crate::value::canon_f64_bits(f);
    bits ^= if bits >> 63 == 1 { u64::MAX } else { 1 << 63 };
    bits.to_be_bytes().to_vec()
}

/// As [`encode_f64_key`], for `f32` (binary32, 4 bytes — the `float-order-preserving` rule §2.8).
pub(crate) fn encode_f32_key(f: f32) -> Vec<u8> {
    let mut bits = crate::value::canon_f32_bits(f);
    bits ^= if bits >> 31 == 1 { u32::MAX } else { 1 << 31 };
    bits.to_be_bytes().to_vec()
}

/// The order-preserving key bytes for one keyable value given its column **`Type`** — the
/// range-aware encoder threaded through every key path (PK, index entry/prefix, FK probe). A range
/// recurses into the `range-bounds` container codec (encoding.md §2.11), naming its element by the
/// column type's element; every other keyable value ignores the wrapper and dispatches on its scalar
/// via [`encode_key_value`]. `value` is non-NULL (callers handle the NULL slot tag separately), and
/// a range column always holds a `Value::Range`, so the scalar arm never sees a range type. `coll`
/// selects a `text` column's key form (encoding.md §2.12); it never applies to a range element (no
/// range subtype is text).
pub(crate) fn encode_typed_key(
    ty: &Type,
    value: &Value,
    coll: Option<&Collation>,
) -> Result<Vec<u8>> {
    match value {
        Value::Unfetched(u) => {
            encode_typed_key(ty, &crate::format::resolve_unfetched_self(u)?, coll)
        }
        Value::Range(rv) => match ty
            .range_element()
            .and_then(crate::range::RangeElem::of_type)
        {
            Some(elem) => crate::range::encode_range_key(elem, rv),
            None => Err(key_kind_mismatch()),
        },
        Value::Array(a) => match ty.array_element() {
            Some(Type::Scalar(elem)) => encode_array_key(*elem, a, coll),
            Some(Type::Enum(_)) => encode_enum_array_key(a),
            // Each host element keys by the class its use stores in (layout-classes.md §13.7 7i;
            // the element reference records it).
            Some(Type::Host(h)) => encode_host_array_key(&h.layout, a, coll),
            _ => Err(key_kind_mismatch()),
        },
        Value::Enum(e) if ty.is_enum() => Ok(encode_enum_key(e)),
        _ => match ty {
            Type::Scalar(s) => encode_key_value(*s, value, coll),
            // A host value keys by the class of the use it keys into (layout-classes.md §13.7 7i).
            // A built-in's inline value (uuid's, bytea's, time's) keys by its class's key scalar.
            Type::Host(h) => match value {
                Value::Host(hv) => hv.key_in(&h.layout),
                _ => encode_key_value(h.layout.key_scalar(), value, coll),
            },
            _ => Err(key_kind_mismatch()),
        },
    }
}

/// The order-preserving key bytes for a value given its **resolved** [`ColType`] — the
/// composite-aware sibling of [`encode_typed_key`] (which works off the by-name `Type` and so
/// cannot see a composite's fields). Used at the column-key sites (PK member, index entry/prefix
/// slot) where the store's resolved `col_types` are on hand; expression keys (never composite) stay
/// on [`encode_typed_key`]. Scalar/array/range produce byte-identical output to `encode_typed_key`;
/// the extra arm is `composite` (spec/design/encoding.md §2.15). `value` is non-NULL (callers tag
/// the §2.2 slot). `coll` selects a text / text[] column's collated key form (§2.12/§2.14); it never
/// applies to a composite field (that keys by the `C` byte order).
pub(crate) fn encode_key_ct(
    ct: &ColType,
    value: &Value,
    coll: Option<&Collation>,
) -> Result<Vec<u8>> {
    match (ct, value) {
        (_, Value::Unfetched(u)) => {
            encode_key_ct(ct, &crate::format::resolve_unfetched_self(u)?, coll)
        }
        // Writes reject a NULL key member (23502) before encoding, so a NULL here was read from a
        // page whose null bitmap lies.
        (_, Value::Null) => Err(EngineError::data_corrupted(
            "a stored key column holds NULL",
        )),
        (ColType::Composite { fields, .. }, Value::Composite(vals)) => {
            encode_composite_key(fields, vals)
        }
        (ColType::Range(elem), Value::Range(rv)) => match crate::range::RangeElem::of_col(elem) {
            Some(elem) => crate::range::encode_range_key(elem, rv),
            None => Err(key_kind_mismatch()),
        },
        (ColType::Array(elem), Value::Array(a)) => match &**elem {
            ColType::Scalar(s) => encode_array_key(*s, a, coll),
            ColType::Enum(_) => encode_enum_array_key(a),
            // Each host element keys by the class its use stores in (layout-classes.md §13.7 7i).
            ColType::Host(u) => encode_host_array_key(&u.layout, a, coll),
            _ => Err(key_kind_mismatch()),
        },
        (ColType::Enum(_), Value::Enum(e)) => Ok(encode_enum_key(e)),
        // A host value keys by the class of the use it keys into (layout-classes.md §13.7 7i).
        (ColType::Host(u), Value::Host(h)) => h.key_in(&u.layout),
        // A built-in's inline value (uuid's, bytea's, time's) keys by its class's key scalar.
        (ColType::Host(u), _) => encode_key_value(u.layout.key_scalar(), value, coll),
        (ColType::Scalar(_) | ColType::FixedDecimal { .. }, _) => {
            encode_key_value(ct.scalar(), value, coll)
        }
        _ => Err(key_kind_mismatch()),
    }
}

/// The order-preserving `composite-field-slots` key for a composite value (encoding.md §2.15) — the
/// engine's **third** container key, recursing into each field's own key. Reproduces the in-memory
/// composite sort key (composite.md §5 — lexicographic, NULLs-last per field) under `memcmp`: each
/// field rides the §2.2 nullable slot (`0x00` present ‖ the field key, or `0x01` NULL). Because a
/// composite is **fixed-arity** (the field count is a property of the type) it needs no terminator,
/// so the ordinary §2.2 slot is used (unlike the variable-arity array §2.14 marker set). Every field
/// key is self-delimiting, so the concatenation is self-delimiting and composes (nested field, index
/// column + storage-key suffix). Recurses through [`encode_key_ct`] for a nested composite / array /
/// range field. A composite field carries no `COLLATE`, so field keys use the `C` byte order (coll
/// `None`).
pub(crate) fn encode_composite_key(fields: &[ColField], vals: &[Value]) -> Result<Vec<u8>> {
    let mut out = Vec::new();
    for (f, v) in fields.iter().zip(vals.iter()) {
        match v {
            Value::Null => out.push(0x01), // NULL slot — sorts after every present field
            _ => {
                out.push(0x00); // present slot
                out.extend_from_slice(&encode_key_ct(&f.ty, v, None)?);
            }
        }
    }
    Ok(out)
}

/// Whether `ty` is an **array** whose element is a key-encodable scalar — so the array is a valid
/// `PRIMARY KEY` / index / `UNIQUE` / FK key (encoding.md §2.14, the `array-elements-terminated` rule).
/// A `float`-element array (`f64[]`/`f32[]`) IS keyable (the §2.8 narrowing lifted — a float at rest is
/// in-contract); only a **composite**-element array is NOT keyable — the array key admits only scalar
/// elements, so `array`-of-`composite` stays `0A000` even though the bare `composite` container is now
/// itself keyable (§2.15).
pub(crate) fn is_array_keyable(ty: &Type) -> bool {
    ty.array_element()
        .is_some_and(|e| is_keyable_scalar(e) || e.is_enum() || host_type_keyable(e))
}

/// Whether `ty` is a host type with a key: a comparable one, but not the `jsonb` class's (its
/// recorded layout; host-types.md §2.3, layout-classes.md §13.7 7j item 3).
pub(crate) fn host_type_keyable(ty: &Type) -> bool {
    matches!(ty, Type::Host(h) if h.layout.keyable())
}

/// Whether `ty` is a key-encodable **scalar** — the element-type gate for [`is_array_keyable`].
/// Mirrors the inline scalar gate the PK/UNIQUE/index resolvers apply directly. With `float` keys
/// exercised (§2.8) every scalar is keyable, so this is the full keyable-scalar set; only the
/// recursive `composite` container is excluded (it has no value-kind here — a composite element
/// would arrive as `Type::Composite`, which none of these predicates match).
pub(crate) fn is_keyable_scalar(ty: &Type) -> bool {
    ty.is_integer()
        || ty.is_bool()
        || ty.is_text_like()
        || ty.is_bytea()
        || ty.is_decimal()
        || ty.is_uuid_type()
        || ty.is_timestamp()
        || ty.is_timestamptz()
        || ty.is_date()
        || ty.is_time()
        || ty.is_interval()
        || ty.is_float()
}

/// The order-preserving `array-elements-terminated` key for an array value (encoding.md §2.14) — the
/// engine's second container key, recursing into each element's own key. Reproduces the in-memory
/// `array_total_cmp` order (array.md §5) under `memcmp`: per flattened (row-major) element a marker
/// (`0x01` present ‖ the element key, `0x02` NULL) so present sorts before NULL and a shorter list
/// reaches the `0x00` terminator first; then the shape suffix (`ndim`, then per dimension a `u32` BE
/// length and the `i32` `int-be-signflip` lower bound) breaks ties among equal-element-prefix,
/// equal-count arrays. The element is a key-encodable **scalar** (`float` elements included since the
/// §2.8 lift; the DDL gate rejects only a composite element `0A000`), so the per-element key is
/// [`encode_key_value`] — under `coll`, a collated text[] column's collation, each text element's
/// §2.12 sort key (`None` is the `C` byte order).
pub(crate) fn encode_array_key(
    elem: ScalarType,
    a: &ArrayVal,
    coll: Option<&Collation>,
) -> Result<Vec<u8>> {
    encode_array_key_by(a, |v| encode_key_value(elem, v, coll))
}

/// [`encode_array_key`] for an array of a host type whose element use stores in `layout`
/// (layout-classes.md §13.7 7i): each host element keys by that class; the preloaded `uuid`'s and
/// `bytea`'s inline elements by their own.
fn encode_host_array_key(
    layout: &crate::host_type::HostLayout,
    a: &ArrayVal,
    coll: Option<&Collation>,
) -> Result<Vec<u8>> {
    encode_array_key_by(a, |v| match v {
        Value::Host(h) => h.key_in(layout),
        v => encode_key_value(layout.key_scalar(), v, coll),
    })
}

/// [`encode_array_key`] for an array of an enum type (encoding.md §2.14 + §2.17): each present
/// element keys by its `enum-sortkey-terminated` body.
pub(crate) fn encode_enum_array_key(a: &ArrayVal) -> Result<Vec<u8>> {
    encode_array_key_by(a, |v| match v {
        Value::Enum(e) => Ok(encode_enum_key(e)),
        _ => Err(key_kind_mismatch()),
    })
}

fn encode_array_key_by(
    a: &ArrayVal,
    elem_key: impl Fn(&Value) -> Result<Vec<u8>>,
) -> Result<Vec<u8>> {
    let mut out = Vec::new();
    for e in &a.elements {
        match e {
            Value::Null => out.push(0x02), // NULL element — sorts after every present element
            v => {
                out.push(0x01); // present element marker
                out.extend_from_slice(&elem_key(v)?);
            }
        }
    }
    out.push(0x00); // terminator — a shorter element list sorts before a longer one
    out.push(a.ndim() as u8);
    for d in 0..a.ndim() {
        out.extend_from_slice(&(a.dims[d] as u32).to_be_bytes());
        out.extend_from_slice(&encode_int(ScalarType::Int32, a.lbounds[d] as i64));
    }
    Ok(out)
}

/// A built foreign-key probe (spec/design/constraints.md §6.4/§6.8): the bytes to look up in the
/// parent, tagged with which physical tree to probe.
#[derive(Clone)]
pub(crate) enum FkProbe {
    /// The parent's PK storage key (bare member encodings concatenated, in PK key order).
    Pk(Vec<u8>),
    /// A parent unique index's prefix (0x00-tagged slots, in index-key order) + the exact
    /// index name.
    Unique { index: String, prefix: Vec<u8> },
    /// A complete tuple with no equal in the parent's key types — an integer outside a narrower
    /// referenced integer column's range, a non-integral decimal or an inexact `f64` against an
    /// integer or `f32` column (constraints.md §6.2 step 5). It matches no parent key.
    Absent,
}

impl FkProbe {
    /// The raw probe bytes — used to compare against this statement's batch end state (§6.4). Two
    /// probes of one FK share the same byte space (a given FK always probes the PK or always a
    /// fixed unique index), so byte equality is a valid set membership test.
    pub(crate) fn bytes(&self) -> &[u8] {
        match self {
            FkProbe::Pk(b) => b,
            FkProbe::Unique { prefix, .. } => prefix,
            // Every PK key and unique-index prefix is non-empty, so this matches none of them.
            FkProbe::Absent => &[],
        }
    }
}

/// Whether a foreign key may pair a local (referencing) column of type `local` with a referenced
/// column of type `referenced` (constraints.md §6.2 step 5): the same type (typmods are not part of
/// it), two integer types in either direction, an integer referencing a `decimal`, or `f32` with
/// `f64` in either direction. These are the pairs PostgreSQL accepts whose equality jed's comparison
/// matrix also defines (spec/types/compare.toml); every other pair is `42804`.
pub(crate) fn fk_types_comparable(local: &Type, referenced: &Type) -> bool {
    if local == referenced {
        return true;
    }
    let (Some(l), Some(r)) = (local.as_scalar(), referenced.as_scalar()) else {
        return false;
    };
    (l.is_integer() && (r.is_integer() || r.is_decimal())) || (l.is_float() && r.is_float())
}

/// `v` — a value of one foreign-key column — as the EQUAL value of its paired column's type
/// `target` (constraints.md §6.2 step 5), or `None` when that type holds no equal value: an integer
/// outside a narrower integer type's range, a non-integral (or out-of-range) decimal against an
/// integer type, a `f64` that no `f32` represents exactly. Equality is exact, so a converted value
/// encodes to exactly the key bytes of every equal stored value. Same-type values pass unchanged.
pub(crate) fn fk_value_as<'a>(
    target: &Type,
    v: &'a Value,
) -> Result<Option<std::borrow::Cow<'a, Value>>> {
    use std::borrow::Cow;
    if let Some(hu) = host_key_use(target) {
        // A host column whose class follows its typmod holds only the values its use's class
        // holds (layout-classes.md §13.7 7i item 6): one it cannot hold has no equal there.
        return Ok(match v {
            Value::Unfetched(u) => {
                let resolved = crate::format::resolve_unfetched_self(u)?;
                fk_value_as(target, &resolved)?.map(|c| Cow::Owned(c.into_owned()))
            }
            Value::Host(h) if !hu.fits(h) => None,
            _ => Some(Cow::Borrowed(v)),
        });
    }
    let Some(t) = target.as_scalar() else {
        return Ok(Some(Cow::Borrowed(v)));
    };
    Ok(match v {
        Value::Unfetched(u) => {
            let resolved = crate::format::resolve_unfetched_self(u)?;
            fk_value_as(target, &resolved)?.map(|c| Cow::Owned(c.into_owned()))
        }
        Value::Int(n) if t.is_integer() => t.in_range(*n).then_some(Cow::Borrowed(v)),
        Value::Int(n) if t.is_decimal() => Some(Cow::Owned(Value::Decimal(Decimal::from_i64(*n)))),
        Value::Decimal(d) if t.is_integer() => d
            .to_i64_round()
            .filter(|&n| t.in_range(n) && Decimal::from_i64(n).cmp_value(d).is_eq())
            .map(|n| Cow::Owned(Value::Int(n))),
        Value::Float32(f) if t.is_float64() => Some(Cow::Owned(Value::Float64(*f as f64))),
        Value::Float64(f) if t.is_float32() => {
            let n = *f as f32;
            (f.is_nan() || n as f64 == *f).then_some(Cow::Owned(Value::Float32(n)))
        }
        _ => Some(Cow::Borrowed(v)),
    })
}

/// Build the parent-key probe for `fk` from `row`, taking each referenced parent column's value
/// from `row[ordinals[i]]` where `ordinals[i]` supplies `fk.ref_columns[i]`. So the child side
/// passes `ordinals = &fk.columns` (local columns), and a self-reference batch entry passes
/// `ordinals = &fk.ref_columns` (the row viewed as a parent). Returns `None` when any supplied
/// value is NULL (MATCH SIMPLE exempt — §6.3). The probe uses the parent's PK when the referenced
/// set is the PK, else the matching unique index (re-derived deterministically — §6.8).
pub(crate) fn fk_probe(
    fk: &ForeignKeyConstraint,
    parent: &Table,
    parent_colls: &[Option<std::sync::Arc<Collation>>],
    row: &Row,
    ordinals: &[usize],
) -> Result<Option<FkProbe>> {
    // MATCH SIMPLE: a NULL in any supplied (local/parent) column exempts the whole tuple.
    if ordinals.iter().any(|&o| matches!(row[o], Value::Null)) {
        return Ok(None);
    }
    // The value supplying parent column `pcol` (the fk pairing: ref_columns[i] ⇄ ordinals[i]).
    let value_for = |pcol: usize| -> &Value {
        let i = fk
            .ref_columns
            .iter()
            .position(|&r| r == pcol)
            .expect("a parent key column is one of the FK's referenced columns");
        &row[ordinals[i]]
    };
    // Each value as its equal of the parent column's type (§6.2 step 5); a value with none matches
    // no parent key.
    let mut parent_values: Vec<Option<std::borrow::Cow<'_, Value>>> =
        vec![None; parent.columns.len()];
    for &pcol in &fk.ref_columns {
        match fk_value_as(&parent.columns[pcol].ty, value_for(pcol))? {
            Some(v) => parent_values[pcol] = Some(v),
            None => return Ok(Some(FkProbe::Absent)),
        }
    }
    let value_for = |pcol: usize| -> &Value {
        parent_values[pcol]
            .as_deref()
            .expect("a parent key column is one of the FK's referenced columns")
    };
    // The probe must match the PARENT's stored key, so a collated parent key column is encoded with
    // the PARENT's collation (encoding.md §2.12), independent of the child column's own collation.
    let ref_set = sorted_unique(&fk.ref_columns);
    if !parent.pk.is_empty() && sorted_unique(&parent.pk) == ref_set {
        let mut k = Vec::new();
        for &pcol in &parent.pk {
            k.extend_from_slice(&encode_typed_key(
                &parent.columns[pcol].ty,
                value_for(pcol),
                parent_colls[pcol].as_deref(),
            )?);
        }
        Ok(Some(FkProbe::Pk(k)))
    } else {
        // Unreachable through the catalog: CREATE TABLE / ALTER TABLE ADD resolved the referenced
        // set to a unique key (§6.2 step 4) and DROP INDEX / DROP CONSTRAINT / DROP COLUMN refuse to
        // remove the last one (2BP01, §5.5). A file whose catalog breaks that invariant is malformed
        // data, not a crash: XX001, failing closed like any other self-disagreeing persisted state.
        let Some(idx) = parent.indexes.iter().find(|i| {
            i.unique
                && i.column_ordinals()
                    .is_some_and(|c| sorted_unique(&c) == ref_set)
        }) else {
            return Err(EngineError::data_corrupted(format!(
                "foreign key {} references no unique key of table {}",
                fk.name, parent.name
            )));
        };
        let idx_cols = idx
            .column_ordinals()
            .expect("FK target is a plain-column unique index");
        let mut prefix = Vec::new();
        for (i, &pcol) in idx_cols.iter().enumerate() {
            // The parent index's §2.16 ordered present slot (a DESC key inverts its body).
            let body = encode_typed_key(
                &parent.columns[pcol].ty,
                value_for(pcol),
                parent_colls[pcol].as_deref(),
            )?;
            idx.key_order(i).push_present(&mut prefix, &body);
        }
        Ok(Some(FkProbe::Unique {
            index: idx.name.to_string(),
            prefix,
        }))
    }
}

/// Whether `row`'s referencing tuple for `fk` violates MATCH FULL (constraints.md §6.3): the FK is
/// `MATCH FULL` and its local columns mix NULL and non-NULL values. MATCH SIMPLE exempts any tuple
/// with a NULL; MATCH FULL exempts only the all-NULL one.
pub(crate) fn fk_match_full_violated(fk: &ForeignKeyConstraint, row: &Row) -> bool {
    fk.match_full
        && fk.columns.iter().any(|&c| matches!(row[c], Value::Null))
        && fk.columns.iter().any(|&c| !matches!(row[c], Value::Null))
}

/// The access path a parent-side reverse match uses on the child table
/// (spec/design/constraints.md §6.5): the child's PK (`index == None`) or a plain-column ordered
/// B-tree secondary index (`index` = its exact name). `cols` are the leading child key
/// columns, in key order, whose set is exactly the FK's local columns. No path ⇒ the full-scan
/// fallback.
pub(crate) struct FkReversePath {
    pub(crate) index: Option<String>,
    pub(crate) cols: Vec<usize>,
    /// The index's sort order of each leading column (indexes.md §11; empty for the PK path).
    pub(crate) orders: Vec<KeyOrder>,
}

/// Whether `leading` — the first `fk.columns.len()` key columns of a child tree — can serve `fk`'s
/// reverse match: the same column set as the FK's local columns, and every text column collated
/// exactly like its referenced parent column under a collation whose stored keys are not
/// version-skewed (constraints.md §6.5 step 1).
fn fk_reverse_key_usable(
    snap: &Snapshot,
    fk: &ForeignKeyConstraint,
    child: &Table,
    parent: &Table,
    leading: &[usize],
) -> bool {
    if leading.len() != fk.columns.len() || sorted_unique(leading) != sorted_unique(&fk.columns) {
        return false;
    }
    for (slot, &local) in fk.columns.iter().enumerate() {
        let coll = &child.columns[local].collation;
        if *coll != parent.columns[fk.ref_columns[slot]].collation {
            return false;
        }
        if let Some(name) = coll
            && snap.collation_skew(name).is_some()
        {
            return false;
        }
    }
    true
}

/// Whether every index key after the FK's leading columns is a plain fixed-width scalar column, so
/// an entry's storage-key suffix can be located by skipping fixed-width slots (constraints.md §6.5
/// step 1, indexes.md §5.1).
fn fk_reverse_tail_fixed(child: &Table, tail: &[IndexKey]) -> bool {
    tail.iter().all(|key| {
        key.as_column()
            .is_some_and(|c| child.columns[c].ty.peel_width() > 0)
    })
}

/// Encode a parent tuple (FK slot order) as the chosen child key's probe prefix: bare member
/// encodings for the PK, `0x00`-tagged slots for an index (constraints.md §6.5 step 3). Each value
/// is first taken as its equal of the child column's type (§6.2 step 5); `None` when one has no
/// equal there, so no child row can reference the tuple.
pub(crate) fn fk_reverse_prefix(
    path: &FkReversePath,
    fk: &ForeignKeyConstraint,
    child: &Table,
    child_colls: &[Option<std::sync::Arc<Collation>>],
    values: &[Value],
) -> Result<Option<Vec<u8>>> {
    let mut prefix = Vec::new();
    for (i, &c) in path.cols.iter().enumerate() {
        let slot = fk
            .columns
            .iter()
            .position(|&local| local == c)
            .expect("a reverse-path column is one of the FK's local columns");
        let Some(value) = fk_value_as(&child.columns[c].ty, &values[slot])? else {
            return Ok(None);
        };
        let b = encode_typed_key(&child.columns[c].ty, &value, child_colls[c].as_deref())?;
        if path.index.is_some() {
            // the index column's §2.16 present slot (a DESC key inverts its body)
            path.orders[i].push_present(&mut prefix, &b);
        } else {
            prefix.extend_from_slice(&b);
        }
    }
    Ok(Some(prefix))
}

/// Pick the child reverse-match path deterministically: the child PK, then usable non-partial
/// plain-column B-tree indexes in ascending name byte order (the planner's canonical tie
/// order), else `None` — the full scan (constraints.md §6.5 steps 1–2).
pub(crate) fn fk_choose_reverse_path(
    snap: &Snapshot,
    fk: &ForeignKeyConstraint,
    child: &Table,
    parent: &Table,
) -> Option<FkReversePath> {
    let k = fk.columns.len();
    if child.pk.len() >= k && fk_reverse_key_usable(snap, fk, child, parent, &child.pk[..k]) {
        return Some(FkReversePath {
            index: None,
            cols: child.pk[..k].to_vec(),
            orders: Vec::new(),
        });
    }
    let mut best: Option<FkReversePath> = None;
    for ix in &child.indexes {
        if ix.kind != IndexKind::Btree || ix.predicate.is_some() || ix.keys.len() < k {
            continue;
        }
        let Some(leading) = ix.keys[..k]
            .iter()
            .map(IndexKey::as_column)
            .collect::<Option<Vec<usize>>>()
        else {
            continue;
        };
        if !fk_reverse_tail_fixed(child, &ix.keys[k..])
            || !fk_reverse_key_usable(snap, fk, child, parent, &leading)
        {
            continue;
        }
        let name = ix.name.to_string();
        if best
            .as_ref()
            .is_none_or(|b| name < *b.index.as_ref().expect("an index path"))
        {
            best = Some(FkReversePath {
                index: Some(name),
                cols: leading,
                orders: (0..k).map(|i| ix.key_order(i)).collect(),
            });
        }
    }
    best
}

/// Construct a PK tuple's maximal equality prefix plus optional range on the next member. Each
/// filter is walked as a top-level AND chain; ordinary scans pass WHERE, while INL passes ON+WHERE.
pub(crate) fn detect_pk_bound(
    filters: &[&RExpr],
    rel: &ScopeRel,
    sibling_columns: Option<&[(usize, usize)]>,
    catalog: &Engine,
) -> Option<PkBound> {
    let pk = rel.table.pk_indices();
    if pk.is_empty() {
        return None;
    }
    let mut eq_cols = Vec::new();
    let mut range = None;
    for ci in pk {
        let Some(ty) = rel.table.columns[*ci].ty.key_scalar() else {
            break;
        };
        let Some(coll) = key_collation_ctx(catalog, &rel.table.columns[*ci]) else {
            break;
        };
        let mut terms = Vec::new();
        for filter in filters {
            collect_bound_terms_inner(
                filter,
                &KeyMatch::Column(rel.offset + *ci),
                ty,
                coll.as_ref().map(|c| c.name.as_str()),
                sibling_columns,
                true,
                &mut terms,
            );
        }
        let mut eqs = Vec::new();
        let mut ranges = Vec::new();
        for term in terms {
            if matches!(term.op, CmpOp::Eq) {
                eqs.push(term.src);
            } else {
                ranges.push(term);
            }
        }
        if !eqs.is_empty() {
            eq_cols.push(PkEqCol {
                name: rel.table.columns[*ci].name.clone(),
                col_type: ty,
                host: host_key_use(&rel.table.columns[*ci].ty),
                srcs: eqs,
                ranges,
                coll,
            });
            continue;
        }
        if !ranges.is_empty() {
            range = Some(PkRange {
                name: rel.table.columns[*ci].name.clone(),
                col_type: ty,
                host: host_key_use(&rel.table.columns[*ci].ty),
                terms: ranges,
                coll,
            });
        }
        break;
    }
    (!eq_cols.is_empty() || range.is_some()).then_some(PkBound {
        eq_cols,
        range,
        member_count: pk.len(),
    })
}

/// `sibling_cutoff` (index-nested-loop join, cost.md §3 "JOIN"): when `Some(cut)`, a bare column
/// reference whose GLOBAL index is `< cut` — an EARLIER join relation's column — is a valid bound
/// source (`BoundSrc::Sibling`), resolved per outer row from the combined left-hand row. `None`
/// (the ordinary once-materialized bound) accepts only literals/params/outer references.
/// What a bound's key operand is (spec/design/indexes.md §5): a plain column at a global ordinal
/// (the PK bound and a column index key), or a resolved index EXPRESSION matched structurally
/// against a WHERE conjunct operand (an expression index key). For the expression form, the key's
/// `Column(i)` is table-local and matches a WHERE `Column(i + offset)`.
pub(crate) enum KeyMatch<'a> {
    Column(usize),
    Expr(&'a RExpr, usize),
}

impl KeyMatch<'_> {
    fn matches(&self, x: &RExpr) -> bool {
        match self {
            KeyMatch::Column(idx) => is_column(x, *idx),
            KeyMatch::Expr(e, offset) => expr_matches_shifted(x, e, *offset, true),
        }
    }
}

/// Structural equality for implication, conflict inference and estimation. Only key matching
/// admits concrete callback calls and range constructors (indexes.md §5.1).
pub(crate) fn rexpr_eq_shifted(a: &RExpr, b: &RExpr, offset: usize) -> bool {
    expr_matches_shifted(a, b, offset, false)
}

/// Compare the query operand to a resolved expression in table-local coordinates. B-tree and
/// GiST keys share the same comparison at every depth. An unsupported shape gives no match.
fn expr_matches_shifted(a: &RExpr, b: &RExpr, offset: usize, index_key: bool) -> bool {
    use RExpr::*;
    if !kreg_equal(a, b, index_key) {
        return false;
    }
    let same = |x: &RExpr, y: &RExpr| expr_matches_shifted(x, y, offset, index_key);
    let same_args = |xs: &[RExpr], ys: &[RExpr]| {
        xs.len() == ys.len() && xs.iter().zip(ys).all(|(x, y)| same(x, y))
    };
    match (a, b) {
        (Column(x), Column(y)) => *x == *y + offset,
        (ConstInt(x, tx), ConstInt(y, ty)) => x == y && tx == ty,
        (ConstBool(x), ConstBool(y)) => x == y,
        (ConstText(x), ConstText(y)) => x == y,
        (ConstNull, ConstNull) => true,
        (
            ScalarFunc {
                func: fa,
                args: aa,
                result: ra,
                ..
            },
            ScalarFunc {
                func: fb,
                args: ab,
                result: rb,
                ..
            },
        ) => fa == fb && ra == rb && same_args(aa, ab),
        // A concrete callback's frozen id pins the overload and its input types. Its role,
        // effective strictness and input collation belong to the individual call.
        (
            HostFunc {
                id: ia,
                name: na,
                args: aa,
                result: ra,
                strict: sa,
                coll: ca,
                op: oa,
                cast: xa,
                generic: None,
                call_sigs: None,
                volatile: false,
                ..
            },
            HostFunc {
                id: ib,
                name: nb,
                args: ab,
                result: rb,
                strict: sb,
                coll: cb,
                op: ob,
                cast: xb,
                generic: None,
                call_sigs: None,
                volatile: false,
                ..
            },
        ) if index_key => {
            ia == ib
                && na == nb
                && ra == rb
                && sa == sb
                && ca == cb
                && xa == xb
                && oa.as_ref().map(|op| &op.symbol) == ob.as_ref().map(|op| &op.symbol)
                && same_args(aa, ab)
        }
        (RangeCtor { elem: ea, args: aa }, RangeCtor { elem: eb, args: ab }) if index_key => {
            ea == eb && same_args(aa, ab)
        }
        // COALESCE(a, b, …) is a legal (immutable-iff-args-are) index expression (grammar.md
        // §51), so an index on COALESCE(x, 0) must match the same spelling in a query.
        (
            Coalesce {
                args: aa,
                coerce_decimal: da,
            },
            Coalesce {
                args: ab,
                coerce_decimal: db,
            },
        ) => da == db && same_args(aa, ab),
        // NULLIF(a, b) is likewise a legal index expression (grammar.md §58).
        (
            NullIf {
                args: aa,
                coerce_decimal: da,
                widen_float: wa,
            },
            NullIf {
                args: ab,
                coerce_decimal: db,
                widen_float: wb,
            },
        ) => da == db && wa == wb && same_args(aa, ab),
        // GREATEST/LEAST(a, b, …) is likewise a legal index expression (grammar.md §52); a
        // GREATEST index must not match a LEAST query (the `greatest` discriminant is compared),
        // nor an index built under a different text collation (compared by name — a collation-X
        // index must not answer a collation-Y query).
        (
            GreatestLeast {
                args: aa,
                coerce_decimal: da,
                greatest: ga,
                collation: ca,
            },
            GreatestLeast {
                args: ab,
                coerce_decimal: db,
                greatest: gb,
                collation: cb,
            },
        ) => {
            ga == gb
                && da == db
                && ca.as_ref().map(|c| &c.name) == cb.as_ref().map(|c| &c.name)
                && same_args(aa, ab)
        }
        (
            Arith {
                op: oa,
                lhs: la,
                rhs: ra,
                result: ta,
                ..
            },
            Arith {
                op: ob,
                lhs: lb,
                rhs: rb,
                result: tb,
                ..
            },
        ) => oa == ob && ta == tb && same(la, lb) && same(ra, rb),
        (
            Cast {
                inner: ia,
                target: ta,
                typmod: None,
                varchar_len: None,
                temporal: None,
                to_entry: ea,
                ..
            },
            Cast {
                inner: ib,
                target: tb,
                typmod: None,
                varchar_len: None,
                temporal: None,
                to_entry: eb,
                ..
            },
        ) => {
            ta == tb && ea.as_ref().map(|e| &e.name) == eb.as_ref().map(|e| &e.name) && same(ia, ib)
        }
        (Neg { operand: x, .. }, Neg { operand: y, .. }) => same(x, y),
        (Not(x, _), Not(y, _)) => same(x, y),
        // A comparison (`status = 'active'`, `amt > 0`) is the canonical partial-index predicate
        // shape (indexes.md §9): same operator + same derived collation + structurally-equal operands.
        (
            Compare {
                op: oa,
                lhs: la,
                rhs: ra,
                collation: ca,
                ..
            },
            Compare {
                op: ob,
                lhs: lb,
                rhs: rb,
                collation: cb,
                ..
            },
        ) => {
            // `=`/`<>` are byte identity under every collation (collation.md §7), so their
            // collation never changes the value — only an ordering comparison must agree on it (a
            // persisted index expression derives by the storage rule, §1 "Function results").
            oa == ob
                && (matches!(oa, CmpOp::Eq | CmpOp::Ne)
                    || ca.as_ref().map(|c| c.name.as_str()) == cb.as_ref().map(|c| c.name.as_str()))
                && same(la, lb)
                && same(ra, rb)
        }
        (And(la, ra, _), And(lb, rb, _)) => same(la, lb) && same(ra, rb),
        // An `InList` is its left-deep OR chain (cost.md §7f), so OR nodes and lists compare by
        // their left spines: the same disjuncts in the same order. For two `Or` nodes this is the
        // pairwise rule, unrolled.
        (Or(..) | InList(_), Or(..) | InList(_)) => {
            let (sa, sb) = (or_spine(a, index_key), or_spine(b, index_key));
            sa.len() == sb.len() && sa.iter().zip(&sb).all(|(x, y)| same(x, y))
        }
        (
            IsNull {
                operand: x,
                negated: na,
                ..
            },
            IsNull {
                operand: y,
                negated: nb,
                ..
            },
        ) => na == nb && same(x, y),
        // A boolean test (`active IS TRUE`, grammar.md §66): the same test, written the same way.
        (
            IsBoolean {
                operand: x,
                test: ta,
                negated: na,
            },
            IsBoolean {
                operand: y,
                test: tb,
                negated: nb,
            },
        ) => ta == tb && na == nb && same(x, y),
        // `lower(x)` / `upper(x)` (spec/design/collation.md §16) resolve to a dedicated `Casing`
        // node — NOT `ScalarFunc` — so an index on `lower(email)` (the headline expression-index
        // shape) matches ONLY if this arm is present. The fold is deterministic (engine-global
        // casing regime, identical at index-build and query-eval), so the match is sound: same
        // `upper` direction + a matching argument.
        (
            Casing {
                upper: ua, arg: aa, ..
            },
            Casing {
                upper: ub, arg: ab, ..
            },
        ) => ua == ub && same(aa, ab),
        _ => false,
    }
}

/// The disjuncts of an OR's left spine in order — an `InList`'s operands are its own left-deep
/// chain's. Keep a nested registered OR whole so key comparison checks its binding.
fn or_spine(e: &RExpr, index_key: bool) -> Vec<&RExpr> {
    let mut rights = Vec::new();
    let mut node = e;
    loop {
        match node {
            RExpr::Or(_, _, Some(_)) if index_key && !rights.is_empty() => break,
            RExpr::Or(l, r, _) => {
                rights.push(r.as_ref());
                node = l;
            }
            RExpr::InList(operands) => {
                rights.extend(operands[1..].iter().rev());
                node = &operands[0];
            }
            _ => break,
        }
    }
    rights.push(node);
    rights.reverse();
    rights
}

pub(crate) fn collect_bound_terms(
    e: &RExpr,
    key: &KeyMatch,
    pk_type: ScalarType,
    col_coll: Option<&str>,
    sibling_columns: Option<&[(usize, usize)]>,
    terms: &mut Vec<BoundTerm>,
) {
    collect_bound_terms_inner(e, key, pk_type, col_coll, sibling_columns, false, terms);
}

fn collect_bound_terms_inner(
    e: &RExpr,
    key: &KeyMatch,
    pk_type: ScalarType,
    col_coll: Option<&str>,
    sibling_columns: Option<&[(usize, usize)]>,
    offsets: bool,
    terms: &mut Vec<BoundTerm>,
) {
    match e {
        RExpr::And(l, r, _) => {
            collect_bound_terms_inner(l, key, pk_type, col_coll, sibling_columns, offsets, terms);
            collect_bound_terms_inner(r, key, pk_type, col_coll, sibling_columns, offsets, terms);
        }
        // `<>` is not a contiguous range, so it never seeds an index/PK bound — it stays in the
        // residual filter (a full scan + filter). Skipping it here keeps the deterministic cost
        // identical to Go/TS, where `asBoundTerm` excludes it the same way.
        // A comparison bounds the key only when ITS resolved collation matches the key column's
        // frozen collation (`col_coll`) — so the comparison orders text the SAME way the B-tree is
        // keyed (spec/design/collation.md §8). `C` key ⇔ a `C`/byte comparison (both `None`); a
        // collated key ⇔ a comparison under the SAME collation (the column's implicit collation, or
        // an explicit `COLLATE "<that name>"`). A comparison under a DIFFERENT collation —
        // `name COLLATE "C"` over a `unicode` column, `COLLATE "de"` over `unicode` — does NOT
        // match: its order disagrees with the stored keys, so it stays a full scan + residual
        // filter. (A *skewed* collated key never reaches here — `key_collation_ctx` refuses the
        // whole bound, §12.) The probe is then encoded in the key column's form (sort key for a
        // collated `Full` column — `build_key_bound`/`index_bound_rows`). One exception: an EQUALITY
        // on an expression key bounds under any comparison collation (one that reaches here is
        // `C`-keyed — a collated expression key stops the prefix first), since every deterministic
        // collation's `=` is byte identity (§7) — so `lower(email) = $1` still seeks when `email` is
        // collated and the comparison inherits that collation through `lower` (§1 "Function
        // results").
        RExpr::Compare {
            op,
            lhs,
            rhs,
            collation,
            ..
        } if !matches!(op, CmpOp::Ne)
            && (collation.as_ref().map(|c| c.name.as_str()) == col_coll
                || (matches!(op, CmpOp::Eq) && matches!(key, KeyMatch::Expr(..)))) =>
        {
            let is_pk = |x: &RExpr| key.matches(x);
            // The key operand on either side (op flipped when it is on the right); the other side a
            // matching-type const-source. Anything else contributes no term.
            let source = |x: &RExpr| {
                if offsets
                    && !matches!(op, CmpOp::Eq)
                    && pk_type.is_integer()
                    && let RExpr::Arith {
                        op: arith @ (ArithOp::Add | ArithOp::Sub),
                        result,
                        lhs,
                        rhs,
                        kreg: None,
                    } = x
                    && *result == pk_type
                    && let (RExpr::Param(i), RExpr::ConstInt(c, _)) = (lhs.as_ref(), rhs.as_ref())
                {
                    return Some(BoundSrc::ParamOffset(*i, *arith, *c));
                }
                const_source(x, pk_type, sibling_columns)
            };
            let term = if is_pk(lhs) {
                source(rhs).map(|src| BoundTerm { op: *op, src })
            } else if is_pk(rhs) {
                source(lhs).map(|src| BoundTerm {
                    op: flip_cmp(*op),
                    src,
                })
            } else {
                None
            };
            if let Some(t) = term {
                terms.push(t);
            }
        }
        _ => {}
    }
}

/// Recognize a const-source operand whose static type matches the PK's storage type (a promoted
/// comparison — e.g. `intpk = 2.5` → a `ConstDecimal` — does not match, so it stays residual). A
/// bare correlated `OuterColumn` IS a const-source (its value is a runtime constant for a given
/// outer row); arithmetic etc. are not. A type-mismatched outer reference is wrapped in a `Cast` by
/// the resolver (as for the literal case above), so it never arrives here bare — the type check is
/// implicit and the match stays sound.
///
/// `sibling_cutoff` opens the index-nested-loop door (cost.md §3 "JOIN"): when `Some(cut)`, a bare
/// `Column(g)` whose GLOBAL index is `< cut` — a column of an EARLIER join relation — is a
/// `BoundSrc::Sibling`, resolved per outer row from the combined left-hand row. Like `OuterColumn`,
/// a bare sibling column implies a type match (a mismatch is a `Cast`, never bare — sound). A
/// same-relation or later-relation column is `>= cut`, so it stays residual (`None`).
pub(crate) fn const_source(
    e: &RExpr,
    pk_type: ScalarType,
    sibling_columns: Option<&[(usize, usize)]>,
) -> Option<BoundSrc> {
    match e {
        RExpr::Param(i) => Some(BoundSrc::Param(*i)),
        RExpr::ConstNull => Some(BoundSrc::Null),
        RExpr::ConstInt(n, _) if pk_type.is_integer() => Some(BoundSrc::Int(*n)),
        RExpr::ConstBool(b) if pk_type.is_bool() => Some(BoundSrc::Bool(*b)),
        // A timestamp constant pairs only with a timestamp key, which seeks by its class's carrier.
        RExpr::ConstTimestamp(m) if pk_type == crate::host_type::timestamp_entry().carrier() => {
            Some(BoundSrc::Timestamp(*m))
        }
        // A timestamptz constant pairs only with a timestamptz key, which seeks by its class's
        // carrier.
        RExpr::ConstTimestamptz(m)
            if pk_type == crate::host_type::timestamptz_entry().carrier() =>
        {
            Some(BoundSrc::Timestamp(*m))
        }
        // A date or time constant pairs only with a key of its type, which seeks by its class's
        // carrier (builtin-registration.md §3.6 item 5).
        RExpr::ConstDate(d) if pk_type == crate::host_type::date_entry().carrier() => {
            Some(BoundSrc::Date(*d))
        }
        RExpr::ConstTime(t) if pk_type == crate::host_type::time_entry().carrier() => {
            Some(BoundSrc::Time(*t))
        }
        RExpr::ConstText(s) if pk_type.is_text() => Some(BoundSrc::Text(s.clone())),
        // A bpchar key holds the stripped value, so the probe is the stripped string (§2.18).
        RExpr::ConstBpchar(s) if pk_type.is_bpchar() => {
            Some(BoundSrc::Text(crate::value::bpchar_trim(s).to_string()))
        }
        // The comparison's resolution pairs a host key only with a constant of its own type, and the
        // bound encoder keys it by its class (indexes.md §5.1, host-types.md §8).
        RExpr::ConstHost(v) => Some(BoundSrc::Host(v.clone())),
        RExpr::ConstDecimal(d) if pk_type.is_decimal() => Some(BoundSrc::Decimal(d.clone())),
        // Either width bounds either float key (a per-pair float comparison); encode_bound_key
        // converts it exactly or finds no equal key.
        RExpr::ConstFloat32(v) if pk_type.is_float() => Some(BoundSrc::Float32(*v)),
        RExpr::ConstFloat64(v) if pk_type.is_float() => Some(BoundSrc::Float64(*v)),
        RExpr::ConstInterval(iv) if pk_type.is_interval() => Some(BoundSrc::Interval(*iv)),
        RExpr::OuterColumn { level, index } => Some(BoundSrc::Outer {
            level: *level,
            index: *index,
        }),
        RExpr::Column(g)
            if sibling_columns.is_some_and(|ranges| {
                ranges.iter().any(|(start, end)| *g >= *start && *g < *end)
            }) =>
        {
            Some(BoundSrc::Sibling(*g))
        }
        _ => None,
    }
}

/// Encode one source interval into logical key space. NULL makes the disjunct empty; an
/// unencodable equality cannot match and is also empty, while an unencodable range endpoint is
/// dropped as a sound widening because the complete predicate remains the residual filter.
fn build_logical_interval(
    key_type: ScalarType,
    host: Option<&HostKeyUse>,
    terms: &[BoundTerm],
    params: &[Value],
    outer: &[&[Value]],
    coll: Option<&Collation>,
    left: &[Value],
) -> Option<KeyBound> {
    let mut b = KeyBound::unbounded();
    for term in terms {
        let (key, inc) = term_probe_key(
            key_type, host, term.op, &term.src, params, outer, coll, left,
        );
        let key = match key {
            BoundKey::Null => return None,
            BoundKey::OutOfRange if matches!(term.op, CmpOp::Eq) => return None,
            BoundKey::OutOfRange => continue,
            BoundKey::Key(k) => k,
        };
        match term.op {
            CmpOp::Eq => {
                intersect_lo(&mut b, &key, true);
                intersect_hi(&mut b, &key, true);
            }
            CmpOp::Gt | CmpOp::Ge => intersect_lo(&mut b, &key, inc),
            CmpOp::Lt | CmpOp::Le => intersect_hi(&mut b, &key, inc),
            CmpOp::Ne => {}
        }
    }
    (!bound_empty(&b)).then_some(b)
}

fn intersect_bounds(mut a: KeyBound, b: &KeyBound) -> KeyBound {
    if let Some(lo) = &b.lo {
        intersect_lo(&mut a, lo, b.lo_inc);
    }
    if let Some(hi) = &b.hi {
        intersect_hi(&mut a, hi, b.hi_inc);
    }
    a
}

#[allow(clippy::too_many_arguments)]
pub(crate) fn canonical_interval_set(
    key_type: ScalarType,
    host: Option<&HostKeyUse>,
    specs: &[IntervalSpec],
    clip_terms: &[BoundTerm],
    params: &[Value],
    outer: &[&[Value]],
    coll: Option<&Collation>,
    left: &[Value],
) -> Vec<KeyBound> {
    let clip = if clip_terms.is_empty() {
        KeyBound::unbounded()
    } else if let Some(b) =
        build_logical_interval(key_type, host, clip_terms, params, outer, coll, left)
    {
        b
    } else {
        return Vec::new();
    };
    let mut intervals: Vec<KeyBound> = Vec::with_capacity(specs.len());
    for spec in specs {
        if let Some(array) = &spec.array {
            // An array disjunct's points are clipped by its own leaf's comparisons, then the clip.
            let point_clip = if spec.terms.is_empty() {
                clip.clone()
            } else if let Some(b) =
                build_logical_interval(key_type, host, &spec.terms, params, outer, coll, left)
            {
                intersect_bounds(b, &clip)
            } else {
                continue;
            };
            let Some(keys) = array_point_keys(key_type, host, array, params, outer, coll, left)
            else {
                if !bound_empty(&point_clip) {
                    intervals.push(point_clip);
                }
                continue;
            };
            for key in keys {
                let mut point = KeyBound::unbounded();
                intersect_lo(&mut point, &key, true);
                intersect_hi(&mut point, &key, true);
                let b = intersect_bounds(point, &point_clip);
                if !bound_empty(&b) {
                    intervals.push(b);
                }
            }
            continue;
        }
        let Some(b) =
            build_logical_interval(key_type, host, &spec.terms, params, outer, coll, left)
        else {
            continue;
        };
        let b = intersect_bounds(b, &clip);
        if !bound_empty(&b) {
            intervals.push(b);
        }
    }
    merge_key_intervals(intervals, key_type.is_fixed_width())
}

/// Sort intervals by lower endpoint and merge those that overlap or touch, and — when every key byte
/// is fixed-width — closed intervals adjacent under `prefix_successor`.
fn merge_key_intervals(mut intervals: Vec<KeyBound>, fixed_width: bool) -> Vec<KeyBound> {
    intervals.sort_by(|a, b| match (&a.lo, &b.lo) {
        (None, None) => b.lo_inc.cmp(&a.lo_inc),
        (None, Some(_)) => std::cmp::Ordering::Less,
        (Some(_), None) => std::cmp::Ordering::Greater,
        (Some(x), Some(y)) => x.cmp(y).then_with(|| b.lo_inc.cmp(&a.lo_inc)),
    });
    let mut out: Vec<KeyBound> = Vec::with_capacity(intervals.len());
    for next in intervals {
        let Some(cur) = out.last_mut() else {
            out.push(next);
            continue;
        };
        let mut merge = cur.hi.is_none() || next.lo.is_none();
        if !merge {
            let cmp = next.lo.as_ref().unwrap().cmp(cur.hi.as_ref().unwrap());
            merge = cmp.is_lt() || (cmp.is_eq() && (cur.hi_inc || next.lo_inc));
            if !merge && fixed_width && cur.hi_inc && next.lo_inc {
                merge = prefix_successor(cur.hi.as_ref().unwrap()) == next.lo;
            }
        }
        if !merge {
            out.push(next);
            continue;
        }
        if cur.hi.is_none() {
            continue;
        }
        match (&next.hi, &cur.hi) {
            (None, _) => {
                cur.hi = None;
                cur.hi_inc = false;
            }
            (Some(n), Some(c)) if n > c || (n == c && next.hi_inc) => {
                cur.hi = Some(n.clone());
                cur.hi_inc = next.hi_inc;
            }
            _ => {}
        }
    }
    out
}

/// The cap on a composite-PK tuple set's running product of member counts (cost.md §3): a later
/// member with more than one point that would exceed it is not consumed, nor any member after it,
/// so the unmetered cartesian expansion stays input-linear.
pub(crate) const MAX_KEY_SET_PROBES: usize = 65536;

impl PkKeySet {
    /// The set's canonical storage-key intervals for one execution.
    pub(crate) fn intervals(
        &self,
        params: &[Value],
        outer: &[&[Value]],
        left: &[Value],
    ) -> Vec<KeyBound> {
        if !self.tuple.is_empty() {
            return tuple_interval_set(self, params, outer, left);
        }
        canonical_interval_set(
            self.pk_type,
            self.host.as_ref(),
            &self.specs,
            &self.clip,
            params,
            outer,
            self.coll.as_deref(),
            left,
        )
    }
}

/// A point member's sorted, de-duplicated encoded points (never merged), each inside the member's
/// clip. A member with no set has the single point its equalities agree on.
/// `None` when a membership subquery among its sources is not yet folded, so it has no points.
fn member_points(
    m: &TupleMember,
    params: &[Value],
    outer: &[&[Value]],
    left: &[Value],
) -> Option<Vec<Vec<u8>>> {
    let coll = m.coll.as_deref();
    let host = m.host.as_ref();
    let Some(clip) = build_logical_interval(m.col_type, host, &m.clip, params, outer, coll, left)
    else {
        return Some(Vec::new());
    };
    let Some(specs) = &m.specs else {
        return Some(clip.lo.into_iter().collect());
    };
    let inside = |key: &[u8], within: &KeyBound| {
        let mut point = KeyBound::unbounded();
        intersect_lo(&mut point, key, true);
        intersect_hi(&mut point, key, true);
        !bound_empty(&intersect_bounds(point, within))
    };
    let mut keys: Vec<Vec<u8>> = Vec::new();
    for spec in specs {
        if let Some(array) = &spec.array {
            // The array's points are clipped by their own leaf's comparisons as well as the clip.
            let within = if spec.terms.is_empty() {
                clip.clone()
            } else if let Some(b) =
                build_logical_interval(m.col_type, host, &spec.terms, params, outer, coll, left)
            {
                intersect_bounds(b, &clip)
            } else {
                continue;
            };
            let points = array_point_keys(m.col_type, host, array, params, outer, coll, left)?;
            keys.extend(points.into_iter().filter(|key| inside(key, &within)));
            continue;
        }
        if let Some(b) =
            build_logical_interval(m.col_type, host, &spec.terms, params, outer, coll, left)
            && let Some(key) = b.lo
            && inside(&key, &clip)
        {
            keys.push(key);
        }
    }
    keys.sort();
    keys.dedup();
    Some(keys)
}

/// The final member's canonical logical intervals: its set clipped by its clip, or with no set the
/// one interval its clip describes.
fn final_member_intervals(
    m: &TupleMember,
    params: &[Value],
    outer: &[&[Value]],
    left: &[Value],
) -> Vec<KeyBound> {
    let coll = m.coll.as_deref();
    let host = m.host.as_ref();
    match &m.specs {
        Some(specs) => {
            canonical_interval_set(m.col_type, host, specs, &m.clip, params, outer, coll, left)
        }
        None => build_logical_interval(m.col_type, host, &m.clip, params, outer, coll, left)
            .into_iter()
            .collect(),
    }
}

fn concat_key(p: &[u8], k: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(p.len() + k.len());
    out.extend_from_slice(p);
    out.extend_from_slice(k);
    out
}

/// Evaluate a tuple set's members in key order (cost.md §3): the cartesian product of the point
/// members' keys — bare for a PK (`orders = None`), each member's §2.16 present slot under its
/// `orders[i]` for an index — as prefixes in byte order, and the final member's
/// canonical logical intervals when it is consumed, with the consumed count and whether the final
/// member was consumed. A later member with more than one point that would take the running product
/// over [`MAX_KEY_SET_PROBES`] ends the walk unconsumed. An empty member empties the set: `None`.
fn expand_tuple_prefixes(
    tuple: &[TupleMember],
    orders: Option<&[KeyOrder]>,
    params: &[Value],
    outer: &[&[Value]],
    left: &[Value],
) -> Option<(Vec<Vec<u8>>, Vec<KeyBound>, usize, bool)> {
    let mut prefixes: Vec<Vec<u8>> = vec![Vec::new()];
    let mut final_intervals: Vec<KeyBound> = Vec::new();
    let mut has_final = false;
    let mut consumed = 0usize;
    for (i, m) in tuple.iter().enumerate() {
        let (points, intervals) = if m.point {
            // A membership subquery not yet folded has no points: the set widens to the prefixes
            // so far, as at the probe cap.
            let Some(points) = member_points(m, params, outer, left) else {
                break;
            };
            (points, Vec::new())
        } else {
            (Vec::new(), final_member_intervals(m, params, outer, left))
        };
        let count = if m.point {
            points.len()
        } else {
            intervals.len()
        };
        if count == 0 {
            return None;
        }
        if i > 0 && count > 1 && count > MAX_KEY_SET_PROBES / prefixes.len() {
            break;
        }
        consumed += 1;
        if !m.point {
            final_intervals = intervals;
            has_final = true;
            break;
        }
        // An index member's points become its ordered slots, re-sorted into physical byte order (a
        // DESC member's inverted bodies reverse the logical order).
        let points = match orders {
            None => points,
            Some(orders) => {
                let mut slots: Vec<Vec<u8>> =
                    points.iter().map(|k| orders[i].present_slot(k)).collect();
                slots.sort();
                slots
            }
        };
        let mut next = Vec::with_capacity(prefixes.len() * count);
        for p in &prefixes {
            for k in &points {
                next.push(concat_key(p, k));
            }
        }
        prefixes = next;
    }
    Some((prefixes, final_intervals, consumed, has_final))
}

/// Resolve a composite-PK tuple set (cost.md §3): each prefix a tuple point, a prefix range, or the
/// final member's intervals under it, then canonicalized.
fn tuple_interval_set(
    ks: &PkKeySet,
    params: &[Value],
    outer: &[&[Value]],
    left: &[Value],
) -> Vec<KeyBound> {
    let Some((prefixes, final_intervals, consumed, has_final)) =
        expand_tuple_prefixes(&ks.tuple, None, params, outer, left)
    else {
        return Vec::new();
    };
    let complete = consumed == ks.member_count && !has_final;
    let mut out: Vec<KeyBound> = Vec::with_capacity(prefixes.len() * final_intervals.len().max(1));
    for p in &prefixes {
        if complete {
            out.push(KeyBound {
                lo: Some(p.clone()),
                lo_inc: true,
                hi: Some(p.clone()),
                hi_inc: true,
            });
            continue;
        }
        if !has_final {
            out.push(KeyBound {
                lo: (!p.is_empty()).then(|| p.clone()),
                lo_inc: true,
                hi: prefix_successor(p),
                hi_inc: false,
            });
            continue;
        }
        for iv in &final_intervals {
            let lo = match &iv.lo {
                None => (!p.is_empty()).then(|| p.clone()),
                Some(lo) if iv.lo_inc => Some(concat_key(p, lo)),
                Some(lo) => match prefix_successor(&concat_key(p, lo)) {
                    Some(next) => Some(next),
                    None => continue,
                },
            };
            let hi = match &iv.hi {
                None => prefix_successor(p),
                Some(hi) if iv.hi_inc => prefix_successor(&concat_key(p, hi)),
                Some(hi) => Some(concat_key(p, hi)),
            };
            let b = KeyBound {
                lo,
                lo_inc: true,
                hi,
                hi_inc: false,
            };
            if !bound_empty(&b) {
                out.push(b);
            }
        }
    }
    merge_key_intervals(out, ks.all_fixed)
}

impl IndexKeySet {
    /// The set's canonical index-key intervals for one execution, in index-key order (cost.md §3
    /// "Multi-column secondary indexes").
    pub(crate) fn probes(
        &self,
        params: &[Value],
        outer: &[&[Value]],
        left: &[Value],
    ) -> Vec<IndexProbe> {
        let Some((prefixes, final_intervals, consumed, has_final)) =
            expand_tuple_prefixes(&self.tuple, Some(&self.orders), params, outer, left)
        else {
            return Vec::new();
        };
        let mut out = Vec::new();
        for p in &prefixes {
            if !has_final {
                out.push(IndexProbe {
                    bound: KeyBound {
                        lo: Some(p.clone()),
                        lo_inc: true,
                        hi: prefix_successor(p),
                        hi_inc: false,
                    },
                    prefix_len: p.len(),
                    suffix: self.slots[consumed..].to_vec(),
                });
                continue;
            }
            for iv in &final_intervals {
                let phys = index_logical_interval(iv, self.orders[consumed - 1]);
                let b = prefixed_interval(p, phys);
                if !bound_empty(&b) {
                    out.push(IndexProbe {
                        bound: b,
                        prefix_len: p.len(),
                        suffix: self.slots[consumed - 1..].to_vec(),
                    });
                }
            }
        }
        // The probes are disjoint; a DESC final member emits its intervals in reverse physical order,
        // so order them by their lower endpoint — the index-key order the walk must follow.
        out.sort_by(|a, b| a.bound.lo.cmp(&b.bound.lo));
        if !self.all_fixed || out.len() < 2 {
            return out;
        }
        // Every slot is fixed-width, so the merged intervals recover their suffix by width from the
        // key's start.
        merge_key_intervals(out.into_iter().map(|pr| pr.bound).collect(), true)
            .into_iter()
            .map(|bound| IndexProbe {
                bound,
                prefix_len: 0,
                suffix: self.slots.clone(),
            })
            .collect()
    }
}

/// Place a one-slot physical interval ([`index_logical_interval`]) under the encoded prefix `p`; an
/// unbounded upper end (the DESC NULLS FIRST present region tops the slot) becomes `succ(p)`.
pub(crate) fn prefixed_interval(p: &[u8], phys: KeyBound) -> KeyBound {
    KeyBound {
        lo: Some(match &phys.lo {
            Some(lo) => concat_key(p, lo),
            None => p.to_vec(),
        }),
        lo_inc: phys.lo.is_none() || phys.lo_inc,
        hi: match &phys.hi {
            Some(hi) => Some(concat_key(p, hi)),
            None => prefix_successor(p),
        },
        hi_inc: phys.hi.is_some() && phys.hi_inc,
    }
}

/// Map one key element's LOGICAL interval (bare order-preserving key bytes, ascending) to its
/// physical slot interval under `order` (encoding.md §2.16): the present region `[tag, tag+1)` of the
/// slot, tightened by the logical bounds. An ascending order keeps the endpoints (`v` ↦ `tag‖v`); a
/// DESC order inverts each body, which reverses memcmp order over the prefix-free key bodies, so the
/// logical lower bound becomes the physical upper bound and vice versa — `≥ v` ↦ `< succ(tag‖~v)`,
/// `> v` ↦ `< tag‖~v`, `< v` ↦ `≥ succ(tag‖~v)`, `≤ v` ↦ `≥ tag‖~v`. The result is half-open
/// (`lo` inclusive, `hi` exclusive) whenever both ends are bounded.
pub(crate) fn index_logical_interval(logical: &KeyBound, order: KeyOrder) -> KeyBound {
    let tag = order.present_tag();
    let mut b = KeyBound {
        lo: Some(vec![tag]),
        lo_inc: true,
        hi: prefix_successor(&[tag]),
        hi_inc: false,
    };
    // (physical endpoint, which side, inclusive-as-written) for one logical endpoint.
    let mut tighten = |key: &[u8], logical_lo: bool, inc: bool| {
        let slot = order.present_slot(key);
        // An ascending order keeps the side; DESC flips it.
        let phys_lo = logical_lo != order.desc;
        // Inclusive lower bound `slot`, exclusive upper bound `slot` or `succ(slot)`.
        match (phys_lo, inc) {
            (true, true) => intersect_lo(&mut b, &slot, true),
            (true, false) => match prefix_successor(&slot) {
                Some(next) => intersect_lo(&mut b, &next, true),
                None => {
                    b.lo = Some(slot.clone());
                    b.hi = Some(slot);
                    b.hi_inc = false;
                }
            },
            (false, true) => {
                if let Some(next) = prefix_successor(&slot) {
                    intersect_hi(&mut b, &next, false);
                }
            }
            (false, false) => intersect_hi(&mut b, &slot, false),
        }
    };
    if let Some(lo) = &logical.lo {
        tighten(lo, true, logical.lo_inc);
    }
    if let Some(hi) = &logical.hi {
        tighten(hi, false, logical.hi_inc);
    }
    b
}

enum PkEqualityPrefix {
    Empty,
    Widened(KeyBound),
    Exact(Vec<u8>),
}

/// Encode the PK equality prefix once, including every duplicate-source and same-column range
/// contradiction. A float source that cannot be represented by the deferred key codec preserves
/// the existing sound range widening.
fn build_pk_equality_prefix(
    bp: &PkBound,
    params: &[Value],
    outer: &[&[Value]],
    left: &[Value],
) -> PkEqualityPrefix {
    let mut p = Vec::new();
    for ec in &bp.eq_cols {
        let mut agreed: Option<Vec<u8>> = None;
        for src in &ec.srcs {
            let key = match encode_probe_key(
                ec.col_type,
                ec.host.as_ref(),
                src,
                params,
                outer,
                ec.coll.as_deref(),
                left,
            ) {
                BoundKey::Null => return PkEqualityPrefix::Empty,
                // Float bound encoding remains deferred. Preserve the old sound widening (and its
                // INL re-scan shape), retaining only an already-encoded tuple prefix.
                BoundKey::OutOfRange if ec.col_type.is_float() => {
                    return PkEqualityPrefix::Widened(if p.is_empty() {
                        KeyBound::unbounded()
                    } else {
                        KeyBound {
                            lo: Some(p.clone()),
                            lo_inc: true,
                            hi: prefix_successor(&p),
                            hi_inc: false,
                        }
                    });
                }
                BoundKey::OutOfRange => return PkEqualityPrefix::Empty,
                BoundKey::Key(k) => k,
            };
            match &agreed {
                None => agreed = Some(key),
                Some(prev) if *prev == key => {}
                Some(_) => return PkEqualityPrefix::Empty,
            }
        }
        for term in &ec.ranges {
            let (key, inc) = term_probe_key(
                ec.col_type,
                ec.host.as_ref(),
                term.op,
                &term.src,
                params,
                outer,
                ec.coll.as_deref(),
                left,
            );
            let key = match key {
                BoundKey::Null => return PkEqualityPrefix::Empty,
                BoundKey::OutOfRange => continue,
                BoundKey::Key(k) => k,
            };
            let cmp = agreed
                .as_ref()
                .expect("PK equality member has a source")
                .cmp(&key);
            // The term's inclusivity in the key space, which a host key use may move.
            let false_term = match term.op {
                CmpOp::Gt | CmpOp::Ge if inc => cmp.is_lt(),
                CmpOp::Gt | CmpOp::Ge => !cmp.is_gt(),
                CmpOp::Lt | CmpOp::Le if inc => cmp.is_gt(),
                CmpOp::Lt | CmpOp::Le => !cmp.is_lt(),
                CmpOp::Eq | CmpOp::Ne => false,
            };
            if false_term {
                return PkEqualityPrefix::Empty;
            }
        }
        let key = agreed.expect("PK equality member has a source");
        if p.is_empty() {
            p = key;
        } else {
            p.extend_from_slice(&key);
        }
    }
    PkEqualityPrefix::Exact(p)
}

/// Build a PK tuple's concrete storage-key range. Equality members append bare encodings to P; a
/// complete tuple is `[P,P]`, a proper prefix is `[P,prefix-successor(P))`, and a next-member range
/// tightens that prefix interval.
pub(crate) fn build_key_bound(
    bp: &PkBound,
    params: &[Value],
    outer: &[&[Value]],
    left: &[Value],
) -> Option<KeyBound> {
    let p = match build_pk_equality_prefix(bp, params, outer, left) {
        PkEqualityPrefix::Empty => return None,
        PkEqualityPrefix::Widened(bound) => return Some(bound),
        PkEqualityPrefix::Exact(p) => p,
    };
    if bp.eq_cols.len() == bp.member_count {
        return Some(KeyBound {
            lo: Some(p.clone()),
            lo_inc: true,
            hi: Some(p),
            hi_inc: true,
        });
    }
    let mut b = KeyBound {
        lo: (!p.is_empty()).then(|| p.clone()),
        lo_inc: true,
        hi: prefix_successor(&p),
        hi_inc: false,
    };
    if let Some(rng) = &bp.range {
        for t in &rng.terms {
            let (key, inc) = term_probe_key(
                rng.col_type,
                rng.host.as_ref(),
                t.op,
                &t.src,
                params,
                outer,
                rng.coll.as_deref(),
                left,
            );
            let key = match key {
                BoundKey::Null => return None,
                BoundKey::OutOfRange => continue,
                BoundKey::Key(k) => k,
            };
            let mut endpoint = p.clone();
            endpoint.extend_from_slice(&key);
            // The term's inclusivity in the key space, which a host key use may move.
            match t.op {
                CmpOp::Gt | CmpOp::Ge if !inc => {
                    let next = prefix_successor(&endpoint)?;
                    intersect_lo(&mut b, &next, true)
                }
                CmpOp::Gt | CmpOp::Ge => intersect_lo(&mut b, &endpoint, true),
                CmpOp::Lt | CmpOp::Le if !inc => intersect_hi(&mut b, &endpoint, false),
                CmpOp::Lt | CmpOp::Le => {
                    if let Some(next) = prefix_successor(&endpoint) {
                        intersect_hi(&mut b, &next, false);
                    }
                }
                CmpOp::Eq | CmpOp::Ne => {}
            }
        }
    }
    if bound_empty(&b) { None } else { Some(b) }
}

pub(crate) enum CompletePkPoint {
    NotPoint,
    Empty,
    Key(Vec<u8>),
}

/// Resolve a full-PK equality plan to its one storage key. The equality-prefix encoder is shared
/// with the general bound path, but this point form does not duplicate the key into `[lo, hi]`.
pub(crate) fn build_complete_pk_point(
    bp: &PkBound,
    params: &[Value],
    outer: &[&[Value]],
    left: &[Value],
) -> CompletePkPoint {
    if bp.eq_cols.len() != bp.member_count || bp.range.is_some() {
        return CompletePkPoint::NotPoint;
    }
    match build_pk_equality_prefix(bp, params, outer, left) {
        PkEqualityPrefix::Empty => CompletePkPoint::Empty,
        PkEqualityPrefix::Exact(key) => CompletePkPoint::Key(key),
        PkEqualityPrefix::Widened(_) => CompletePkPoint::NotPoint,
    }
}

/// Turn an index access predicate into a concrete index-key range at exec time (indexes.md §5.1).
/// Encode the equality prefix into `p` (the concatenated present slots), then — if there is a range
/// column — start from `[P, P‖0x01)` (the upper endpoint stops before the range column's NULL slot,
/// since a range is never true for NULL) and intersect each range term; otherwise the range is
/// `[P, byte-successor(P))` (every entry extending `P`). `None` ⇒ the bound admits no key (a NULL /
/// disagreeing prefix equality, a NULL range endpoint, or a contradictory range). The returned
/// `usize` is `len(P)`, the byte count the row-key suffix skip advances past the equality-prefix
/// slots before width-skipping the remaining components.
pub(crate) fn build_index_bound(
    ib: &IndexBound,
    params: &[Value],
    outer: &[&[Value]],
    left: &[Value],
) -> Option<(KeyBound, usize)> {
    let mut p: Vec<u8> = Vec::new();
    for ec in &ib.eq_cols {
        // Every equality const-source on this column must encode to ONE agreed value: a NULL is
        // 3VL-never-true, a disagreement (`a = 1 AND a = 2`) is a contradiction, and an out-of-range
        // integer can equal no stored value — all provably empty.
        let mut agreed: Option<Vec<u8>> = None;
        for src in &ec.srcs {
            let k = match encode_probe_key(
                ec.col_type,
                ec.host.as_ref(),
                src,
                params,
                outer,
                ec.coll.as_deref(),
                left,
            ) {
                BoundKey::Null | BoundKey::OutOfRange => return None,
                BoundKey::Key(k) => k,
            };
            match &agreed {
                None => agreed = Some(k),
                Some(prev) if *prev == k => {}
                Some(_) => return None,
            }
        }
        // The column's §2.16 present slot (a DESC key inverts its body).
        let key = agreed.expect("an equality column has at least one source");
        p.reserve(1 + key.len());
        ec.order.push_present(&mut p, &key);
    }
    if ib.endpoint.is_some() {
        return Some((
            prefixed_interval(
                &p,
                index_logical_interval(&KeyBound::unbounded(), ib.suffix[0].order),
            ),
            p.len(),
        ));
    }
    let Some(rng) = &ib.range else {
        // Pure equality prefix: [P, byte-successor(P)).
        let len = p.len();
        let b = KeyBound {
            hi: prefix_successor(&p),
            hi_inc: false,
            lo: Some(p),
            lo_inc: true,
        };
        return Some((b, len));
    };
    // Equality prefix P + a range on the next column: the present region of that column's slot
    // `[P‖tag, P‖tag+1)` (the order's NULL byte sits outside it — a range is never true for NULL),
    // tightened by each term's logical interval mapped through the column's order (§2.16; a DESC
    // column swaps the byte endpoints).
    let mut logical = KeyBound::unbounded();
    for t in &rng.terms {
        // A collated range column's probe is the collation's sort key (the stored key form).
        let (key, inc) = term_probe_key(
            rng.col_type,
            rng.host.as_ref(),
            t.op,
            &t.src,
            params,
            outer,
            rng.coll.as_deref(),
            left,
        );
        let key = match key {
            BoundKey::Null => return None,
            // An endpoint with no key: drop this half-bound (a wider, still-sound scan).
            BoundKey::OutOfRange => continue,
            BoundKey::Key(k) => k,
        };
        match t.op {
            CmpOp::Ge | CmpOp::Gt => intersect_lo(&mut logical, &key, inc),
            CmpOp::Lt | CmpOp::Le => intersect_hi(&mut logical, &key, inc),
            // `=` never reaches range terms (filtered into the equality prefix); `<>` never becomes a
            // bound term at all. Both contribute no half-bound.
            CmpOp::Eq | CmpOp::Ne => {}
        }
    }
    if bound_empty(&logical) {
        return None;
    }
    let b = prefixed_interval(&p, index_logical_interval(&logical, rng.order));
    if bound_empty(&b) {
        None
    } else {
        Some((b, p.len()))
    }
}

/// Encode a const-source's value into the PK's storage key (the same codec INSERT uses — `encode_int`
/// for integer/timestamp widths, the raw 16 bytes for uuid, the 1-byte `bool-byte` for boolean).
/// `Param`/`Outer`/`Sibling` resolve to a runtime `Value` first (the param table / the enclosing
/// outer row / the current combined left-hand row) and then encode through the shared path.
pub(crate) fn encode_bound_key(
    pk_ty: ScalarType,
    src: &BoundSrc,
    params: &[Value],
    outer: &[&[Value]],
    coll: Option<&Collation>,
    left: &[Value],
) -> BoundKey {
    match src {
        BoundSrc::Null => BoundKey::Null,
        BoundSrc::Int(n) => {
            if pk_ty.in_range(*n) {
                BoundKey::Key(encode_int(pk_ty, *n))
            } else {
                BoundKey::OutOfRange
            }
        }
        BoundSrc::Bool(b) => BoundKey::Key(encode_bool(*b)),
        BoundSrc::Timestamp(m) => BoundKey::Key(encode_int(pk_ty, *m)),
        BoundSrc::Date(d) => BoundKey::Key(encode_int(pk_ty, *d as i64)),
        BoundSrc::Time(t) => BoundKey::Key(encode_int(pk_ty, *t)),
        BoundSrc::Text(s) => encode_text_bound(s, coll),
        // A host value's key is its body's bytea key (host-types.md §8).
        BoundSrc::Host(v) => encode_value_key(pk_ty, v, coll),
        BoundSrc::Decimal(d) => BoundKey::Key(d.encode_key()),
        BoundSrc::Float32(v) => encode_value_key(pk_ty, &Value::Float32(*v), coll),
        BoundSrc::Float64(v) => encode_value_key(pk_ty, &Value::Float64(*v), coll),
        BoundSrc::Interval(iv) => BoundKey::Key(iv.encode_key()),
        BoundSrc::Param(i) => encode_value_key(pk_ty, &params[*i], coll),
        BoundSrc::ParamOffset(i, op, c) => match params[*i] {
            Value::Int(x) => match eval_arith(*op, x, *c, pk_ty) {
                Ok(value) => encode_value_key(pk_ty, &value, coll),
                // Keep the residual responsible for any reachable overflow.
                Err(_) => BoundKey::OutOfRange,
            },
            Value::Null => BoundKey::Null,
            _ => BoundKey::OutOfRange,
        },
        // A correlated reference: column `index` of the enclosing row `level` hops out — the same
        // indexing the evaluator uses for `RExpr::OuterColumn` (innermost outer row is last).
        BoundSrc::Outer { level, index } => {
            encode_value_key(pk_ty, &outer[outer.len() - level][*index], coll)
        }
        // Index-nested-loop: the GLOBAL column index of an earlier join relation, read from the
        // current combined left-hand row (cost.md §3 "JOIN"). The join loop always passes a `left`
        // wide enough (the running row spans columns `[0, rel.offset)`, and `Sibling` indices are
        // `< rel.offset`); a stray out-of-range index widens to a full scan rather than panic.
        BoundSrc::Sibling(index) => match left.get(*index) {
            Some(v) => encode_value_key(pk_ty, v, coll),
            None => BoundKey::OutOfRange,
        },
    }
}

/// [`encode_bound_key`] for an equality source of a key column whose host key use is `host`
/// (`None` for every other column, which takes `encode_bound_key` unchanged): `Null` also reports
/// a value the use's class cannot hold, which equals no key (layout-classes.md §13.7 7i item 6).
pub(crate) fn encode_probe_key(
    key_ty: ScalarType,
    host: Option<&HostKeyUse>,
    src: &BoundSrc,
    params: &[Value],
    outer: &[&[Value]],
    coll: Option<&Collation>,
    left: &[Value],
) -> BoundKey {
    match host {
        None => encode_bound_key(key_ty, src, params, outer, coll, left),
        Some(_) => term_probe_key(key_ty, host, CmpOp::Eq, src, params, outer, coll, left).0,
    }
}

/// Resolve a range term whose source [`encode_bound_key`] could not key (indexes.md §5.1): an
/// integer outside the key type's range admits no key (`Null`) or every one, and the latter reads as
/// the type's own extreme, inclusive. Any other source drops the half-bound (`OutOfRange`).
fn integer_range_beyond(
    key_ty: ScalarType,
    op: CmpOp,
    inc: bool,
    src: &BoundSrc,
    params: &[Value],
    outer: &[&[Value]],
    left: &[Value],
) -> (BoundKey, bool) {
    let n = match src {
        BoundSrc::Int(n) => Some(*n),
        BoundSrc::Param(i) => int_value(&params[*i]),
        BoundSrc::Outer { level, index } => int_value(&outer[outer.len() - level][*index]),
        BoundSrc::Sibling(index) => left.get(*index).and_then(int_value),
        _ => None,
    };
    let Some(n) = n.filter(|&n| !key_ty.in_range(n)) else {
        return (BoundKey::OutOfRange, inc);
    };
    let lower = matches!(op, CmpOp::Gt | CmpOp::Ge);
    if lower == (n > 0) {
        return (BoundKey::Null, inc);
    }
    let extreme = if lower { key_ty.min() } else { key_ty.max() };
    (BoundKey::Key(encode_int(key_ty, extreme)), true)
}

fn int_value(v: &Value) -> Option<i64> {
    match v {
        Value::Int(n) => Some(*n),
        _ => None,
    }
}

/// Encode a bound term `key op src` as [`encode_bound_key`] does, with the term's inclusivity in
/// the key space (`op`'s own: inclusive for `=`, `>=` and `<=`). For a column whose host key use is
/// `host` it keys the source's value by [`HostKeyUse::probe`], which may move the bound (another
/// inclusivity), report it empty (`Null`: no row satisfies the term) or drop it (`OutOfRange`), as
/// layout-classes.md §13.7 7i item 6 says.
#[allow(clippy::too_many_arguments)]
pub(crate) fn term_probe_key(
    key_ty: ScalarType,
    host: Option<&HostKeyUse>,
    op: CmpOp,
    src: &BoundSrc,
    params: &[Value],
    outer: &[&[Value]],
    coll: Option<&Collation>,
    left: &[Value],
) -> (BoundKey, bool) {
    let inc = matches!(op, CmpOp::Eq | CmpOp::Ge | CmpOp::Le);
    let Some(hu) = host else {
        let key = encode_bound_key(key_ty, src, params, outer, coll, left);
        if matches!(key, BoundKey::OutOfRange) && op != CmpOp::Eq && key_ty.is_integer() {
            return integer_range_beyond(key_ty, op, inc, src, params, outer, left);
        }
        return (key, inc);
    };
    let v = match src {
        BoundSrc::Null => return (BoundKey::Null, inc),
        BoundSrc::Host(v) => v,
        BoundSrc::Param(i) => &params[*i],
        BoundSrc::Outer { level, index } => &outer[outer.len() - level][*index],
        BoundSrc::Sibling(index) => match left.get(*index) {
            Some(v) => v,
            None => return (BoundKey::OutOfRange, inc),
        },
        _ => return (BoundKey::OutOfRange, inc),
    };
    match v {
        // NULL is 3VL-never-true; any other kind keys nothing here (a sound, wider scan).
        Value::Null => (BoundKey::Null, inc),
        Value::Host(h) => match hu.probe(h, op) {
            HostProbe::Key(k, inc) => (BoundKey::Key(k), inc),
            HostProbe::Empty => (BoundKey::Null, inc),
            HostProbe::Drop => (BoundKey::OutOfRange, inc),
        },
        _ => (BoundKey::OutOfRange, inc),
    }
}

/// Encode a `text` probe into a key bound: the raw `text-terminated-escape` bytes for a `C` key
/// (`coll == None`, the fast path, encoding.md §2.4), or the collation's UCA sort key
/// (`text-collated-sortkey`, §2.12) for a `Full`-collated key. A sort-key build that fails on an
/// unmapped code point (the `0A000` the write/compare path raises, collation.md §6) becomes
/// `OutOfRange` here: the probe matches no stored (always-mapped) key, so the term contributes no
/// bound and the scan widens to a full scan + residual filter — which reproduces the exact
/// non-pushdown answer (empty for `=`, since equality is byte-identity §7; the `0A000` for an
/// ordering compare iff any row is actually scanned). Deterministic and identical across cores.
pub(crate) fn encode_text_bound(s: &str, coll: Option<&Collation>) -> BoundKey {
    match coll {
        Some(c) => match collation::sort_key(c, s) {
            Ok(k) => BoundKey::Key(k),
            Err(_) => BoundKey::OutOfRange,
        },
        None => BoundKey::Key(encode_terminated(s.as_bytes())),
    }
}

/// Encode a runtime `Value` (a bound param or a resolved outer column) into the PK's storage key.
/// A NULL value makes the comparison 3VL-unknown (an empty range); a value of a kind no key can
/// hold drops its half-bound, widening — still sound; an integer outside the PK width equals no key
/// and is resolved for a range by [`term_probe_key`]. `coll`
/// selects a `text` value's key form (collated sort key vs raw bytes — `encode_text_bound`).
pub(crate) fn encode_value_key(pk_ty: ScalarType, v: &Value, coll: Option<&Collation>) -> BoundKey {
    match v {
        Value::Null => BoundKey::Null,
        Value::Bool(b) => BoundKey::Key(encode_bool(*b)),
        Value::Uuid(u) => BoundKey::Key(u.to_vec()),
        // A promoted source (an integer sibling/outer column against a decimal key, or a decimal
        // one against an integer key — the comparison widened int → decimal) is first converted
        // to the key's type, as an `= ANY` element is (cost.md §3): an integer is the equal
        // decimal; a decimal is that integer when it is integral and in range, else it equals no
        // key (OutOfRange: an empty equality, a dropped range half-bound).
        Value::Int(n) if pk_ty.is_decimal() => BoundKey::Key(Decimal::from_i64(*n).encode_key()),
        Value::Decimal(d) if pk_ty.is_integer() => match d
            .to_i64_round()
            .filter(|&n| pk_ty.in_range(n) && Decimal::from_i64(n).cmp_value(d).is_eq())
        {
            Some(n) => BoundKey::Key(encode_int(pk_ty, n)),
            None => BoundKey::OutOfRange,
        },
        Value::Int(n) => {
            if pk_ty.in_range(*n) {
                BoundKey::Key(encode_int(pk_ty, *n))
            } else {
                BoundKey::OutOfRange
            }
        }
        Value::Timestamp(m) | Value::Timestamptz(m) => BoundKey::Key(encode_int(pk_ty, *m)),
        Value::Date(d) => BoundKey::Key(encode_int(pk_ty, *d as i64)),
        Value::Time(t) => BoundKey::Key(encode_int(pk_ty, *t)),
        Value::Text(s) => encode_text_bound(s, coll),
        Value::Bpchar(s) => encode_text_bound(crate::value::bpchar_trim(s), coll),
        Value::Bytea(b) => BoundKey::Key(encode_terminated(b)),
        // A host value keys as the built-in value of its class (host-types.md §8), a custom-key
        // value as its key (§2.3); one with no key (an unavailable type) drops its half-bound.
        Value::Host(h) => match h.key() {
            Ok(k) => BoundKey::Key(k),
            Err(_) => BoundKey::OutOfRange,
        },
        Value::Decimal(d) => BoundKey::Key(d.encode_key()),
        Value::Interval(iv) => BoundKey::Key(iv.encode_key()),
        Value::Float32(v) if pk_ty == ScalarType::Float32 => BoundKey::Key(encode_f32_key(*v)),
        Value::Float64(v) if pk_ty == ScalarType::Float64 => BoundKey::Key(encode_f64_key(*v)),
        // A float of the other width (a per-pair float comparison, f32 = f64) is first converted
        // to the key's type, as an `= ANY` element is (point_value): an f32 is the equal f64; an
        // f64 is that f32 when exactly one, else it equals no key (OutOfRange: an empty equality, a
        // dropped range half-bound).
        Value::Float32(v) if pk_ty == ScalarType::Float64 => {
            BoundKey::Key(encode_f64_key(f64::from(*v)))
        }
        Value::Float64(v) if pk_ty == ScalarType::Float32 => {
            let n = *v as f32;
            if v.is_nan() || f64::from(n) == *v {
                BoundKey::Key(encode_f32_key(n))
            } else {
                BoundKey::OutOfRange
            }
        }
        _ => BoundKey::OutOfRange,
    }
}

/// Tighten `b`'s lower bound to the more restrictive of (current, key); at an equal key an exclusive
/// bound (`inc=false`) wins.
pub(crate) fn intersect_lo(b: &mut KeyBound, key: &[u8], inc: bool) {
    let replace = match &b.lo {
        None => true,
        Some(cur) => key > cur.as_slice() || (key == cur.as_slice() && !inc),
    };
    if replace {
        b.lo = Some(key.to_vec());
        b.lo_inc = inc;
    }
}

/// Tighten `b`'s upper bound to the more restrictive of (current, key); at an equal key an exclusive
/// bound wins.
pub(crate) fn intersect_hi(b: &mut KeyBound, key: &[u8], inc: bool) {
    let replace = match &b.hi {
        None => true,
        Some(cur) => key < cur.as_slice() || (key == cur.as_slice() && !inc),
    };
    if replace {
        b.hi = Some(key.to_vec());
        b.hi_inc = inc;
    }
}

/// Whether the bound admits no key: lo above hi, or lo == hi with a non-inclusive endpoint.
pub(crate) fn bound_empty(b: &KeyBound) -> bool {
    match (&b.lo, &b.hi) {
        (Some(lo), Some(hi)) => {
            use std::cmp::Ordering::{Equal, Greater};
            match lo.cmp(hi) {
                Greater => true,
                Equal => !(b.lo_inc && b.hi_inc),
                _ => false,
            }
        }
        _ => false,
    }
}

/// A resolved set operation (spec/design/grammar.md §25): both operands planned with the same
/// parent scope (so a correlated set-op subquery works), the unified output types, and the
/// trailing ORDER BY / LIMIT / OFFSET resolved by output column.
pub(crate) struct SetOpPlan {
    pub(crate) op: SetOpKind,
    pub(crate) all: bool,
    pub(crate) lhs: QueryPlan,
    pub(crate) rhs: QueryPlan,
    pub(crate) column_names: Vec<String>,
    pub(crate) column_types: Vec<ResolvedType>,
    /// Each output column's collation derivation (spec/design/collation.md §1 "Set operations"):
    /// the inputs' common collation, implicit (an explicit input is demoted), `Conflicted` for a
    /// UNION ALL column over conflicting implicit collations, `None` for a non-text column.
    pub(crate) column_derivs: Vec<Deriv>,
    /// Each output column keeps the inputs' common domain and typmod (create-table-as.md §2).
    pub(crate) column_decls: Vec<OutputDecl>,
    /// (output slot, descending, nulls_first) — the trailing ORDER BY resolved by output name.
    pub(crate) order: Vec<SortKey>,
    pub(crate) limit: Option<i64>,
    pub(crate) offset: Option<i64>,
    /// Each arm's per-column conversion to the common type (host-types.md §5.3, types.md §5),
    /// applied as the arm's rows arrive; `None` when no column converts.
    pub(crate) convert: Option<SetopConverts>,
}

/// A set operation's per-column conversions to the common type, one per arm (host-types.md §5.3,
/// types.md §5).
pub(crate) struct SetopConverts {
    pub(crate) lhs: Vec<SetopConvert>,
    pub(crate) rhs: Vec<SetopConvert>,
}

/// One arm column's conversion to a set operation's common type (host-types.md §5.3).
#[derive(Default)]
pub(crate) enum SetopConvert {
    /// Nothing converts.
    #[default]
    None,
    /// A registered implicit cast's function (its host function id).
    Cast(usize),
    /// A registered implicit cast's function applied to each element of an array value (host-types.md
    /// §5.3 "Arrays of host types").
    ArrayCast(usize),
    /// A bare string literal column read by a host type's input.
    Input(HostEntry),
    /// A bare string literal column read as a built-in type at resolve (types.md §5): the resolved
    /// literal, evaluated for each of the arm's text rows.
    Literal(Box<RExpr>),
}

/// A pull-based row cursor (Volcano-style): `next` yields one row, `None` at end of stream. The
/// cost meter is threaded IN per call rather than stored as a field, so the source holds no
/// borrow of it and the one `&mut Meter` is charged down a single call path with no aliasing —
/// the discipline that keeps this mirror-able with the Go/TS cores (CLAUDE.md §2). This is the
/// seam the streaming + point-lookup work (TODO Phase 6) builds on; today only `ScanSource`
/// exists and feeds the existing materialize-then-join pipeline unchanged, so results and cost
/// are byte-identical.
///
/// Charges the page_read block (one per B-tree node — spec/design/cost.md §3 "page_read") once,
/// before the first row, then storage_row_read per row yielded: the same units in the same order
/// as the inline scan loop it replaced. `rows` is the in-key-order materialization (eager today,
/// via `iter_in_key_order`; a lazy leaf walk later) — the charge accounting is identical either
/// way because cost is the logical node/row count, not a physical leaf fetch (pager.md §5). The
/// block fires on the first `next` even for an empty table (node_count 0 ⇒ a no-op charge), so
/// the accrued total never moves. `next` returns `Result` so the later lazy walk's leaf-fault
/// error has a home; the eager form never errors.
pub(crate) struct ScanSource {
    pub(crate) rows: std::vec::IntoIter<Row>,
    pub(crate) node_count: i64,
    pub(crate) charged_block: bool,
}

impl ScanSource {
    pub(crate) fn new(rows: Vec<Row>, node_count: i64) -> Self {
        ScanSource {
            rows: rows.into_iter(),
            node_count,
            charged_block: false,
        }
    }

    pub(crate) fn next(&mut self, m: &mut Meter) -> Result<Option<Row>> {
        // Enforce the cost ceiling before pulling the next row (CLAUDE.md §13): a runaway scan
        // (or a JOIN/correlated re-scan built on this source) stops deterministically once
        // accrued cost reaches the limit. No-op when unlimited (spec/design/cost.md §6).
        m.guard()?;
        if !self.charged_block {
            m.charge(COSTS.page_read * self.node_count);
            self.charged_block = true;
        }
        match self.rows.next() {
            Some(row) => {
                m.charge(COSTS.storage_row_read);
                Ok(Some(row))
            }
            None => Ok(None),
        }
    }
}

/// The environment threaded into the per-row evaluator (spec/design/grammar.md §26): the
/// engine (to run a correlated subquery's plan), the bound parameters, and the stack of
/// enclosing rows (innermost LAST) a correlated reference reads. `outer` is empty at the top
/// level; a correlated subquery pushes the current row before running its inner plan, so an
/// `OuterColumn { level, index }` reads `outer[outer.len() - level][index]`.
pub(crate) struct EvalEnv<'a> {
    pub(crate) exec: &'a Engine,
    pub(crate) params: &'a [Value],
    pub(crate) outer: &'a [&'a [Value]],
    /// The statement's one entropy+clock state (spec/design/entropy.md §5 — shared by every
    /// evaluation of the statement, [`SessionState::statement_rng`]): the uuidv7 monotonic
    /// counter + the once-resolved statement clock + its transaction's clock cell, in `Cell`s
    /// (interior mutability — `EvalEnv` is `&`-shared; the draw order is fixed by eval order). The
    /// injected random/clock sources live on the session's environment (handle-scoped); only the
    /// uuid generators and clock readers touch any of this.
    pub(crate) rng: &'a crate::seam::StmtRng,
    /// The statement's CTE execution context (spec/design/cte.md §5), so a FROM reference at any
    /// nesting depth delivers a CTE's rows. `CteCtx::empty()` for every non-`WITH` statement.
    pub(crate) ctes: CteCtx<'a>,
    /// The evaluating site's prefetched host-function outcomes (extensibility.md §4.2.1), or `None`
    /// — a host call then invokes its kernel for the current row alone.
    pub(crate) host_batch: Option<&'a HostBatch>,
}

/// Whether `plan` is the single-table, no-blocking-operator **streaming scan** shape
/// (spec/design/cost.md §3, streaming.md §4) — a single relation, no join / aggregate / window, an
/// output order the chosen bound already yields, and a real table store. Without ORDER BY, LIMIT
/// observes the access path's existing deterministic order; with neither, the scan streams when a
/// projection computes a value. With ORDER BY, a PK/PK-set bound must
/// preserve PK order, or an ordered-index bound/set must walk the exact ordering index.
pub(crate) fn streaming_scan_eligible(plan: &SelectPlan) -> bool {
    if !(plan.rels.len() == 1
        && plan.joins.is_empty()
        && !plan.is_agg
        && !plan.has_window
        && plan.rels[0].srf.is_none()
        && plan.rels[0].cte.is_none()
        && plan.rels[0].derived.is_none())
    {
        return false;
    }
    let bound = plan.phys.rel_bounds[0].as_ref();
    if plan.order.is_empty() {
        if plan.limit.is_some() {
            return !plan.distinct;
        }
        // Without a LIMIT, the scan streams when a projection computes a value: the rows it reads are
        // needed only one at a time (streaming.md §4, memory.md §5.4). A projection of bare columns
        // keeps its columnar or eager lane, whose buffer is the output itself, and a scan that calls a
        // host function keeps the buffered projection, which feeds a batched kernel in larger chunks
        // than a streaming read-ahead window (extensibility.md §4.2.1).
        return !plan.distinct
            && plan.distinct_on == 0
            && !projects_only_columns(plan)
            && !calls_host_function(plan);
    }
    if plan.phys.pk_ordered {
        return matches!(
            bound,
            None | Some(ScanBound::Pk(_))
                | Some(ScanBound::PkSet(_))
                | Some(ScanBound::Gin(_))
                | Some(ScanBound::Gist(_))
        );
    }
    match (&plan.phys.index_order, bound) {
        (Some(io), Some(bound)) => index_order_compatible_bound(io, Some(bound)),
        _ => false,
    }
}

/// Whether every projection is a bare column reference (none computes a value). An empty projection
/// list counts as bare.
fn projects_only_columns(plan: &SelectPlan) -> bool {
    plan.projections
        .iter()
        .all(|p| matches!(p, RExpr::Column(_)))
}

/// Whether the plan's projections or WHERE call a host function, by the walk index dependencies use
/// (`walk_host_calls`).
pub(crate) fn calls_host_function(plan: &SelectPlan) -> bool {
    plan.filter
        .get()
        .is_some_and(|f| rexpr_calls_host_callback(f) || rexpr_calls_host_def(f))
        || plan
            .projections
            .iter()
            .any(|p| rexpr_calls_host_callback(p) || rexpr_calls_host_def(p))
}

pub(crate) fn pull_streaming_scan_eligible(plan: &SelectPlan) -> bool {
    streaming_scan_eligible(plan)
        && matches!(plan.phys.rel_bounds[0], None | Some(ScanBound::Pk(_)))
}

pub(crate) fn index_order_compatible_bound(io: &IndexOrder, bound: Option<&ScanBound>) -> bool {
    match bound {
        None => true,
        Some(ScanBound::Index(ib)) => ib.name_key == io.name_key,
        Some(ScanBound::IndexSet(ks)) => ks.name_key == io.name_key,
        _ => false,
    }
}

/// Whether `plan` is a shape [`project_columnar`](Engine::project_columnar) specializes: a bare-column
/// projection over a single base table with no join / aggregate / window / DISTINCT / ORDER BY / LIMIT /
/// OFFSET and no index/GIN/GiST bound — a plain `SELECT c0, c3, … FROM t [WHERE …]` whose output is the
/// (optionally filtered) scan-order rows narrowed to a column subset. A residual filter is allowed (A3):
/// `project_columnar` applies it over the lanes into a selection vector. Pure plan inspection (charges
/// nothing), so a bail is free and the general materialize path runs with identical results + cost; the
/// store / paging / spillable / column-range gates live in `project_columnar`, which declines to that
/// path. LIMIT/OFFSET is excluded deliberately: a LIMIT with no ORDER BY streams with an early exit
/// ([`streaming_scan_eligible`]), which the whole-table gather must not steal.
pub(crate) fn vectorized_project_eligible(plan: &SelectPlan) -> bool {
    if plan.is_agg || plan.has_window || plan.distinct {
        return false;
    }
    if plan.rels.len() != 1 || !plan.joins.is_empty() {
        return false;
    }
    let rel = &plan.rels[0];
    if rel.srf.is_some() || rel.cte.is_some() || rel.derived.is_some() || rel.lateral {
        return false;
    }
    // No ORDER BY / LIMIT / OFFSET (those route to a streaming / sort / index path). A residual filter is
    // fine — project_columnar vectorizes it (A3).
    if !plan.order.is_empty() || plan.limit.is_some() || plan.offset.is_some() {
        return false;
    }
    // Full scan or a primary-key bound only — an index / GIN / GiST bound changes the scan mechanics.
    if matches!(
        plan.phys.rel_bounds[0],
        Some(ScanBound::Index(_))
            | Some(ScanBound::Gin(_))
            | Some(ScanBound::Gist(_))
            | Some(ScanBound::PkSet(_))
            | Some(ScanBound::IndexSet(_))
    ) {
        return false;
    }
    // Every projection must be a bare column reference: a bare `RExpr::Column` evaluates to `row[index]`
    // with zero operator_eval, so gathering it from a dense lane is cost-identical. An expression
    // projection (`c0 + 1`, a function call) charges operator_eval and needs a row — it keeps the row path.
    if plan.projections.is_empty() {
        return false;
    }
    plan.projections
        .iter()
        .all(|p| matches!(p, RExpr::Column(_)))
}

/// A plain reduction can bypass per-aggregate selections and callback staging.
pub(crate) fn vectorized_spec_eligible(spec: &AggSpec) -> bool {
    spec.filter.is_none()
        && direct_fold_spec(spec)
        && !spec.operand.as_ref().is_some_and(rexpr_calls_host_callback)
}

/// The direct fold can prefetch eligible host calls in bounded windows.
/// Accumulators see survivors in scan order, including decimal running-sum charges.
pub(crate) fn direct_fold_spec(spec: &AggSpec) -> bool {
    if spec.distinct
        || !spec.filter.as_ref().is_none_or(discard_safe)
        || spec.osa.is_some()
        || spec.hypo.is_some()
        || spec.order.is_some()
    {
        return false;
    }
    match spec.plan {
        AggPlan::CountStar => spec.operand.is_none(),
        AggPlan::Count
        | AggPlan::SumInt
        | AggPlan::SumDecimal
        | AggPlan::Avg
        | AggPlan::SumFloat(_)
        | AggPlan::AvgFloat(_)
        | AggPlan::Min
        | AggPlan::Max => spec.operand.as_ref().is_some_and(discard_safe),
        _ => false,
    }
}

/// Open a lane attempt's record of the uncorrelated subqueries it runs (`ATTEMPT_INITS`).
pub(crate) fn begin_attempt_inits() {
    ATTEMPT_INITS.with(|a| a.borrow_mut().push(Vec::new()));
}

/// Close the innermost attempt's record: a discarded attempt clears every result it produced, an
/// accepted one passes them to the enclosing attempt (whose own discard must clear them too).
pub(crate) fn end_attempt_inits(accepted: bool) {
    ATTEMPT_INITS.with(|a| {
        let mut stack = a.borrow_mut();
        let ran = stack.pop().unwrap_or_default();
        if !accepted {
            for slot in &ran {
                *slot.result.borrow_mut() = None;
            }
        } else if let Some(parent) = stack.last_mut() {
            parent.extend(ran);
        }
    });
}

/// Whether evaluating `e` leaves nothing behind, so a lane attempt that evaluated it can be discarded
/// and the statement run again on the row path (cost.md §6.1). A deliberate allowlist: columns,
/// constants, parameters, the operators over them, the datetime nodes, and the calls of a built-in
/// or host function, operator or cast whose registration is not volatile (builtin-registration.md
/// §3.3 item 4) — nothing that reads entropy, the per-call clock or a sequence, runs a subquery or
/// keeps per-node state. Anything else — a volatile call, a regex (its compile is charged once per
/// node), other array operations, JSON/range operators — is not safe, and such a statement keeps the row path
/// wherever the lane would be an attempt.
pub(crate) fn discard_safe(e: &RExpr) -> bool {
    match e {
        RExpr::Column(_)
        | RExpr::Param(_)
        | RExpr::ConstInt(..)
        | RExpr::ConstBool(_)
        | RExpr::ConstText(_)
        | RExpr::ConstBpchar(_)
        | RExpr::ConstDecimal(_)
        | RExpr::ConstFloat32(_)
        | RExpr::ConstFloat64(_)
        | RExpr::ConstEnum(_)
        | RExpr::ConstHost(_)
        | RExpr::ConstTimestamp(_)
        | RExpr::ConstTimestamptz(_)
        | RExpr::ConstTime(_)
        | RExpr::ConstDate(_)
        | RExpr::ConstInterval(_)
        | RExpr::ConstArray(_)
        | RExpr::ConstNull => true,
        RExpr::Array { elems, nested, .. } => !*nested && elems.iter().all(discard_safe),
        RExpr::ArrayFunc {
            func:
                ArrayFunc::Cardinality
                | ArrayFunc::Contains
                | ArrayFunc::ContainedBy
                | ArrayFunc::Overlaps,
            args,
            ..
        } => args.iter().all(discard_safe),
        RExpr::Not(inner, _) => discard_safe(inner),
        RExpr::Cast { inner, .. } => discard_safe(inner),
        RExpr::Neg { operand, .. } | RExpr::IsNull { operand, .. } => discard_safe(operand),
        RExpr::And(lhs, rhs, _) | RExpr::Or(lhs, rhs, _) => discard_safe(lhs) && discard_safe(rhs),
        RExpr::InList(operands) => operands.iter().all(discard_safe),
        RExpr::Arith { lhs, rhs, .. }
        | RExpr::Compare { lhs, rhs, .. }
        | RExpr::Distinct { lhs, rhs, .. }
        | RExpr::Like { lhs, rhs, .. } => discard_safe(lhs) && discard_safe(rhs),
        RExpr::Case { arms, els, .. } => {
            arms.iter().all(|(c, r)| discard_safe(c) && discard_safe(r)) && discard_safe(els)
        }
        RExpr::Coalesce { args, .. }
        | RExpr::GreatestLeast { args, .. }
        | RExpr::NullIf { args, .. } => args.iter().all(discard_safe),
        // A built-in call, unless its resolved overload is volatile in the catalog (entropy, the
        // per-call clock, the sequence functions); a host function, operator or registered cast,
        // unless its function is declared volatile. `now()` and the other statement-clock reads
        // are stable: the clock is resolved once per statement and survives a discarded attempt. A
        // non-volatile host kernel may be called on rows of an attempt that is then discarded:
        // wasted host work, as the batch prefetch already allows (extensibility.md §4.2.1).
        RExpr::ScalarFunc { volatile, args, .. } | RExpr::HostFunc { volatile, args, .. } => {
            !*volatile && args.iter().all(discard_safe)
        }
        RExpr::DateClock { .. } => true,
        RExpr::Extract { value, .. } => discard_safe(value),
        RExpr::DateConvert { inner, .. } => discard_safe(inner),
        RExpr::Casing { arg, .. } => discard_safe(arg),
        RExpr::AtTimeZone { zone, value, .. } => discard_safe(zone) && discard_safe(value),
        RExpr::DateTrunc {
            unit, value, zone, ..
        } => discard_safe(unit) && discard_safe(value) && zone.as_deref().is_none_or(discard_safe),
        // An uncorrelated `IN (subquery)`, folded to its value list before the lane runs — unless
        // the list is also a key's point source, whose bound is planned around the fold. (A literal
        // `IN` list resolves to comparisons.)
        RExpr::InValues { lhs, points, .. } => points.is_none() && discard_safe(lhs),
        // An uncorrelated subquery not yet run, as its folded form would be: a discarded attempt
        // forgets that it ran (`ATTEMPT_INITS`), which is safe only when running it left no effect.
        RExpr::InitPlan { slot, lhs } => {
            slot.attempt_safe
                && match slot.kind {
                    SubqueryKind::Scalar | SubqueryKind::Array | SubqueryKind::Exists => true,
                    SubqueryKind::In => {
                        slot.points.is_none() && lhs.as_deref().is_some_and(discard_safe)
                    }
                    SubqueryKind::Quantified { .. } => false,
                }
        }
        _ => false,
    }
}

/// Whether any of `plan`'s aggregates folds an expression rather than a bare column. Such a lane run
/// interleaves filter and operand evaluation where the row path filters every row first, so it is
/// always an attempt the row path replaces on any error (cost.md §6.1).
pub(crate) fn has_expression_operand(plan: &SelectPlan) -> bool {
    plan.agg_specs
        .iter()
        .any(|s| matches!(&s.operand, Some(e) if !matches!(e, RExpr::Column(_))))
}

/// Whether a lane run for `plan` evaluates an expression per survivor — an aggregate's expression
/// operand or an expression grouping key. Such a run interleaves that evaluation with the filter where
/// the row path filters every row first, so it is always an attempt the row path replaces on any
/// error (cost.md §6.1).
pub(crate) fn lane_evaluates_expressions(plan: &SelectPlan) -> bool {
    has_expression_operand(plan)
        || !plan.group_exprs.is_empty()
        || plan.agg_specs.iter().any(|s| s.filter.is_some())
}

thread_local! {
    /// Tooling: the columnar aggregate lane's attempts under a cost ceiling on this thread, and how
    /// many of them fell back to the row path (cost.md §6.1).
    pub static LANE_CEILING_ATTEMPTS: std::cell::Cell<(u64, u64)> = const { std::cell::Cell::new((0, 0)) };
    /// Tooling: turns the lane's attempt under a cost ceiling off on this thread, so a test can
    /// compare it against the row path alone.
    pub static LANE_CEILING_OFF: std::cell::Cell<bool> = const { std::cell::Cell::new(false) };
    /// The uncorrelated subqueries each open lane attempt ran, innermost attempt last (grammar.md
    /// §26, cost.md §6.1). A discarded attempt clears their results, so the row path that replaces it
    /// runs each one afresh at its own first use; an accepted one hands them to its enclosing attempt.
    pub(crate) static ATTEMPT_INITS: std::cell::RefCell<Vec<Vec<std::sync::Arc<InitPlan>>>> =
        const { std::cell::RefCell::new(Vec::new()) };
}

/// The bare-column ordinal an eligible aggregate reads (its operand `RExpr::Column(idx)`), or `None`
/// for `COUNT(*)` (which folds no value) and for an expression operand, which its reader
/// evaluates instead.
pub(crate) fn operand_col(spec: &AggSpec) -> Option<usize> {
    match &spec.operand {
        Some(RExpr::Column(i)) => Some(*i),
        _ => None,
    }
}

/// The survivor value source for the vectorized fold's row path (a `Vec<Row>` of full rows): `at(j,
/// col)` reads survivor `j`'s value in column `col`. (The file-backed lane folds during its tree walk
/// instead — `agg_columnar`.)
pub(crate) enum LaneSrc<'a> {
    Rows(&'a [Row]),
}

#[cfg(test)]
mod discard_safe_tests {
    use super::*;
    use crate::ast::Statement;

    /// The lane's safe-to-discard check reads the catalog volatility of the resolved overload
    /// (builtin-registration.md §3.3 item 4): every built-in function the catalog marks volatile
    /// resolves to a call that is neither safe to discard nor a plan-time constant, and a stable or
    /// immutable one is both. `gen_random_uuid` is `uuidv4`'s other name.
    #[test]
    fn discard_safe_reads_catalog_volatility() {
        let mut db = Engine::new();
        for sql in [
            "CREATE TABLE t (id i32 PRIMARY KEY, s text)",
            "CREATE SEQUENCE seq",
        ] {
            crate::execute(&mut db, sql).unwrap_or_else(|e| panic!("{sql}: {e}"));
        }
        let operand = |call: &str| -> RExpr {
            let sql = format!("SELECT id FROM t WHERE {call} IS NOT NULL");
            let Statement::Select(select) = db.parse(&sql).unwrap() else {
                panic!("{sql} did not parse as SELECT");
            };
            let filter = db
                .plan_select(&select, None, &[], &mut ParamTypes::default())
                .unwrap()
                .filter
                .into_where()
                .expect("a filter");
            match filter {
                RExpr::IsNull { operand, .. } => *operand,
                _ => panic!("{sql}: the filter is not an IS NOT NULL test"),
            }
        };
        let calls = [
            ("uuidv4", "uuidv4()"),
            ("gen_random_uuid", "gen_random_uuid()"),
            ("uuidv7", "uuidv7()"),
            ("clock_timestamp", "clock_timestamp()"),
            ("nextval", "nextval('seq')"),
            ("currval", "currval('seq')"),
            ("setval", "setval('seq', 5)"),
            ("lastval", "lastval()"),
        ];
        let volatile: BTreeSet<&str> = crate::reserved_tier::builtin_tier()
            .operators
            .iter()
            .filter(|d| d.volatility == "volatile")
            .map(|d| d.name)
            .collect();
        for name in volatile {
            let Some((_, call)) = calls.iter().find(|(n, _)| *n == name) else {
                panic!("catalog-volatile {name} has no call in this test");
            };
            let e = operand(call);
            assert!(
                matches!(e, RExpr::ScalarFunc { volatile: true, .. })
                    && !discard_safe(&e)
                    && !rexpr_is_constant(&e),
                "{name}: want a volatile call, unsafe to discard, not constant"
            );
        }
        for call in ["now()", "abs(id)", "length(s)"] {
            let e = operand(call);
            assert!(
                !matches!(e, RExpr::ScalarFunc { volatile: true, .. }) && discard_safe(&e),
                "{call}: want safe"
            );
        }
    }
}

#[cfg(test)]
mod candidate_inventory_tests {
    use super::*;
    use crate::ast::Statement;

    // EXPLAIN exposes only the winner. Compare every trial with independent
    // estimation, including scan units, logical rows and streaming caps.
    #[test]
    fn pipeline_estimates_match_fresh_scans() {
        let mut db = Engine::new();
        for sql in [
            "CREATE TABLE t (id bigint PRIMARY KEY, k bigint, v bigint)",
            "INSERT INTO t SELECT g, g % 4, g % 20 FROM generate_series(1, 500) AS g",
            "CREATE INDEX by_k ON t (k, id)",
            "CREATE INDEX by_v ON t (v) WHERE k > 0",
            "ANALYZE t",
        ] {
            crate::execute(&mut db, sql).unwrap();
        }
        let base = "SELECT id FROM t WHERE k=1 AND v>2 AND id>=20 AND id<430";
        let ordered = format!("{base} ORDER BY id DESC LIMIT 3 OFFSET 2");
        for (sql, reverse_pk) in [
            (base, false),
            (ordered.as_str(), true),
            ("SELECT max(v), count(v) FROM t WHERE k=1", false),
            ("SELECT sum(id), count(*) FROM t WHERE k=1", false),
            ("SELECT count(*) FROM t WHERE k=1", false),
        ] {
            let Statement::Select(select) = db.parse(sql).unwrap() else {
                unreachable!()
            };
            let mut plan = db
                .plan_select(&select, None, &[], &mut ParamTypes::default())
                .unwrap();
            let rel = db.estimate_plan_rel_scope(&plan.rels[0]).unwrap();
            let paths = inventory_single_relation_candidates(plan.filter.access(), &rel, &db);
            let inventory = estimate_scan_inventory(&paths, &rel, &db, !reverse_pk && !plan.is_agg);
            if !plan.is_agg {
                assert_eq!(paths.len(), 4);
            }
            assert!(inventory.filter.is_some());
            for (candidate, scan) in paths.iter().zip(&inventory.paths) {
                let reverse = reverse_pk
                    && matches!(candidate.scan_order, ScanOrderCapability::StorageKey { .. });
                plan.phys.rel_bounds[0] = candidate.bound.clone();
                if plan.is_agg && candidate.identity.index_name == "by_k" {
                    let bound = exact_aggregate_bound(&plan, &rel, "by_k", &db).unwrap();
                    plan.phys.rel_bounds[0] = Some(ScanBound::Index(bound));
                }
                plan.phys.pk_ordered = reverse;
                plan.phys.pk_reverse = reverse;
                plan.phys.index_order = None;
                plan.phys.top_k = None;
                assert_eq!(
                    db.estimate_select_plan_with_scan(
                        &plan,
                        None,
                        Some((scan, inventory.population)),
                        inventory.filter.as_ref(),
                    ),
                    db.estimate_select_plan(&plan, None),
                    "{sql} {}",
                    candidate.identity,
                );
            }
        }
    }

    /// Inventory is an internal planner invariant the SQL corpus cannot render: EXPLAIN shows only
    /// the selected path. Mirrors the Go/TS white-box case with two eligible indexes of every kind.
    #[test]
    fn scan_candidate_inventory_is_complete_canonical_and_legacy_neutral() {
        let mut db = Engine::new();
        for sql in [
            "CREATE TABLE inventory (id i32 PRIMARY KEY, a i32, b i32, tags i32[], span i32range)",
            "CREATE INDEX z_btree ON inventory (b)",
            "CREATE INDEX a_btree ON inventory (a)",
            "CREATE INDEX z_gin ON inventory USING gin (tags)",
            "CREATE INDEX a_gin ON inventory USING gin (tags)",
            "CREATE INDEX z_gist ON inventory USING gist (span)",
            "CREATE INDEX a_gist ON inventory USING gist (span)",
            "INSERT INTO inventory VALUES (1, 1, 1, '{1}', '[1,3)')",
            "INSERT INTO inventory VALUES (2, 2, 2, '{1,2}', '[2,4)')",
            "INSERT INTO inventory VALUES (3, 3, 3, '{3}', '[5,8)')",
            "INSERT INTO inventory VALUES (4, 4, 4, '{4}', '[9,12)')",
        ] {
            crate::execute(&mut db, sql).unwrap_or_else(|e| panic!("{sql}: {e}"));
        }

        let filter = planned_inventory_filter(
            &db,
            "SELECT id FROM inventory WHERE \
             (id = 1 OR id = 2) AND id >= 0 AND \
             (a = 1 OR a = 2) AND a >= 0 AND \
             (b = 1 OR b = 2) AND b >= 0 AND \
             tags @> ARRAY[1] AND span && i32range(1, 3)",
        );
        let mut table = db.table("inventory").expect("inventory table").clone();
        // Deliberately scramble the catalog slice: canonical identity, never container iteration,
        // determines inventory order.
        table.indexes.reverse();
        let rel = ScopeRel {
            label: "inventory".to_string(),
            table: &table,
            offset: 0,
            qualifier_only: false,
            view: None,
            base: false,
            cte: None,
            db: None,
            layer: None,
            presence: RowPresence::Always,
            row_names: None,
            join_hidden: None,
        };
        let candidates = inventory_scan_candidates(Some(&filter), &rel, &db);
        let got: Vec<String> = candidates
            .iter()
            .map(|candidate| candidate.identity.to_string())
            .collect();
        let want = vec![
            "pk",
            "btree:a_btree",
            "btree:z_btree",
            "gist:a_gist",
            "gist:z_gist",
            "gin:a_gin",
            "gin:z_gin",
            "pk_interval",
            "index_interval:a_btree",
            "index_interval:z_btree",
            "full",
        ];
        assert_eq!(got, want);
        let estimates = estimate_scan_candidates(&candidates, &rel, &db, true);
        assert_eq!(estimates.len(), candidates.len());
        let logical_rows = estimates[0].rows;
        for (candidate, estimate) in candidates.iter().zip(&estimates) {
            assert_eq!(
                estimate.rows, logical_rows,
                "{} logical rows",
                candidate.identity
            );
            assert!(estimate.cost >= 0);
        }
        for (sql, expected_rows, empty_candidate) in [
            (
                "SELECT id FROM inventory WHERE a IN (1, 1, 1, 1, 1)",
                1,
                None,
            ),
            (
                "SELECT id FROM inventory WHERE a = NULL",
                0,
                Some("btree:a_btree"),
            ),
            (
                "SELECT id FROM inventory WHERE a = 1 AND a = 2",
                0,
                Some("btree:a_btree"),
            ),
            (
                "SELECT id FROM inventory WHERE a > 3 AND a < 2",
                0,
                Some("btree:a_btree"),
            ),
        ] {
            let filter = planned_inventory_filter(&db, sql);
            let shape_candidates = inventory_scan_candidates(Some(&filter), &rel, &db);
            for (candidate, estimate) in shape_candidates.iter().zip(estimate_scan_candidates(
                &shape_candidates,
                &rel,
                &db,
                true,
            )) {
                assert_eq!(
                    estimate.rows, expected_rows,
                    "{sql} {} logical rows",
                    candidate.identity
                );
                if empty_candidate == Some(candidate.identity.to_string().as_str()) {
                    assert_eq!(estimate.cost, 0, "{sql} {empty_candidate:?} empty access");
                }
            }
        }
        let full_candidates = inventory_scan_candidates(None, &rel, &db);
        let full_estimate = estimate_scan_candidates(&full_candidates, &rel, &db, true);
        let full_actual = crate::execute(&mut db, "SELECT id FROM inventory").unwrap();
        assert_eq!(full_estimate[0].cost, full_actual.cost());
        for candidate in &candidates {
            assert!(std::ptr::eq(candidate.residual.unwrap(), &filter));
            assert_eq!(
                candidate.bound.is_none(),
                candidate.identity.kind == ScanCandidateKind::Full,
                "{} bound shape",
                candidate.identity
            );
            match candidate.identity.kind {
                ScanCandidateKind::Btree | ScanCandidateKind::IndexInterval => {
                    assert!(matches!(
                        &candidate.scan_order,
                        ScanOrderCapability::IndexKey { index_name, reversible: false }
                            if index_name == &candidate.identity.index_name
                    ));
                }
                _ => assert!(matches!(
                    candidate.scan_order,
                    ScanOrderCapability::StorageKey { reversible: true }
                )),
            }
        }
        // The direct >= conjuncts clip their OR unions. Preserve the pre-P3 exception where the
        // clipped PK set replaces the broader contiguous PK bound.
        assert!(matches!(
            select_legacy_scan_candidate(candidates),
            Some(ScanBound::PkSet(_))
        ));

        let index_clip_filter = planned_inventory_filter(
            &db,
            "SELECT id FROM inventory WHERE \
			 (a = 1 OR a = 2) AND a >= 0 AND \
			 (b = 1 OR b = 2) AND b >= 0",
        );
        let selected = select_legacy_scan_candidate(inventory_scan_candidates(
            Some(&index_clip_filter),
            &rel,
            &db,
        ));
        assert!(matches!(
            selected,
            Some(ScanBound::IndexSet(set)) if set.name_key == "a_btree"
        ));

        let opclass_filter = planned_inventory_filter(
            &db,
            "SELECT id FROM inventory WHERE tags @> ARRAY[1] AND span && i32range(1, 3)",
        );
        let selected = select_legacy_scan_candidate(inventory_scan_candidates(
            Some(&opclass_filter),
            &rel,
            &db,
        ));
        assert!(matches!(selected, Some(ScanBound::Gist(g)) if g.name_key == "a_gist"));
    }

    fn planned_inventory_filter(db: &Engine, sql: &str) -> RExpr {
        let Statement::Select(select) = db.parse(sql).unwrap() else {
            panic!("inventory query did not parse as SELECT");
        };
        db.plan_select(&select, None, &[], &mut ParamTypes::default())
            .unwrap()
            .filter
            .into_where()
            .expect("inventory query filter")
    }
}

#[cfg(test)]
mod key_slot_ordered_vector_tests {
    use super::*;

    #[test]
    fn covered_integer_matches_the_full_decoder_at_every_prefix_split() {
        use crate::encoding::encode_int;
        use ScalarType::{Int16, Int32, Int64};
        let desc = KeyOrder {
            desc: true,
            nulls_first: true,
        };
        let cover = IntegerCover(vec![
            (0, Int16, Some(desc)),
            (1, Int32, Some(KeyOrder::ASC)),
            (2, Int64, Some(desc)),
            (3, Int16, None),
            (4, Int64, None),
        ]);
        for nullable in [None, Some(-711)] {
            for wide in [None, Some(i64::MIN), Some(i64::MAX)] {
                let mut entry = Vec::new();
                desc.push_present(&mut entry, &encode_int(Int16, -100));
                KeyOrder::ASC.push_slot(
                    &mut entry,
                    nullable.map(|x| encode_int(Int32, x)).as_deref(),
                );
                desc.push_slot(&mut entry, wide.map(|x| encode_int(Int64, x)).as_deref());
                entry.extend(encode_int(Int16, 42));
                entry.extend(encode_int(Int64, -(1 << 53) - 17));
                let mut row = Row::new();
                cover.decode(&entry, &[true; 5], &mut row).unwrap();
                for (col, expected) in row.iter().enumerate() {
                    let op = cover.operand(col, 1);
                    for split in 0..=entry.len() {
                        let v = op.read(entry.split_at(split)).unwrap();
                        assert_eq!(&v.map_or(Value::Null, Value::Int), expected);
                    }
                    assert!(op.read((&[], &entry[..entry.len() - 1])).is_err());
                }
                entry[3] = 42; // Invalid tag after the fixed target.
                assert!(cover.operand(0, 1).read(entry.split_at(4)).is_err());
            }
        }
    }

    fn unhex(s: &str) -> Vec<u8> {
        (0..s.len())
            .step_by(2)
            .map(|i| u8::from_str_radix(&s[i..i + 2], 16).unwrap())
            .collect()
    }

    /// The unified key-slot skipper over every ordered slot in spec/encoding/ordered.toml
    /// (indexes.md §5.1/§11, encoding.md §2.16): for each scalar group's four orders, the skip
    /// recognizes the order's NULL tag and steps over the (DESC: inverted) body exactly, with
    /// trailing bytes after the slot — the storage-key suffix a real entry carries. Byte-level
    /// skipping is out of the corpus's reach (CLAUDE.md §10).
    #[test]
    fn slot_len_skips_every_ordered_vector() {
        let path = std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../spec/encoding/ordered.toml");
        let v: toml::Value = toml::from_str(&std::fs::read_to_string(path).unwrap()).unwrap();
        let orders = [
            ("asc_nulls_last", KeyOrder::ASC),
            (
                "asc_nulls_first",
                KeyOrder {
                    desc: false,
                    nulls_first: true,
                },
            ),
            (
                "desc_nulls_first",
                KeyOrder {
                    desc: true,
                    nulls_first: true,
                },
            ),
            (
                "desc_nulls_last",
                KeyOrder {
                    desc: true,
                    nulls_first: false,
                },
            ),
        ];
        let mut checked = 0;
        for group in v["group"].as_array().unwrap() {
            let name = group["type"].as_str().unwrap();
            let slot = if name.starts_with("collated text") {
                KeySlot::asc(KeySlotKind::Collated)
            } else if name.contains("range") || name.contains("[]") || name.contains('(') {
                continue; // a container group: its slot is not skippable by KeySlot (§5.1)
            } else if let Some(e) = crate::host_type::scalarless_builtin_named(name) {
                // A built-in with no scalar member (builtin-registration.md §3.6 item 5): its
                // class's key slot, through the class carrier.
                match e.layout.bytes_width() {
                    Some(w) => KeySlot::asc(KeySlotKind::Fixed(w)),
                    None => KeySlot::for_scalar(e.layout.carrier(), false).unwrap(),
                }
            } else {
                KeySlot::for_scalar(ScalarType::from_name(name).unwrap(), false).unwrap()
            };
            for case in group["cases"].as_array().unwrap() {
                for (field, order) in orders {
                    let mut bytes = unhex(case[field].as_str().unwrap());
                    let n = bytes.len();
                    bytes.extend_from_slice(&[0x00, 0x01, 0xFE, 0xFF]);
                    assert_eq!(
                        slot.clone().with_order(order).slot_len(&bytes, 0),
                        Some(n),
                        "{name} {field} {case:?}"
                    );
                    checked += 1;
                }
            }
        }
        assert!(checked > 200, "only {checked} slots checked");
    }
}

/// The value list of an uncorrelated `IN` or `= ANY` subquery that has already run (a key-bound
/// source, grammar.md §26), else `None`. An estimate reads it as it read the folded list: an
/// `= ANY` is the same equality disjunction as an `IN`.
pub(crate) fn init_in_list(slot: &InitPlan) -> Option<Vec<Value>> {
    let any_eq = matches!(
        slot.kind,
        SubqueryKind::Quantified {
            op: CmpOp::Eq,
            all: false,
            ..
        }
    );
    match slot.result.borrow().as_deref() {
        Some(InitResult::List(list)) if matches!(slot.kind, SubqueryKind::In) => Some(list.clone()),
        Some(InitResult::Array(Value::Array(arr))) if any_eq => Some(arr.elements.clone()),
        _ => None,
    }
}
