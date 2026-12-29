//! The per-file type directory (format v74; spec/fileformat/format.md *Type directory entry* and
//! *Type reference*; spec/design/layout-classes.md §13.8), mirroring the Go core's
//! `type_directory.go`. Catalog group 10 holds one entry per scalar type the catalog's references
//! name, preloaded or registered, keyed by the type's name; a reference is
//! `26 ‖ u16 index ‖ i32 typmod`, the index the entry's rank in name order. The directory is a
//! function of the catalog: the encoder collects it from the references (a first pass of the entry
//! encoders whose bytes are dropped), and the loader resolves it against the registry once per open.
use super::*;
use crate::host_type::{
    HOST_FLAG_DEC_PACK, HOST_FLAG_GIST, HOST_KIND_CLASS, HOST_KIND_CUSTOM_KEY, HOST_KIND_MASK,
    HOST_KIND_NOT_COMPARABLE, HostEntry, HostIdent, HostLayout, HostTypeEntry, HostTypeRef,
    HostTypeRegistry, SigType,
};
use crate::layout_gen::LayoutClass;
use std::cell::RefCell;
use std::collections::{BTreeMap, BTreeSet};

/// The type reference code of a scalar type: `u16` directory index ‖ `i32` typmod (format.md *Type
/// reference*).
pub(crate) const TYPE_REF_SCALAR: u8 = 26;

/// The version every preloaded type records (layout-classes.md §13.8 item 3).
pub(crate) const PRELOADED_TYPE_VERSION: u32 = 1;

/// A directory entry's flags bit 5: class-rule pairs follow (§13.8 item 6).
const TYPE_DIR_FLAG_PAIRS: u8 = 0x20;

// ---- typmod packings of the preloaded types (§13.8 item 5) --------------------------------------

/// A preloaded type's typmod packing into a reference's `i32` and back (format.md *Type reference*).
/// `pack` gives −1 for a declaration with no typmod; `unpack` is `None` for a value that is not one
/// the type packs (`XX001`), never asked about −1.
#[derive(Clone, Copy)]
pub(crate) struct TypmodPacking {
    pub(crate) pack: fn(TypmodParts) -> i32,
    pub(crate) unpack: fn(i32) -> Option<TypmodParts>,
}

/// `text`'s, `varchar`'s and `bpchar`'s: the length `n`, `1 … 10485760`.
pub(crate) const LENGTH_TYPMOD: TypmodPacking = TypmodPacking {
    pack: |(_, n, _)| n.map_or(-1, |n| n as i32),
    unpack: |v| {
        (v >= 1 && v as u32 <= crate::executor::MAX_VARCHAR_LEN).then_some((
            None,
            Some(v as u32),
            None,
        ))
    },
};

/// `decimal`'s: `p << 16 | (s & 0xFFFF)`, `s` as an `i16`; `p` `1 … 1000`, `s` `−1000 … 1000`.
pub(crate) const DECIMAL_TYPMOD: TypmodPacking = TypmodPacking {
    pack: |(d, _, _)| {
        d.map_or(-1, |d| {
            ((u32::from(d.precision) << 16) | u32::from(d.scale as u16)) as i32
        })
    },
    unpack: |v| {
        let max = crate::decimal::MAX_PRECISION as i32;
        let p = i32::from((v as u32 >> 16) as u16);
        let s = i32::from(v as u32 as u16 as i16);
        (v >= 0 && (1..=max).contains(&p) && (-max..=max).contains(&s)).then_some((
            Some(DecimalTypmod {
                precision: p as u16,
                scale: s as i16,
            }),
            None,
            None,
        ))
    },
};

/// `timestamp`'s, `timestamptz`'s and `time`'s: the fractional-second precision, `0 … 6`.
pub(crate) const PRECISION_TYPMOD: TypmodPacking = TypmodPacking {
    pack: |(_, _, t)| t.and_then(|t| t.precision).map_or(-1, i32::from),
    unpack: |v| {
        (0..=i32::from(crate::timestamp::MAX_TIMESTAMP_PRECISION))
            .contains(&v)
            .then_some((
                None,
                None,
                Some(TemporalTypmod {
                    fields: 0,
                    precision: Some(v as u8),
                }),
            ))
    },
};

/// The low half of `interval`'s typmod when it has no precision.
const INTERVAL_NO_PRECISION: u32 = 0xFFFF;

/// `interval`'s: `fields << 16 | precision`, the fields its datetime_units.toml qualifier code (0 for
/// none) and `0xFFFF` for no precision; neither is −1. A precision only with no qualifier or one
/// whose least field is `second`.
pub(crate) const INTERVAL_TYPMOD: TypmodPacking = TypmodPacking {
    pack: |(_, _, t)| {
        let Some(t) = t else { return -1 };
        let prec = t.precision.map_or(INTERVAL_NO_PRECISION, u32::from);
        if t.fields == 0 && prec == INTERVAL_NO_PRECISION {
            return -1;
        }
        ((u32::from(t.fields) << 16) | prec) as i32
    },
    unpack: |v| {
        if v < 0 {
            return None;
        }
        let (fields, prec) = (v as u32 >> 16, v as u32 & 0xFFFF);
        if fields > 0xFF
            || (prec != INTERVAL_NO_PRECISION
                && prec > u32::from(crate::timestamp::MAX_TIMESTAMP_PRECISION))
            || (fields == 0 && prec == INTERVAL_NO_PRECISION)
        {
            return None;
        }
        if fields != 0 {
            let q = crate::interval::qualifier(fields as u8)?;
            if prec != INTERVAL_NO_PRECISION && q.least != "second" {
                return None;
            }
        }
        Some((
            None,
            None,
            Some(TemporalTypmod {
                fields: fields as u8,
                precision: (prec != INTERVAL_NO_PRECISION).then_some(prec as u8),
            }),
        ))
    },
};

impl HostTypeEntry {
    /// The reference typmod of a preloaded type's use declared with `tm`: −1 for a type that takes
    /// none.
    pub(crate) fn typmod_of(&self, tm: TypmodParts) -> i32 {
        self.packing.map_or(-1, |p| (p.pack)(tm))
    }

    /// The typmod parts a reference's typmod `v` (≥ 0) unpacks to, or `None` when the type packs no
    /// such value.
    pub(crate) fn unpack_typmod(&self, v: i32) -> Option<TypmodParts> {
        self.packing.and_then(|p| (p.unpack)(v))
    }
}

// ---- identities -----------------------------------------------------------------------------------

/// The identity a directory entry records: everything but its pairs.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct DirIdent {
    pub(crate) name: String,
    pub(crate) component_id: String,
    pub(crate) version: u32,
    pub(crate) code: u8,
    /// `bytes(n)`'s `n`; 0 for every other class.
    pub(crate) width: u8,
    /// Bits 0–4 the kind (host-types.md §2.3), bit 6 the type's own GiST opclass.
    pub(crate) flags: u8,
}

/// One class-rule pair: a typmod the file's references use whose class is not the entry's
/// (layout-classes.md §13.8 item 6).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct DirPair {
    typmod: i32,
    code: u8,
    width: u8,
}

/// A class's recorded width: `n` for `bytes(n)`, 0 for any other class.
fn dir_width(code: u8, width: u8) -> u8 {
    if crate::layout::class_of_code(code) == Some(LayoutClass::Bytes) {
        width
    } else {
        0
    }
}

/// A preloaded type's directory identity: the reserved empty component id, version 1, its class and
/// its scalars.toml rules as flags (§13.8 item 3).
fn preloaded_ident(e: &HostTypeEntry) -> DirIdent {
    DirIdent {
        name: e.name.clone(),
        component_id: String::new(),
        version: PRELOADED_TYPE_VERSION,
        code: e.layout.code,
        width: dir_width(e.layout.code, e.layout.width),
        flags: e.dir_flags,
    }
}

/// An entry's directory identity (a registered type, a placeholder, or a preloaded type): its name,
/// component, version, registered class, kind and GiST flag.
fn entry_ident(e: &HostTypeEntry) -> DirIdent {
    if e.preloaded() {
        return preloaded_ident(e);
    }
    let flags = e.recorded_layout().dir_flags();
    DirIdent {
        name: e.name.clone(),
        component_id: e.component_id.clone(),
        version: e.version,
        code: e.layout.code,
        width: dir_width(e.layout.code, e.layout.width),
        flags,
    }
}

/// A persisted signature's host identity's directory identity.
fn host_ident_dir(h: &HostIdent) -> DirIdent {
    let flags = h.layout.dir_flags();
    DirIdent {
        name: h.name.clone(),
        component_id: h.component_id.clone(),
        version: h.version,
        code: h.layout.code,
        width: dir_width(h.layout.code, h.layout.width),
        flags,
    }
}

/// The layout a message names for a recorded class, width and flags (the kind, the GiST flag and
/// bit 7).
fn layout_name(code: u8, width: u8, flags: u8) -> String {
    HostLayout::of_dir(code, width, flags).name()
}

// ---- encoding -------------------------------------------------------------------------------------

/// What a collecting writer gathers: each type its references name, with the pairs its typmods
/// record, and the first conflict.
#[derive(Default)]
pub(crate) struct DirCollector {
    uses: BTreeMap<String, DirUse>,
    err: Option<EngineError>,
}

/// One type a collecting writer met: its identity and its class-rule pairs by typmod.
struct DirUse {
    ident: DirIdent,
    pairs: BTreeMap<i32, DirPair>,
}

/// The directory index a writer writes references by: each type's name to its rank.
#[derive(Clone, Debug, Default)]
pub(crate) struct TypeDirIndex {
    index: HashMap<String, u16>,
}

impl TypeDirIndex {
    /// The index of a directory whose entries (in key order) are given: each name's rank.
    pub(crate) fn of_entries(entries: &[CatEntry]) -> TypeDirIndex {
        let mut index = HashMap::with_capacity(entries.len());
        for (i, e) in entries.iter().enumerate() {
            if let Ok((_, name, _)) = catalog_tree::cat_split_key(&e.key) {
                index.insert(name, i as u16);
            }
        }
        TypeDirIndex { index }
    }
}

/// The writer of the catalog's type references: a collecting one records each reference's type and
/// the typmods it uses and writes index 0; an indexing one writes each reference's directory index.
#[derive(Clone, Copy)]
pub(crate) enum DirWriter<'a> {
    Collect(&'a RefCell<DirCollector>),
    Index(&'a TypeDirIndex),
}

impl DirWriter<'_> {
    /// Append one scalar type reference: `26 ‖ u16 index ‖ i32 typmod`. `ident` builds the type's
    /// identity (asked only while collecting); `use_code` and `use_width` are the class this use
    /// stores in (a class rule's at a typmod, layout-classes.md §13.7 7i).
    fn reference(
        self,
        out: &mut Vec<u8>,
        name: &str,
        ident: impl FnOnce() -> DirIdent,
        tm: i32,
        use_code: u8,
        use_width: u8,
    ) {
        out.push(TYPE_REF_SCALAR);
        match self {
            DirWriter::Index(ix) => {
                let i = *ix.index.get(name).unwrap_or_else(|| {
                    panic!("a type reference the directory did not collect: {name}")
                });
                out.extend_from_slice(&i.to_be_bytes());
            }
            DirWriter::Collect(c) => {
                let id = ident();
                let mut c = c.borrow_mut();
                let c = &mut *c;
                let u = c.uses.entry(name.to_string()).or_insert_with(|| DirUse {
                    ident: id.clone(),
                    pairs: BTreeMap::new(),
                });
                if u.ident != id && c.err.is_none() {
                    // One file records one identity per name (layout-classes.md §13.8 item 2): a
                    // statement that adds a use of a registered type while the file holds an
                    // unavailable one of that name fails.
                    c.err = Some(EngineError::new(
                        SqlState::CollationVersionMismatch,
                        format!(
                            "type \"{name}\" is not available: the database records another component, version or layout for it"
                        ),
                    ));
                }
                let use_width = dir_width(use_code, use_width);
                if tm >= 0 && (use_code != u.ident.code || use_width != u.ident.width) {
                    let p = DirPair {
                        typmod: tm,
                        code: use_code,
                        width: use_width,
                    };
                    if let Some(prev) = u.pairs.insert(tm, p)
                        && prev != p
                        && c.err.is_none()
                    {
                        c.err = Some(EngineError::new(
                            SqlState::CollationVersionMismatch,
                            format!(
                                "type \"{name}\" is not available: the database records two classes for one type modifier"
                            ),
                        ));
                    }
                }
                out.extend_from_slice(&0u16.to_be_bytes());
            }
        }
        out.extend_from_slice(&tm.to_be_bytes());
    }

    /// Append the reference of scalar type `ty` (an inline preloaded type, a body-held preloaded
    /// type, or a host type) declared with typmod `tm` (a host type's typmod is its reference's).
    pub(crate) fn type_ref(self, out: &mut Vec<u8>, ty: &Type, tm: TypmodParts) {
        match ty {
            Type::Scalar(s) => {
                let e = crate::host_type::preloaded_of_scalar(*s)
                    .expect("every built-in scalar is a preloaded type");
                self.reference(
                    out,
                    &e.name,
                    || preloaded_ident(e),
                    e.typmod_of(tm),
                    e.layout.code,
                    e.layout.width,
                );
            }
            Type::Host(h) => self.host_ref(out, h, tm),
            _ => unreachable!("a type reference to a non-scalar type"),
        }
    }

    /// Append a host type reference (a preloaded body-held type, a registered type or a placeholder).
    /// A preloaded type with no scalar member writes its declared typmod `tm` packed as a scalar's
    /// (`time(p)`); a registered type its reference's.
    fn host_ref(self, out: &mut Vec<u8>, h: &HostTypeRef, tm: TypmodParts) {
        if let Some(e) = h.entry.as_ref().filter(|e| e.preloaded()) {
            self.reference(
                out,
                &e.name,
                || preloaded_ident(e),
                e.typmod_of(tm),
                e.layout.code,
                e.layout.width,
            );
            return;
        }
        let ident = || match &h.entry {
            Some(e) => entry_ident(e),
            None => {
                let flags = h.layout.dir_flags();
                DirIdent {
                    name: h.name.clone(),
                    component_id: h.component_id.clone(),
                    version: h.version,
                    code: h.layout.code,
                    width: dir_width(h.layout.code, h.layout.width),
                    flags,
                }
            }
        };
        self.reference(
            out,
            &h.name,
            ident,
            h.typmod.unwrap_or(-1),
            h.layout.code,
            h.layout.width,
        );
    }

    /// Append a persisted function signature's type: a reference with no typmod.
    pub(crate) fn sig_ref(self, out: &mut Vec<u8>, t: &SigType) {
        match t {
            SigType::Scalar(s) => self.type_ref(out, &Type::Scalar(*s), (None, None, None)),
            // A scalarless built-in's signature is its preloaded entry (builtin-registration.md
            // §3.6 item 5), referenced as its column type is.
            SigType::Host(_) if t.scalarless_builtin().is_some() => {
                let e = t.scalarless_builtin().expect("a scalarless built-in");
                self.host_ref(
                    out,
                    &crate::host_type::HostTypeRef::of_entry(e),
                    (None, None, None),
                );
            }
            SigType::Host(h) => self.reference(
                out,
                &h.name,
                || host_ident_dir(h),
                -1,
                h.layout.code,
                h.layout.width,
            ),
        }
    }
}

impl DirCollector {
    /// The index of the directory the collector met, and the directory's entries in key order. A
    /// directory past 65535 types is `0A000`.
    pub(crate) fn build(self) -> Result<(TypeDirIndex, Vec<CatEntry>)> {
        if let Some(e) = self.err {
            return Err(e);
        }
        if self.uses.len() > 0xFFFF {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                "a database may reference at most 65535 scalar types",
            ));
        }
        let mut index = HashMap::with_capacity(self.uses.len());
        let mut entries = Vec::with_capacity(self.uses.len());
        // The group's key order is the names' byte order (name_key preserves it), a String's order.
        for (i, (name, u)) in self.uses.into_iter().enumerate() {
            let pairs: Vec<DirPair> = u.pairs.into_values().collect();
            entries.push(CatEntry {
                key: catalog_tree::cat_key(catalog_tree::CAT_GROUP_TYPE_DIR, &name),
                body: Some(type_dir_entry_body(&u.ident, &pairs)),
            });
            index.insert(name, i as u16);
        }
        Ok((TypeDirIndex { index }, entries))
    }
}

/// Append `u8 class ‖ u8 n` (`n` for class bytes only).
fn push_dir_class(out: &mut Vec<u8>, code: u8, width: u8) {
    out.push(code);
    if crate::layout::class_of_code(code) == Some(LayoutClass::Bytes) {
        out.push(width);
    }
}

/// A directory entry's body (format.md *Type directory entry*): `u16 component_len ‖ component_id ‖
/// u32 version ‖ u8 class ‖ u8 n (bytes only) ‖ u8 flags ‖ (bit 5) u16 pair_count ‖ per pair i32
/// typmod ‖ u8 class ‖ u8 n (bytes only)`.
fn type_dir_entry_body(id: &DirIdent, pairs: &[DirPair]) -> Vec<u8> {
    let mut out = Vec::new();
    push_string(&mut out, &id.component_id);
    out.extend_from_slice(&id.version.to_be_bytes());
    push_dir_class(&mut out, id.code, id.width);
    let mut flags = id.flags;
    if !pairs.is_empty() {
        flags |= TYPE_DIR_FLAG_PAIRS;
    }
    out.push(flags);
    if pairs.is_empty() {
        return out;
    }
    out.extend_from_slice(&(pairs.len() as u16).to_be_bytes());
    for p in pairs {
        out.extend_from_slice(&p.typmod.to_be_bytes());
        push_dir_class(&mut out, p.code, p.width);
    }
    out
}

impl Snapshot {
    /// The type directory of the snapshot's catalog: every scalar type its table definitions,
    /// composite types and domains reference. Its index and its entries in key order.
    pub(crate) fn type_directory(&self) -> Result<(TypeDirIndex, Vec<CatEntry>)> {
        let c = RefCell::new(DirCollector::default());
        let w = DirWriter::Collect(&c);
        for ct in self.composite_types_sorted() {
            composite_type_entry_bytes(ct, w);
        }
        for d in self.domains_sorted() {
            domain_entry_body(d, w);
        }
        for t in self.tables_sorted() {
            table_entry_bytes(t, w);
        }
        c.into_inner().build()
    }
}

// ---- loading --------------------------------------------------------------------------------------

/// One loaded directory entry, resolved against the handle's registry.
struct DirSlot {
    ident: DirIdent,
    pairs: Vec<DirPair>,
    /// The resolved type: the preloaded entry, the registered entry, or an unavailable placeholder.
    entry: HostEntry,
    preloaded: bool,
    /// The registered entry the identity and pairs matched, still subject to the checks the
    /// references decide ([`TypeDirLoad::finish`]); `None` otherwise.
    registered: Option<HostEntry>,
    /// The typmods the file's references use with the type.
    typmods: BTreeSet<i32>,
    /// Whether any reference names the entry.
    used: bool,
}

/// A file's directory as the loader resolves it.
pub(crate) struct TypeDirLoad {
    slots: Vec<DirSlot>,
    /// Each host-typed slot's final entry by name, once [`TypeDirLoad::finish`] has run.
    bound: HashMap<String, HostEntry>,
}

/// Read `u8 class ‖ u8 n` (bytes only); a class code no class has, or `bytes(0)`, is `XX001`.
fn read_dir_class(buf: &[u8], pos: &mut usize) -> Result<(u8, u8)> {
    let code = read_u8(buf, pos)?;
    let Some(class) = crate::layout::class_of_code(code) else {
        return Err(corrupt(
            "a type directory entry names an unknown layout class",
        ));
    };
    let mut width = 0;
    if class == LayoutClass::Bytes {
        width = read_u8(buf, pos)?;
        if width == 0 {
            return Err(corrupt("a type directory entry names bytes(0)"));
        }
    }
    Ok((code, width))
}

/// Whether the class of `code` is an integer class.
fn class_integer(code: u8) -> bool {
    crate::layout::class_of_code(code).is_some_and(|c| crate::layout::class_info(c).integer)
}

/// Whether two classes hold one value form: both integer classes, or both bytes classes
/// (`bytes(n)`, `varbytes`) — the classes a class rule may name (layout-classes.md §13.7 7i item 2).
fn same_lane(a: u8, b: u8) -> bool {
    let bytes = |c: u8| {
        matches!(
            crate::layout::class_of_code(c),
            Some(LayoutClass::Bytes | LayoutClass::Varbytes)
        )
    };
    if class_integer(a) {
        return class_integer(b);
    }
    bytes(a) && bytes(b)
}

/// Whether a recorded kind is legal on class `code`: the class kind on any class, a custom key or
/// not comparable on `varbytes` only (host-types.md §8).
fn kind_ok(kind: u8, code: u8) -> bool {
    match kind {
        HOST_KIND_CLASS => true,
        HOST_KIND_CUSTOM_KEY | HOST_KIND_NOT_COMPARABLE => {
            crate::layout::class_of_code(code) == Some(LayoutClass::Varbytes)
        }
        _ => false,
    }
}

/// Decode one directory entry's body, validating it as format.md *Type directory entry* says. The
/// slot's entry is set by [`TypeDirLoad::resolve`].
fn decode_type_dir_entry(name: String, body: &[u8]) -> Result<(DirIdent, Vec<DirPair>)> {
    let bad = |msg: &str| corrupt(&format!("type directory entry {name}: {msg}"));
    let mut pos = 0usize;
    let component_id = read_string(body, &mut pos)?;
    let version = read_u32(body, &mut pos)?;
    let (code, width) = read_dir_class(body, &mut pos)?;
    let flags = read_u8(body, &mut pos)?;
    if !crate::host_type::is_host_type_name(&name) {
        return Err(bad("not a type name"));
    }
    if !component_id.is_empty()
        && (crate::host_type::builtin_type_name(&name)
            || crate::layout::host_class_of_code(code).is_none())
    {
        return Err(bad(
            "a host type with a built-in name or a class a host may not claim",
        ));
    }
    let kind = flags & HOST_KIND_MASK;
    // The own-GiST flag is valid only on the bytes, integer and bool classes (format v86): every
    // other class has its scalar `=` opclass, if any (host-types.md §7).
    let gist_class =
        crate::layout::class_of_code(code).is_some_and(crate::host_type::host_gist_class);
    // Bit 7 (v89) is valid only on a decimal-class host type naming decimal_io
    // (builtin-registration.md §7 step 7f), never on a preloaded entry.
    let dec_pack_ok = !component_id.is_empty()
        && crate::layout::class_of_code(code) == Some(LayoutClass::Decimal);
    if !kind_ok(kind, code)
        || (flags & HOST_FLAG_GIST != 0 && !gist_class)
        || (flags & HOST_FLAG_DEC_PACK != 0 && !dec_pack_ok)
    {
        return Err(bad("invalid flags"));
    }
    let mut pairs: Vec<DirPair> = Vec::new();
    if flags & TYPE_DIR_FLAG_PAIRS != 0 {
        if kind != HOST_KIND_CLASS || flags & HOST_FLAG_GIST != 0 {
            return Err(bad("class-rule pairs on a type that takes no class rule"));
        }
        let n = read_u16(body, &mut pos)?;
        if n == 0 {
            return Err(bad("an empty class-rule pair list"));
        }
        for _ in 0..n {
            let tm = read_u32(body, &mut pos)? as i32;
            let (pc, pw) = read_dir_class(body, &mut pos)?;
            if tm < 0 || pairs.last().is_some_and(|p| tm <= p.typmod) {
                return Err(bad("class-rule pairs out of order"));
            }
            if (pc == code && pw == width)
                || !same_lane(code, pc)
                || crate::layout::host_class_of_code(pc).is_none()
            {
                return Err(bad("a class-rule pair outside the type's value form"));
            }
            pairs.push(DirPair {
                typmod: tm,
                code: pc,
                width: pw,
            });
        }
    }
    if pos != body.len() {
        return Err(bad("trailing bytes"));
    }
    Ok((
        DirIdent {
            name,
            component_id,
            version,
            code,
            width,
            flags: flags & !TYPE_DIR_FLAG_PAIRS,
        },
        pairs,
    ))
}

/// The unavailable placeholder of a slot's identity.
fn placeholder(id: &DirIdent, reason: impl Into<String>) -> HostEntry {
    HostTypeEntry::placeholder(
        &id.name,
        &id.component_id,
        id.version,
        HostLayout::of_dir(id.code, id.width, id.flags),
        reason,
    )
}

/// The reason a use of registered type `e` with typmod `tm` recorded in class `code` (`width`) makes
/// the type unavailable, or `None` when the registration gives that class (host-types.md §9).
fn use_mismatch(e: &HostTypeEntry, tm: i32, code: u8, width: u8) -> Option<String> {
    if !e.has_typmod() {
        return Some(
            "the database was written with a type modifier, but the registered type takes none"
                .to_string(),
        );
    }
    let l = e.use_layout(Some(tm));
    if let Some(l) = l
        && l.code == code
        && dir_width(l.code, l.width) == width
    {
        return None;
    }
    let (uc, uw) = l.map_or((e.layout.code, e.layout.width), |l| (l.code, l.width));
    Some(format!(
        "the database was written with layout {}, but layout {} is registered",
        layout_name(code, width, e.recorded_layout().dir_flags()),
        layout_name(uc, uw, e.recorded_layout().dir_flags())
    ))
}

impl TypeDirLoad {
    /// Decode the directory entries (in key order) and resolve each against `reg` once
    /// (layout-classes.md §13.8 item 7). The checks its references decide wait for
    /// [`TypeDirLoad::finish`].
    pub(crate) fn load(entries: &[CatEntry], reg: &HostTypeRegistry) -> Result<TypeDirLoad> {
        let mut slots = Vec::with_capacity(entries.len());
        for e in entries {
            let (_, name, _) = catalog_tree::cat_split_key(&e.key)?;
            let body = e.body.as_deref().unwrap_or_default();
            let (ident, pairs) = decode_type_dir_entry(name, body)?;
            slots.push(Self::resolve(ident, pairs, reg)?);
        }
        Ok(TypeDirLoad {
            slots,
            bound: HashMap::new(),
        })
    }

    /// Bind a slot to the preloaded type of its name, a registered type, or a placeholder.
    fn resolve(ident: DirIdent, pairs: Vec<DirPair>, reg: &HostTypeRegistry) -> Result<DirSlot> {
        let slot = |entry: HostEntry, preloaded: bool, registered: Option<HostEntry>| DirSlot {
            ident: ident.clone(),
            pairs: pairs.clone(),
            entry,
            preloaded,
            registered,
            typmods: BTreeSet::new(),
            used: false,
        };
        if ident.component_id.is_empty() {
            let e = crate::host_type::preloaded_by_id(&ident.name);
            if let Some(e) = e
                && ident == preloaded_ident(e)
                && pairs.is_empty()
            {
                return Ok(slot(e.clone(), true, None));
            }
            let reason = match e {
                None => "it is not a type of this version of jed".to_string(),
                Some(_) if ident.version != PRELOADED_TYPE_VERSION => format!(
                    "the database was written with version {}, but version {PRELOADED_TYPE_VERSION} is preloaded",
                    ident.version
                ),
                Some(e) => format!(
                    "the database was written with layout {}, but layout {} is preloaded",
                    layout_name(ident.code, ident.width, ident.flags),
                    layout_name(e.layout.code, e.layout.width, e.dir_flags & HOST_KIND_MASK)
                ),
            };
            if crate::layout::host_class_of_code(ident.code).is_none() {
                // A placeholder holds a value form a host may claim; the bytes of a float, decimal,
                // interval or jsonb type need its own rules (format.md *Load*).
                return Err(EngineError::new(
                    SqlState::CollationVersionMismatch,
                    format!("type \"{}\" is not available: {reason}", ident.name),
                ));
            }
            return Ok(slot(placeholder(&ident, reason), false, None));
        }
        let Some(e) = reg.host_type(&ident.name) else {
            return Ok(slot(
                placeholder(&ident, "it is not registered"),
                false,
                None,
            ));
        };
        if e.component_id != ident.component_id || e.version != ident.version {
            let reason = format!(
                "the database was written with component \"{}\" version {}, but component \"{}\" version {} is registered",
                ident.component_id, ident.version, e.component_id, e.version
            );
            return Ok(slot(placeholder(&ident, reason), false, None));
        }
        if entry_ident(e) != ident {
            let reason = format!(
                "the database was written with layout {}, but layout {} is registered",
                layout_name(ident.code, ident.width, ident.flags),
                layout_name(
                    e.layout.code,
                    e.layout.width,
                    e.recorded_layout().dir_flags()
                )
            );
            return Ok(slot(placeholder(&ident, reason), false, None));
        }
        for p in &pairs {
            if let Some(reason) = use_mismatch(e, p.typmod, p.code, p.width) {
                return Ok(slot(placeholder(&ident, reason), false, None));
            }
        }
        Ok(slot(e.clone(), false, Some(e.clone())))
    }

    /// Read a reference's `u16 index ‖ i32 typmod` (its code already read), marking the slot used.
    fn read_slot(&mut self, buf: &[u8], pos: &mut usize) -> Result<(usize, i32)> {
        let i = read_u16(buf, pos)? as usize;
        let tm = read_u32(buf, pos)? as i32;
        if i >= self.slots.len() {
            return Err(corrupt("a type reference past the type directory"));
        }
        if tm < -1 {
            return Err(corrupt("a negative type modifier"));
        }
        self.slots[i].used = true;
        Ok((i, tm))
    }

    /// Read a scalar reference (its code 26 already read) as the type and typmod parts a column,
    /// field, array element or domain base declares. A host reference comes back unbound; the
    /// loader binds it once the directory is final ([`TypeDirLoad::bind_data_type`]).
    pub(crate) fn read_type(&mut self, buf: &[u8], pos: &mut usize) -> Result<(Type, TypmodParts)> {
        let (i, tm) = self.read_slot(buf, pos)?;
        let s = &mut self.slots[i];
        if s.preloaded {
            let e = &s.entry;
            let mut parts = (None, None, None);
            if tm != -1 {
                parts = e.unpack_typmod(tm).ok_or_else(|| {
                    corrupt(&format!("invalid type modifier for type {}", e.name))
                })?;
            }
            return Ok((Type::of_entry(e), parts));
        }
        let (mut code, mut width) = (s.ident.code, s.ident.width);
        let mut typmod = None;
        if tm >= 0
            && s.ident.flags & HOST_FLAG_DEC_PACK != 0
            && (DECIMAL_TYPMOD.unpack)(tm).is_none()
        {
            // A use of a decimal_io type records numeric(p,s)'s packing, which decides its slot
            // (v89).
            return Err(corrupt(&format!(
                "invalid type modifier for type {}",
                s.ident.name
            )));
        }
        if tm >= 0 {
            typmod = Some(tm);
            s.typmods.insert(tm);
            if let Some(p) = s.pairs.iter().find(|p| p.typmod == tm) {
                (code, width) = (p.code, p.width);
            }
        }
        Ok((
            Type::Host(HostTypeRef {
                name: s.ident.name.clone(),
                component_id: s.ident.component_id.clone(),
                version: s.ident.version,
                layout: HostLayout::of_dir(code, width, s.ident.flags),
                typmod,
                entry: None,
            }),
            (None, None, None),
        ))
    }

    /// Read a range's element reference (its code 26 already read): one of the six range subtypes,
    /// available and with no typmod.
    pub(crate) fn read_range_element(&mut self, buf: &[u8], pos: &mut usize) -> Result<Type> {
        let (i, tm) = self.read_slot(buf, pos)?;
        let s = &self.slots[i];
        if !s.preloaded {
            if s.ident.component_id.is_empty() && s.entry.unavailable.is_some() {
                // A range over an unavailable type cannot be represented (format.md *Load*).
                return Err(s.entry.unavailable_err());
            }
            return Err(corrupt("a range element that is not a range subtype"));
        }
        // The element is the range's element type, named by its entry (a scalar or a scalarless
        // built-in, builtin-registration.md §7 step 6c item 5).
        let elem = crate::range::RangeElem::named(&s.entry.name);
        if tm != -1 || (elem.is_none() && s.entry.inline_scalar().is_none()) {
            return Err(corrupt(
                "a range element with a type modifier or of no range subtype",
            ));
        }
        let Some(elem) = elem else {
            return Err(corrupt("type code is not a valid range element subtype"));
        };
        Ok(elem.ty().clone())
    }

    /// Read a persisted function signature's type reference (code 26 included): no typmod. A host
    /// type decodes to its identity: a dependency matches a registration by name.
    pub(crate) fn read_sig(&mut self, buf: &[u8], pos: &mut usize) -> Result<SigType> {
        if read_u8(buf, pos)? != TYPE_REF_SCALAR {
            return Err(corrupt("invalid host-dep type reference"));
        }
        let (i, tm) = self.read_slot(buf, pos)?;
        if tm != -1 {
            return Err(corrupt("a type modifier in a function signature"));
        }
        let s = &self.slots[i];
        if s.preloaded {
            // A preloaded type's signature: its scalar member's, or a scalarless built-in's entry
            // (builtin-registration.md §3.6 item 5).
            return Ok(SigType::of_entry(&s.entry));
        }
        Ok(SigType::Host(Arc::new(HostIdent {
            name: s.ident.name.clone(),
            component_id: s.ident.component_id.clone(),
            version: s.ident.version,
            layout: HostLayout::of_dir(s.ident.code, s.ident.width, s.ident.flags),
            preloaded: false,
        })))
    }

    /// Complete resolution once every reference is read: an entry or a pair no reference uses is
    /// `XX001`; a registered type whose references use a typmod it takes none of, or a typmod its
    /// rule maps to another class than the recorded one, is unavailable. Then each host slot's entry
    /// is final for the binding of its references.
    pub(crate) fn finish(&mut self) -> Result<()> {
        for s in &mut self.slots {
            if !s.used {
                return Err(corrupt(&format!(
                    "type directory entry {}: no reference uses it",
                    s.ident.name
                )));
            }
            if s.pairs.iter().any(|p| !s.typmods.contains(&p.typmod)) {
                return Err(corrupt(&format!(
                    "type directory entry {}: a class-rule pair no reference uses",
                    s.ident.name
                )));
            }
            if let Some(e) = s.registered.take() {
                for &t in &s.typmods {
                    let (code, width) = s
                        .pairs
                        .iter()
                        .find(|p| p.typmod == t)
                        .map_or((s.ident.code, s.ident.width), |p| (p.code, p.width));
                    if let Some(reason) = use_mismatch(&e, t, code, width) {
                        s.entry = placeholder(&s.ident, reason);
                        break;
                    }
                }
            }
            if !s.preloaded {
                self.bound.insert(s.ident.name.clone(), s.entry.clone());
            }
        }
        Ok(())
    }

    /// Bind every host type reference in `t` (an array element included) to its slot's entry.
    pub(crate) fn bind_data_type(&self, t: &mut Type) {
        match t {
            Type::Host(h) => {
                if h.entry.is_none() {
                    h.entry = self.bound.get(&h.name).cloned();
                }
            }
            Type::Array(e) => self.bind_data_type(e),
            _ => {}
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::host_type::{
        bpchar_entry, decimal_entry, interval_entry, preloaded_of_scalar, text_entry, time_entry,
        timestamp_entry, timestamptz_entry,
    };

    /// Each preloaded type's directory identity is the reserved component at version 1, and a
    /// declaration with no typmod packs to −1; each packing round-trips (format.md *Type
    /// reference*), and a value a type does not pack is refused.
    #[test]
    fn preloaded_typmod_round_trip() {
        for s in ScalarType::all() {
            let Some(e) = preloaded_of_scalar(s) else {
                continue;
            };
            let id = preloaded_ident(e);
            assert!(
                id.component_id.is_empty()
                    && id.version == PRELOADED_TYPE_VERSION
                    && id.name == e.name,
                "{}: directory identity {id:?}",
                e.name
            );
            assert_eq!(e.typmod_of((None, None, None)), -1, "{}", e.name);
        }
        let dec = |precision, scale| DecimalTypmod { precision, scale };
        let tt = |fields, precision| TemporalTypmod { fields, precision };
        let cases: [(&HostEntry, TypmodParts, i32); 10] = [
            (text_entry(), (None, Some(1), None), 1),
            (text_entry(), (None, Some(10_485_760), None), 10_485_760),
            (bpchar_entry(), (None, Some(3), None), 3),
            (
                decimal_entry(),
                (Some(dec(10, 2)), None, None),
                10 << 16 | 2,
            ),
            (
                decimal_entry(),
                (Some(dec(5, -3)), None, None),
                5 << 16 | 0xFFFD,
            ),
            (timestamp_entry(), (None, None, Some(tt(0, Some(3)))), 3),
            (timestamptz_entry(), (None, None, Some(tt(0, Some(0)))), 0),
            (time_entry(), (None, None, Some(tt(0, Some(6)))), 6),
            (interval_entry(), (None, None, Some(tt(0, Some(2)))), 2),
            (
                interval_entry(),
                (None, None, Some(tt(1, None))),
                1 << 16 | 0xFFFF,
            ),
        ];
        for (e, tm, v) in cases {
            assert_eq!(e.typmod_of(tm), v, "{} packs", e.name);
            assert_eq!(e.unpack_typmod(v), Some(tm), "{} unpacks {v}", e.name);
        }
        assert_eq!(text_entry().unpack_typmod(0), None);
        assert_eq!(timestamp_entry().unpack_typmod(7), None);
    }

    /// A directory entry's body round-trips, and the reader refuses what format.md *Type directory
    /// entry* lists as `XX001`: an unknown class, `bytes(0)`, bit 7, an unknown kind or a kind off
    /// `varbytes`, the GiST flag on an integer or `bool` class, pairs on a kinded type, an empty
    /// pair list, pairs out of order, a pair in the entry's class or another lane, and trailing
    /// bytes.
    #[test]
    fn type_dir_entry_validation() {
        let ident = |code: u8, width: u8, flags: u8| DirIdent {
            name: "k".into(),
            component_id: "test/k".into(),
            version: 3,
            code,
            width,
            flags,
        };
        let pair = |typmod, code, width| DirPair {
            typmod,
            code,
            width,
        };
        // layout_classes.toml codes.
        let (varbytes, boolean, int32, int64, bytes) = (0u8, 1u8, 3u8, 4u8, 7u8);
        for (id, pairs) in [
            (ident(varbytes, 0, HOST_KIND_CLASS), vec![]),
            (ident(varbytes, 0, HOST_KIND_CUSTOM_KEY), vec![]),
            (
                ident(varbytes, 0, HOST_KIND_CUSTOM_KEY | HOST_FLAG_GIST),
                vec![],
            ),
            (ident(varbytes, 0, HOST_KIND_NOT_COMPARABLE), vec![]),
            (ident(bytes, 4, HOST_FLAG_GIST), vec![]),
            (ident(int32, 0, 0), vec![pair(2, int64, 0)]),
            (ident(boolean, 0, 0), vec![]),
            // An integer or bool class may own a GiST opclass (format v86, §7 step 7c).
            (ident(int64, 0, HOST_FLAG_GIST), vec![]),
            (ident(boolean, 0, HOST_FLAG_GIST), vec![]),
            (ident(6, 0, 0), vec![]),
            (
                ident(varbytes, 0, 0),
                vec![pair(4, bytes, 4), pair(16, bytes, 16)],
            ),
        ] {
            let body = type_dir_entry_body(&id, &pairs);
            let (got, got_pairs) = decode_type_dir_entry("k".into(), &body).unwrap();
            assert_eq!((got, got_pairs), (id, pairs));
        }
        let bad = |body: Vec<u8>, what: &str| {
            let err = decode_type_dir_entry("k".into(), &body).unwrap_err();
            assert_eq!(err.code(), "XX001", "{what}");
        };
        let flags_at = |id: &DirIdent, pairs: &[DirPair], flags: u8| {
            let mut b = type_dir_entry_body(id, pairs);
            let at = 2 + id.component_id.len() + 4 + 1 + usize::from(id.code == bytes);
            b[at] = flags;
            b
        };
        let vb = ident(varbytes, 0, 0);
        for flags in [0x01, 0x03, 0x08, 0x10, 0x1F, 0x0F, 0x80, 0x20] {
            bad(flags_at(&vb, &[], flags), &format!("flags {flags:#04x}"));
        }
        for code in [int64, boolean] {
            for kind in [HOST_KIND_CUSTOM_KEY, HOST_KIND_NOT_COMPARABLE] {
                bad(
                    flags_at(&ident(code, 0, 0), &[], kind),
                    &format!("class {code} flags {kind:#04x}"),
                );
            }
        }
        // A float class has the scalar `=` opclass, never its own.
        let float64 = 6u8;
        bad(
            flags_at(&ident(float64, 0, 0), &[], HOST_FLAG_GIST),
            "class float64 own GiST",
        );
        let mut unknown = type_dir_entry_body(&vb, &[]);
        unknown[2 + 6 + 4] = 0xEE;
        bad(unknown, "an unknown class");
        let mut zero = type_dir_entry_body(&ident(bytes, 4, 0), &[]);
        zero[2 + 6 + 4 + 1] = 0;
        bad(zero, "bytes(0)");
        bad(
            type_dir_entry_body(
                &ident(varbytes, 0, HOST_KIND_CUSTOM_KEY),
                &[pair(4, bytes, 4)],
            ),
            "pairs on a kinded type",
        );
        let mut empty = type_dir_entry_body(&vb, &[pair(4, bytes, 4)]);
        empty.truncate(empty.len() - 6);
        empty.extend_from_slice(&[0, 0]);
        bad(empty, "an empty pair list");
        bad(
            type_dir_entry_body(&vb, &[pair(16, bytes, 16), pair(4, bytes, 4)]),
            "pairs out of order",
        );
        bad(
            type_dir_entry_body(&vb, &[pair(-1, bytes, 4)]),
            "a negative pair typmod",
        );
        bad(
            type_dir_entry_body(&vb, &[pair(4, varbytes, 0)]),
            "a pair in the entry's class",
        );
        bad(
            type_dir_entry_body(&vb, &[pair(4, int32, 0)]),
            "a pair in another lane",
        );
        let mut trailing = type_dir_entry_body(&vb, &[]);
        trailing.push(0);
        bad(trailing, "trailing bytes");
    }

    /// Bit 7 `decimal_typmod` (format v89, builtin-registration.md §7 step 7f) round-trips on a
    /// `decimal`-class host entry and is `XX001` on another class or a preloaded entry; a reference to
    /// a bit-7 type whose typmod is not a `numeric(p,s)` packing is `XX001`, and a valid one reads back
    /// with the flag in its layout. Mirrors Go's `TestHostDecimalSlotDirectoryFlag`.
    #[test]
    fn type_dir_dec_pack_flag() {
        let (varbytes, int64, decimal) = (0u8, 4u8, 9u8);
        let ident = |name: &str, comp: &str, code: u8| DirIdent {
            name: name.into(),
            component_id: comp.into(),
            version: 1,
            code,
            width: 0,
            flags: HOST_FLAG_DEC_PACK,
        };
        let m2 = ident("money2", "test/dec", decimal);
        let body = type_dir_entry_body(&m2, &[]);
        let (got, _) = decode_type_dir_entry("money2".into(), &body).unwrap();
        assert_eq!(got, m2);
        for bad in [
            ident("x", "c", varbytes),
            ident("x", "c", int64),
            ident("decimal", "", decimal),
        ] {
            let err = decode_type_dir_entry(bad.name.clone(), &type_dir_entry_body(&bad, &[]))
                .unwrap_err();
            assert!(
                err.code() == "XX001" && err.message().contains("invalid flags"),
                "{bad:?}: {}",
                err.message()
            );
        }
        // A use of a bit-7 type: its typmod must be a numeric(p,s) packing.
        let reg = HostTypeRegistry::default();
        let mut ld = TypeDirLoad {
            slots: vec![TypeDirLoad::resolve(m2.clone(), vec![], &reg).unwrap()],
            bound: HashMap::new(),
        };
        let reference = |tm: i32| {
            let mut buf = 0u16.to_be_bytes().to_vec();
            buf.extend_from_slice(&tm.to_be_bytes());
            buf
        };
        for tm in [0, 1001 << 16, 1 << 16 | 0x1000] {
            let err = ld.read_type(&reference(tm), &mut 0).unwrap_err();
            assert!(
                err.code() == "XX001" && err.message().contains("invalid type modifier"),
                "typmod {tm:#x}: {}",
                err.message()
            );
        }
        for tm in [-1, 8 << 16 | 2, 38 << 16 | 0xFFFE] {
            let (t, _) = ld.read_type(&reference(tm), &mut 0).unwrap();
            let Type::Host(h) = t else {
                panic!("typmod {tm:#x}: not a host reference")
            };
            assert!(h.layout.dec_pack, "typmod {tm:#x}");
            assert_eq!(h.typmod, (tm >= 0).then_some(tm));
        }
    }
}
