//! The catalog tree (spec/fileformat/format.md *Catalog*; spec/design/catalog-tree.md), mirroring the
//! Go core's `catalog_tree.go`: the catalog is a copy-on-write B+tree of entries, one more
//! table-shaped tree, rooted at the meta's `root_page`.
//!
//! The tree is a store of the snapshot under [`CAT_STORE_KEY`], with one `bytea` value column, so the
//! snapshot's clone, publish, reclamation and reachability walks cover it like a table's tree. Its
//! entries:
//!
//! ```text
//! group ‖ name_key [‖ column u16 ‖ stats_kind u8 ‖ item_ordinal u16]  →  body
//! ```
//!
//! A body is the entry without the fields its key carries. A table has two entries: its definition
//! (group 4) and its state (group 5: root, row count, index roots), so that ordinary DML does not
//! rewrite the definition. One database entry (group 0) is always present, so the tree is never
//! empty.
//!
//! A commit edits the tree ([`Snapshot::sync_catalog`]) after the other trees are allocated, putting
//! only the entries whose bytes changed, then plans and writes its dirty nodes
//! ([`remap::DeferCtx::plan_catalog`], [`cat_migrate`]). `JED_CATALOG_TREE_VERIFY=1` re-checks every
//! incremental sync against a full encoding.
use super::*;
use crate::executor::CatalogMaps;
use crate::pmap::KeyBound;

/// Whether every incremental sync of the catalog tree checks itself against a full encoding of the
/// catalog, and panics on an entry it missed (a test and debugging aid).
fn cat_tree_verify() -> bool {
    static ON: OnceLock<bool> = OnceLock::new();
    *ON.get_or_init(|| std::env::var_os("JED_CATALOG_TREE_VERIFY").is_some_and(|v| !v.is_empty()))
}

/// The catalog tree's key among a snapshot's stores. No table can take it: an identifier never
/// holds a NUL byte.
pub(crate) const CAT_STORE_KEY: &str = "\0catalog";

/// The catalog tree's leaf shape: one `bytea` value column and no key facts, so never `fixed_key`.
pub(crate) fn cat_shape() -> &'static Arc<LeafShape> {
    static SHAPE: std::sync::LazyLock<Arc<LeafShape>> = std::sync::LazyLock::new(|| {
        Arc::new(LeafShape::plain(vec![ColType::Scalar(
            ScalarType::CarrierVarbytes,
        )]))
    });
    &SHAPE
}

/// The group of the database entry: one entry, key the group byte alone, body empty. It is always
/// present, so the tree is never empty and its root is always a page (catalog-tree.md §7 decision 4).
pub(crate) const CAT_GROUP_DATABASE: u8 = 0;
pub(crate) const CAT_GROUP_TYPE: u8 = 1;
pub(crate) const CAT_GROUP_SEQUENCE: u8 = 2;
pub(crate) const CAT_GROUP_COLLATION: u8 = 3;
pub(crate) const CAT_GROUP_TABLE: u8 = 4;
pub(crate) const CAT_GROUP_STATE: u8 = 5;
pub(crate) const CAT_GROUP_STATS: u8 = 6;
pub(crate) const CAT_GROUP_VIEW: u8 = 7;
/// The enum-type entries (format v57, spec/design/enum.md §4).
pub(crate) const CAT_GROUP_ENUM: u8 = 8;
/// The domain entries (format v58, spec/design/domain.md §7).
pub(crate) const CAT_GROUP_DOMAIN: u8 = 9;
/// The type directory entries (format v74, format.md *Type directory entry*; layout-classes.md
/// §13.8).
pub(crate) const CAT_GROUP_TYPE_DIR: u8 = 10;
/// The function entries (format v76, format.md *Function entry*; builtin-registration.md D12).
pub(crate) const CAT_GROUP_FUNCTION: u8 = 11;
/// The operator, aggregate and cast definitions (format v77): keyed `symbol(left,right)`,
/// `name(arguments)` and `source,target`.
pub(crate) const CAT_GROUP_OPERATOR: u8 = 12;
pub(crate) const CAT_GROUP_AGGREGATE: u8 = 13;
pub(crate) const CAT_GROUP_CAST: u8 = 14;
/// The highest catalog group (format v77).
pub(crate) const CAT_GROUP_MAX: u8 = CAT_GROUP_CAST;

/// One catalog entry, or one edit of the tree: `body` `None` deletes the key.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct CatEntry {
    pub(crate) key: Vec<u8>,
    pub(crate) body: Option<Vec<u8>>,
}

impl CatEntry {
    fn put(key: Vec<u8>, body: Vec<u8>) -> CatEntry {
        CatEntry {
            key,
            body: Some(body),
        }
    }
}

/// A table's state: what its state entry's body holds.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub(crate) struct CatTableState {
    pub(crate) root: PageRef,
    pub(crate) row_count: i64,
    pub(crate) index_roots: Vec<PageRef>,
}

/// What a snapshot's catalog tree holds: the catalog objects it was last brought to, and each
/// table's state. A catalog map is shared with the snapshot until the snapshot changes it, and a
/// statistics fact is never mutated in place, so an unchanged map (or fact) is found by identity and
/// an object of a changed map by value. `root` ties it to the tree it describes: the tree's root page
/// (0: an empty tree), which names the tree's content while the snapshot is live. The root node's
/// address would not do, since the post-commit residency flip replaces the node.
pub(crate) struct CatSync {
    pub(crate) root: u32,
    maps: CatalogMaps,
    state: Arc<HashMap<String, CatTableState>>,
    /// The type directory the tree holds (format.md *Type directory entry*): the index its
    /// references are written by, and its entries in key order.
    dir: Arc<TypeDirIndex>,
    dir_entries: Arc<Vec<CatEntry>>,
    /// The sync that built this added an entry or lengthened a body: the catalog tree's form of "the
    /// commit grows the catalog" in the storage limit's repair exemption (memory.md §8.3).
    pub(crate) grew: bool,
}

pub(crate) fn cat_key(group: u8, name: &str) -> Vec<u8> {
    let mut key = vec![group];
    key.extend_from_slice(&crate::encoding::encode_terminated(name.as_bytes()));
    key
}

fn cat_stats_prefix(table: &str, column: usize) -> Vec<u8> {
    let mut key = cat_key(CAT_GROUP_STATS, table);
    key.extend_from_slice(&(column as u16).to_be_bytes());
    key
}

/// The length of the name a chain-layout entry leads with (a `u16` length, then the bytes).
fn lead_name_len(entry: &[u8]) -> usize {
    u16::from_be_bytes([entry[0], entry[1]]) as usize
}

/// The key of one chain-layout statistics entry: its table, column, kind, and (for an item) ordinal
/// are the entry's leading fields.
fn cat_stats_key(entry: &[u8]) -> Vec<u8> {
    let kind = entry[1];
    let n = lead_name_len(&entry[2..]);
    let table = std::str::from_utf8(&entry[4..4 + n]).expect("a table name is UTF-8");
    let rest = &entry[4 + n..];
    let mut key = cat_key(CAT_GROUP_STATS, table);
    key.extend_from_slice(&[rest[0], rest[1], kind]);
    if kind == 0 {
        key.extend_from_slice(&[0, 0]);
    } else {
        key.extend_from_slice(&[rest[2], rest[3]]);
    }
    key
}

/// A chain-layout entry (which leads with its name) without the name: the entry's v56 body, since
/// the key carries the name (format.md *Catalog*).
pub(crate) fn cat_strip_name(entry: &[u8]) -> &[u8] {
    &entry[2 + lead_name_len(entry)..]
}

/// A chain-layout collation entry (flags, then the name) as a v56 body.
fn cat_collation_body(entry: &[u8]) -> Vec<u8> {
    let mut body = vec![entry[0]];
    body.extend_from_slice(cat_strip_name(&entry[1..]));
    body
}

/// A chain-layout statistics entry (kind 4, stats_kind, table, column, and an item's ordinal)
/// without those fields, which its key carries.
pub(crate) fn cat_stats_body(entry: &[u8]) -> &[u8] {
    let kind = entry[1];
    let rest = &cat_strip_name(&entry[2..])[2..]; // past the table name and the column ordinal
    if kind != 0 {
        &rest[2..] // an item's ordinal
    } else {
        rest
    }
}

/// A table state entry's body (format.md *Table state entry*): `root_data_page`, `row_count`, then
/// one `index_root_page` per index of the definition, with no count.
pub(crate) fn cat_state_body(st: &CatTableState, cap: Cap) -> Vec<u8> {
    let mut out = Vec::new();
    st.root.push(&mut out, cap);
    out.extend_from_slice(&st.row_count.to_be_bytes());
    for r in &st.index_roots {
        r.push(&mut out, cap);
    }
    out
}

pub(crate) fn decode_cat_state(body: &[u8], cap: Cap) -> Result<CatTableState> {
    let mut pos = 0usize;
    let root = PageRef::read(body, &mut pos, cap)?;
    let row_count = read_i64(body, &mut pos)?;
    check_table_row_count(root.page, row_count)?;
    // The body carries no count: the index roots run to its end, and the loader checks their
    // number against the table definition's indexes.
    let mut index_roots = Vec::new();
    while pos < body.len() {
        let r = PageRef::read(body, &mut pos, cap)
            .map_err(|_| corrupt("a table state entry has the wrong length"))?;
        index_roots.push(r);
    }
    Ok(CatTableState {
        root,
        row_count,
        index_roots,
    })
}

/// The page of the tree's root: 0 for an empty tree and for a root not yet written.
fn cat_root_page(store: &TableStore) -> u32 {
    store.tree_root().map_or(0, |r| r.page_ref().page)
}

/// A new, empty catalog tree at `cap`, reading through `paging` when the domain has one.
pub(crate) fn new_cat_store(cap: Cap, paging: Option<&Arc<SharedPaging>>) -> TableStore {
    let mut store = TableStore::with_shape(cap, cat_shape().clone());
    if let Some(paging) = paging {
        store.attach_paging(Arc::clone(paging));
    }
    store
}

/// The least key greater than every key with the prefix, or `None` when there is none.
fn prefix_end(prefix: &[u8]) -> Option<Vec<u8>> {
    let mut end = prefix.to_vec();
    while let Some(last) = end.last_mut() {
        if *last != 0xFF {
            *last += 1;
            return Some(end);
        }
        end.pop();
    }
    None
}

/// Read the tree's entries under `prefix` (`None`: all of them), in key order.
pub(crate) fn cat_scan(store: &TableStore, prefix: Option<&[u8]>) -> Result<Vec<CatEntry>> {
    let b = match prefix {
        None => KeyBound::unbounded(),
        Some(p) => KeyBound {
            lo: Some(p.to_vec()),
            lo_inc: true,
            hi: prefix_end(p),
            hi_inc: false,
        },
    };
    let mut out = Vec::new();
    // The verified catalog shape has a single bytea column. Read it
    // directly, through the same overflow and decompression paths.
    let (_, _, scanned) = store.fold_scan_masked(&b, &mut |node, i| {
        let Value::Bytea(body) = node.col_at_resolved(i, 0)? else {
            return Err(corrupt("malformed catalog tree entry"));
        };
        out.push(CatEntry::put(node.key_at(i).into_owned(), body));
        Ok(())
    });
    scanned?;
    Ok(out)
}

/// The edits that take `have` to `want` (both in key order) — a delete for each key `want` lacks, a
/// put for each entry that is new or whose body differs — and whether they add an entry or lengthen
/// a body. An entry whose bytes are unchanged is never rewritten (catalog-tree.md §3.3).
pub(crate) fn cat_diff_grows(have: &[CatEntry], want: Vec<CatEntry>) -> (Vec<CatEntry>, bool) {
    let mut ops = Vec::new();
    let mut grows = false;
    let mut i = 0usize;
    for w in want {
        while i < have.len() && have[i].key < w.key {
            ops.push(CatEntry {
                key: have[i].key.clone(),
                body: None,
            });
            i += 1;
        }
        if i < have.len() && have[i].key == w.key {
            if have[i].body != w.body {
                let old = have[i].body.as_ref().map_or(0, Vec::len);
                grows = grows || w.body.as_ref().map_or(0, Vec::len) > old;
                ops.push(w);
            }
            i += 1;
        } else {
            grows = true;
            ops.push(w);
        }
    }
    for h in &have[i..] {
        ops.push(CatEntry {
            key: h.key.clone(),
            body: None,
        });
    }
    (ops, grows)
}

impl Snapshot {
    fn cat_table_def(&self, table: &Table, w: DirWriter) -> CatEntry {
        let entry = table_entry_bytes(table, w);
        CatEntry::put(
            cat_key(CAT_GROUP_TABLE, &table.name),
            cat_strip_name(&entry).to_vec(),
        )
    }

    fn cat_collations(&self) -> Result<Vec<CatEntry>> {
        let default_coll = self.default_collation();
        Ok(self
            .referenced_collations()?
            .iter()
            .map(|c| {
                let entry = collation_entry_bytes(c, default_coll == Some(c.name.as_str()));
                CatEntry::put(
                    cat_key(CAT_GROUP_COLLATION, &c.name),
                    cat_collation_body(&entry),
                )
            })
            .collect())
    }

    /// One column's statistics entries, in key order; none when the column has no facts or its
    /// table is gone.
    fn cat_stats(&self, table: &str, column: usize) -> Vec<CatEntry> {
        let (Some(statistics), Some(_)) =
            (self.column_statistics(table, column), self.table(table))
        else {
            return Vec::new();
        };
        statistics_column_entries(self, table, column, statistics)
            .iter()
            .map(|e| CatEntry::put(cat_stats_key(e), cat_stats_body(e).to_vec()))
            .collect()
    }

    /// Every entry of the snapshot's catalog, in key order. `facts` is each table's state, parallel
    /// to `keys` (the table names).
    pub(crate) fn cat_all_entries(
        &self,
        keys: &[String],
        facts: &[CatTableState],
        cap: Cap,
    ) -> Result<Vec<CatEntry>> {
        let (dir, dir_entries) = self.type_directory()?;
        self.cat_all_entries_with(&dir, &dir_entries, keys, facts, cap)
    }

    /// [`Self::cat_all_entries`] with the snapshot's type directory already collected.
    fn cat_all_entries_with(
        &self,
        dir: &TypeDirIndex,
        dir_entries: &[CatEntry],
        keys: &[String],
        facts: &[CatTableState],
        cap: Cap,
    ) -> Result<Vec<CatEntry>> {
        let w = DirWriter::Index(dir);
        let mut out = vec![CatEntry::put(vec![CAT_GROUP_DATABASE], Vec::new())];
        for ct in self.composite_types_sorted() {
            let entry = composite_type_entry_bytes(ct, w);
            out.push(CatEntry::put(
                cat_key(CAT_GROUP_TYPE, &ct.name),
                cat_strip_name(&entry).to_vec(),
            ));
        }
        for sq in self.sequences_sorted() {
            let entry = sequence_entry_bytes(sq);
            out.push(CatEntry::put(
                cat_key(CAT_GROUP_SEQUENCE, &sq.name),
                cat_strip_name(&entry).to_vec(),
            ));
        }
        out.extend(self.cat_collations()?);
        for (k, st) in keys.iter().zip(facts) {
            let table = self.table(k).expect("a table key names a table");
            assert_eq!(
                &table.name, k,
                "catalog tree: a table is not keyed by its name"
            );
            out.push(self.cat_table_def(table, w));
            out.push(CatEntry::put(
                cat_key(CAT_GROUP_STATE, k),
                cat_state_body(st, cap),
            ));
        }
        for (table, column, _) in self.statistics_sorted() {
            out.extend(self.cat_stats(table, column));
        }
        for v in self.views_sorted() {
            let entry = view_entry_bytes(v);
            out.push(CatEntry::put(
                cat_key(CAT_GROUP_VIEW, &v.name),
                cat_strip_name(&entry).to_vec(),
            ));
        }
        for e in self.enum_types_sorted() {
            out.push(CatEntry::put(
                cat_key(CAT_GROUP_ENUM, &e.name),
                enum_type_entry_body(e),
            ));
        }
        for d in self.domains_sorted() {
            out.push(CatEntry::put(
                cat_key(CAT_GROUP_DOMAIN, &d.name),
                crate::format::domain_entry_body(d, w),
            ));
        }
        for d in self.functions_sorted() {
            out.push(CatEntry::put(
                cat_key(CAT_GROUP_FUNCTION, &d.key()),
                crate::format::func_entry_body(d),
            ));
        }
        for d in self.operators_sorted() {
            out.push(CatEntry::put(
                cat_key(CAT_GROUP_OPERATOR, &d.key()),
                crate::format::oper_entry_body(d),
            ));
        }
        for d in self.aggregates_sorted() {
            out.push(CatEntry::put(
                cat_key(CAT_GROUP_AGGREGATE, &d.key()),
                crate::format::agg_entry_body(d),
            ));
        }
        for d in self.casts_sorted() {
            out.push(CatEntry::put(
                cat_key(CAT_GROUP_CAST, &d.key()),
                crate::format::cast_entry_body(d),
            ));
        }
        out.extend_from_slice(dir_entries);
        out.sort_by(|a, b| a.key.cmp(&b.key));
        Ok(out)
    }

    /// Bring `store` to this snapshot's catalog with the given tree roots, and return what it then
    /// holds. `keys` is the table names in ascending order and `facts` each table's state. With a
    /// sync that describes `store`, only the objects that changed are encoded and compared against
    /// the tree; otherwise every entry is.
    pub(crate) fn sync_catalog(
        &self,
        store: &mut TableStore,
        sync: Option<&CatSync>,
        keys: &[String],
        facts: &[CatTableState],
        cap: Cap,
    ) -> Result<CatSync> {
        for st in facts {
            check_table_row_count(st.root.page, st.row_count)?;
        }
        let maps = self.catalog_maps();
        let mut ops: Vec<CatEntry> = Vec::new();
        let mut grew = false;
        let root_page = cat_root_page(store);
        // The type directory (format.md *Type directory entry*) is a function of the table
        // definitions, composite types and domains, so a commit that changed none of them keeps the
        // one the tree holds. A directory that changed may renumber references in entries whose
        // objects did not change, so the whole catalog is compared then (DDL that adds or drops a
        // type's last use is rare).
        let (dir, dir_entries) = match sync {
            Some(s) if typed_objects_same(&s.maps, &maps) => {
                (Arc::clone(&s.dir), Arc::clone(&s.dir_entries))
            }
            _ => {
                let (dir, entries) = self.type_directory()?;
                (Arc::new(dir), Arc::new(entries))
            }
        };
        let w = DirWriter::Index(&dir);
        let described = sync.filter(|s| {
            s.root == root_page
                && !(s.root == 0 && store.tree_root().is_some())
                && (Arc::ptr_eq(&s.dir_entries, &dir_entries) || s.dir_entries == dir_entries)
        });
        let state = match described {
            None => {
                let want = self.cat_all_entries_with(&dir, &dir_entries, keys, facts, cap)?;
                let have = cat_scan(store, None)?;
                (ops, grew) = cat_diff_grows(&have, want);
                Arc::new(keys.iter().cloned().zip(facts.iter().cloned()).collect())
            }
            Some(sync) => {
                let old = &sync.maps;
                // Compare the tree's entries under `prefix` with `want`.
                let mut candidate = |prefix: &[u8], want: Vec<CatEntry>| -> Result<()> {
                    let have = cat_scan(store, Some(prefix))?;
                    let (edits, grows) = cat_diff_grows(&have, want);
                    ops.extend(edits);
                    grew = grew || grows;
                    Ok(())
                };
                // One named entry of a group: present with `body`, or absent.
                let one = |group: u8, name: &str, body: Option<&[u8]>| {
                    let key = cat_key(group, name);
                    let want: Vec<CatEntry> = body
                        .map(|body| CatEntry::put(key.clone(), body.to_vec()))
                        .into_iter()
                        .collect();
                    (key, want)
                };
                let types_changed = !Arc::ptr_eq(&old.types, &maps.types);
                if types_changed {
                    for (name, ct) in maps.types.iter() {
                        if !old.types.get(name).is_some_and(|o| {
                            o == ct
                                && o.fields
                                    .iter()
                                    .zip(&ct.fields)
                                    .all(|(a, b)| a.ty.same_host_uses(&b.ty))
                        }) {
                            let entry = composite_type_entry_bytes(ct, w);
                            let (key, want) =
                                one(CAT_GROUP_TYPE, name, Some(cat_strip_name(&entry)));
                            candidate(&key, want)?;
                        }
                    }
                    for name in old.types.keys() {
                        if !maps.types.contains_key(name) {
                            let (key, want) = one(CAT_GROUP_TYPE, name, None);
                            candidate(&key, want)?;
                        }
                    }
                }
                if !Arc::ptr_eq(&old.enums, &maps.enums) {
                    for (name, e) in maps.enums.iter() {
                        if old.enums.get(name) != Some(e) {
                            let body = enum_type_entry_body(e);
                            let (key, want) = one(CAT_GROUP_ENUM, name, Some(&body));
                            candidate(&key, want)?;
                        }
                    }
                    for name in old.enums.keys() {
                        if !maps.enums.contains_key(name) {
                            let (key, want) = one(CAT_GROUP_ENUM, name, None);
                            candidate(&key, want)?;
                        }
                    }
                }
                if !Arc::ptr_eq(&old.domains, &maps.domains) {
                    for (name, d) in maps.domains.iter() {
                        if !old
                            .domains
                            .get(name)
                            .is_some_and(|o| o == d && o.ty.same_host_uses(&d.ty))
                        {
                            let body = crate::format::domain_entry_body(d, w);
                            let (key, want) = one(CAT_GROUP_DOMAIN, name, Some(&body));
                            candidate(&key, want)?;
                        }
                    }
                    for name in old.domains.keys() {
                        if !maps.domains.contains_key(name) {
                            let (key, want) = one(CAT_GROUP_DOMAIN, name, None);
                            candidate(&key, want)?;
                        }
                    }
                }
                // Function definitions (format v76).
                if !Arc::ptr_eq(&old.functions, &maps.functions) {
                    for (key, d) in maps.functions.iter() {
                        if old.functions.get(key) != Some(d) {
                            let body = crate::format::func_entry_body(d);
                            let (k, want) = one(CAT_GROUP_FUNCTION, key, Some(&body));
                            candidate(&k, want)?;
                        }
                    }
                    for key in old.functions.keys() {
                        if !maps.functions.contains_key(key) {
                            let (k, want) = one(CAT_GROUP_FUNCTION, key, None);
                            candidate(&k, want)?;
                        }
                    }
                }
                // Operator, aggregate and cast definitions (format v77).
                if !Arc::ptr_eq(&old.operators, &maps.operators) {
                    for (key, d) in maps.operators.iter() {
                        if old.operators.get(key) != Some(d) {
                            let body = crate::format::oper_entry_body(d);
                            let (k, want) = one(CAT_GROUP_OPERATOR, key, Some(&body));
                            candidate(&k, want)?;
                        }
                    }
                    for key in old.operators.keys() {
                        if !maps.operators.contains_key(key) {
                            let (k, want) = one(CAT_GROUP_OPERATOR, key, None);
                            candidate(&k, want)?;
                        }
                    }
                }
                if !Arc::ptr_eq(&old.aggregates, &maps.aggregates) {
                    for (key, d) in maps.aggregates.iter() {
                        if old.aggregates.get(key) != Some(d) {
                            let body = crate::format::agg_entry_body(d);
                            let (k, want) = one(CAT_GROUP_AGGREGATE, key, Some(&body));
                            candidate(&k, want)?;
                        }
                    }
                    for key in old.aggregates.keys() {
                        if !maps.aggregates.contains_key(key) {
                            let (k, want) = one(CAT_GROUP_AGGREGATE, key, None);
                            candidate(&k, want)?;
                        }
                    }
                }
                if !Arc::ptr_eq(&old.casts, &maps.casts) {
                    for (key, d) in maps.casts.iter() {
                        if old.casts.get(key) != Some(d) {
                            let body = crate::format::cast_entry_body(d);
                            let (k, want) = one(CAT_GROUP_CAST, key, Some(&body));
                            candidate(&k, want)?;
                        }
                    }
                    for key in old.casts.keys() {
                        if !maps.casts.contains_key(key) {
                            let (k, want) = one(CAT_GROUP_CAST, key, None);
                            candidate(&k, want)?;
                        }
                    }
                }
                if !Arc::ptr_eq(&old.sequences, &maps.sequences) {
                    for (name, sq) in maps.sequences.iter() {
                        if old.sequences.get(name) != Some(sq) {
                            let entry = sequence_entry_bytes(sq);
                            let (key, want) =
                                one(CAT_GROUP_SEQUENCE, name, Some(cat_strip_name(&entry)));
                            candidate(&key, want)?;
                        }
                    }
                    for name in old.sequences.keys() {
                        if !maps.sequences.contains_key(name) {
                            let (key, want) = one(CAT_GROUP_SEQUENCE, name, None);
                            candidate(&key, want)?;
                        }
                    }
                }
                // A view has no value equality: every view of a changed map is a candidate.
                if !Arc::ptr_eq(&old.views, &maps.views) {
                    for (name, v) in maps.views.iter() {
                        let entry = view_entry_bytes(v);
                        let (key, want) = one(CAT_GROUP_VIEW, name, Some(cat_strip_name(&entry)));
                        candidate(&key, want)?;
                    }
                    for name in old.views.keys() {
                        if !maps.views.contains_key(name) {
                            let (key, want) = one(CAT_GROUP_VIEW, name, None);
                            candidate(&key, want)?;
                        }
                    }
                }
                // Table definitions. A changed or dropped table also makes its statistics
                // candidates: their entries carry the table's name and its column types.
                let mut changed: HashSet<&str> = HashSet::new();
                if !Arc::ptr_eq(&old.tables, &maps.tables) {
                    for name in keys {
                        let table = &maps.tables[name];
                        assert_eq!(
                            &table.name, name,
                            "catalog tree: a table is not keyed by its name"
                        );
                        // Type equality ignores a host use's typmod and class, which the entry
                        // records (host-types.md §8).
                        if !old.tables.get(name).is_some_and(|o| {
                            o == table
                                && o.columns
                                    .iter()
                                    .zip(&table.columns)
                                    .all(|(a, b)| a.ty.same_host_uses(&b.ty))
                        }) {
                            changed.insert(name.as_str());
                            let def = self.cat_table_def(table, w);
                            let key = def.key.clone();
                            candidate(&key, vec![def])?;
                        }
                    }
                    for name in old.tables.keys() {
                        if !maps.tables.contains_key(name) {
                            changed.insert(name.as_str());
                            let (key, want) = one(CAT_GROUP_TABLE, name, None);
                            candidate(&key, want)?;
                        }
                    }
                }
                // Collation references derive from the columns and the default.
                if types_changed
                    || !changed.is_empty()
                    || !Arc::ptr_eq(&old.collations, &maps.collations)
                    || old.default_collation != maps.default_collation
                {
                    candidate(&[CAT_GROUP_COLLATION], self.cat_collations()?)?;
                }
                // Statistics, per column.
                let stats_changed = !Arc::ptr_eq(&old.statistics, &maps.statistics);
                if stats_changed || !changed.is_empty() {
                    for (t, cols) in maps.statistics.iter() {
                        let was = old.statistics.get(t);
                        for (c, st) in cols {
                            let same = was
                                .and_then(|w| w.get(c))
                                .is_some_and(|w| Arc::ptr_eq(w, st));
                            if same && !changed.contains(t.as_str()) {
                                continue;
                            }
                            candidate(&cat_stats_prefix(t, *c), self.cat_stats(t, *c))?;
                        }
                        for c in was.into_iter().flat_map(|w| w.keys()) {
                            if !cols.contains_key(c) {
                                candidate(&cat_stats_prefix(t, *c), Vec::new())?;
                            }
                        }
                    }
                    for (t, was) in old.statistics.iter() {
                        if maps.statistics.contains_key(t) {
                            continue;
                        }
                        for c in was.keys() {
                            candidate(&cat_stats_prefix(t, *c), Vec::new())?;
                        }
                    }
                }
                // State: a table's facts are compared with the ones the tree holds, and a body is
                // encoded only for a table whose facts moved. A dropped table is in `changed`.
                let mut state = Arc::clone(&sync.state);
                for (name, st) in keys.iter().zip(facts) {
                    let was = sync.state.get(name);
                    if was == Some(st) {
                        continue;
                    }
                    grew = grew || was.is_none_or(|w| st.index_roots.len() > w.index_roots.len());
                    Arc::make_mut(&mut state).insert(name.clone(), st.clone());
                    ops.push(CatEntry::put(
                        cat_key(CAT_GROUP_STATE, name),
                        cat_state_body(st, cap),
                    ));
                }
                for name in &changed {
                    if !maps.tables.contains_key(*name) {
                        Arc::make_mut(&mut state).remove(*name);
                        ops.push(CatEntry {
                            key: cat_key(CAT_GROUP_STATE, name),
                            body: None,
                        });
                    }
                }
                state
            }
        };
        // Edits apply in ascending key order, so the tree is a function of the two catalogs.
        ops.sort_by(|a, b| a.key.cmp(&b.key));
        for op in ops {
            match op.body {
                None => store.delete_unstaged(&op.key)?,
                Some(body) => store.put_unstaged(op.key, vec![Value::Bytea(body)])?,
            }
        }
        if cat_tree_verify() {
            let want = self.cat_all_entries(keys, facts, cap)?;
            let have = cat_scan(store, None)?;
            assert!(
                cat_diff_grows(&have, want).0.is_empty(),
                "catalog tree: an incremental sync missed a changed entry"
            );
            assert_eq!(
                state.len(),
                keys.len(),
                "catalog tree: the synced state does not cover the tables"
            );
            for (k, st) in keys.iter().zip(facts) {
                assert!(
                    state.get(k) == Some(st),
                    "catalog tree: the synced state is not the tables' state"
                );
            }
        }
        Ok(CatSync {
            root: cat_root_page(store),
            maps,
            state,
            dir,
            dir_entries,
            grew,
        })
    }

    /// Install a loaded catalog tree in the snapshot the load built from it, which the tree then
    /// describes exactly.
    pub(crate) fn adopt_catalog_tree(&mut self, loaded: CatLoaded) {
        let maps = self.catalog_maps();
        let state = maps
            .tables
            .keys()
            .map(|k| {
                let st = loaded
                    .state
                    .get(&cat_key(CAT_GROUP_STATE, k))
                    .cloned()
                    .unwrap_or_default();
                (k.clone(), st)
            })
            .collect();
        self.cat_sync = Some(Arc::new(CatSync {
            root: cat_root_page(&loaded.store),
            maps,
            state: Arc::new(state),
            dir: Arc::new(TypeDirIndex::of_entries(&loaded.directory)),
            dir_entries: Arc::new(loaded.directory),
            grew: false,
        }));
        self.set_cat_store(loaded.store);
    }
}

/// Whether two catalogs' table definitions, composite types and domains — the objects whose entries
/// hold type references — are the same, so their type directories are. Type equality ignores a host
/// use's typmod and class, which the references record (host-types.md §8).
fn typed_objects_same(old: &CatalogMaps, new: &CatalogMaps) -> bool {
    let tables = Arc::ptr_eq(&old.tables, &new.tables)
        || old.tables.len() == new.tables.len()
            && new.tables.iter().all(|(k, t)| {
                old.tables.get(k).is_some_and(|o| {
                    o == t
                        && o.columns
                            .iter()
                            .zip(&t.columns)
                            .all(|(a, b)| a.ty.same_host_uses(&b.ty))
                })
            });
    let types = Arc::ptr_eq(&old.types, &new.types)
        || old.types.len() == new.types.len()
            && new.types.iter().all(|(k, ct)| {
                old.types.get(k).is_some_and(|o| {
                    o == ct
                        && o.fields
                            .iter()
                            .zip(&ct.fields)
                            .all(|(a, b)| a.ty.same_host_uses(&b.ty))
                })
            });
    let domains = Arc::ptr_eq(&old.domains, &new.domains)
        || old.domains.len() == new.domains.len()
            && new.domains.iter().all(|(k, d)| {
                old.domains
                    .get(k)
                    .is_some_and(|o| o == d && o.ty.same_host_uses(&d.ty))
            });
    tables && types && domains
}

/// Put the database entry with the body it already holds, dirtying its leaf and the path to it
/// (catalog-tree.md §7 decision 3). No entry is deleted, so the tree keeps its shape.
pub(crate) fn cat_touch(store: &mut TableStore) -> Result<()> {
    store.put_unstaged(vec![CAT_GROUP_DATABASE], vec![Value::Bytea(Vec::new())])
}

impl remap::DeferCtx {
    /// Deferral for the catalog tree (deferred-interior.md §9.4, catalog-tree.md §3.4). The commit
    /// edits the catalog tree after the other trees are allocated, since a state entry holds their
    /// roots, so it is planned then, by the same rules: a dirty catalog interior keeps its page under
    /// the retention rule, and an entry of the committed list whose catalog parent the commit
    /// retires is dropped. If the catalog's entries would take the list past its capacity, the
    /// catalog tree retains nothing in this commit: its dirty interiors are written fresh, and the
    /// other trees keep their plan.
    pub(crate) fn plan_catalog(&mut self, root: Option<&Arc<Node>>) {
        let mut kept = HashSet::new();
        let mut retain = HashSet::new();
        let mut adds = Vec::new();
        if let Some(root) = root {
            remap::plan_node(root, self.migrate, &mut kept, &mut retain, &mut adds);
        }
        let mut reached = HashSet::new();
        if !self.e0_parents.is_empty()
            && let Some(prev) = &self.cat_prev
        {
            remap::visit_retired(prev, &kept, &self.e0_parents, &mut reached);
        }
        let mut e = self.remap.clone();
        for p in &reached {
            if !retain.contains(p) {
                e.drop_parent(*p);
            }
        }
        let size = e.len() + adds.iter().filter(|(p, s)| !e.has(*p, *s)).count();
        if size > self.capacity {
            for p in &reached {
                self.remap.drop_parent(*p);
            }
            return;
        }
        self.remap = e;
        self.retain.extend(retain);
    }
}

/// The page [`cat_migrate`] should move: `m` when the next page the allocator would hand out is
/// below it, else 0. The migration page is defined against the committed free list, but a commit may
/// be barred from reusing it (a reader pins an older version, or a relaxed batch allows only its
/// floor's free pages); the node would then land at the top of the file and be moved again by every
/// commit. It consumes nothing.
pub(crate) fn cat_migrate_target(m: u32, alloc: &PageAlloc<'_>) -> u32 {
    if m == 0 {
        return 0;
    }
    let mut next = alloc.next;
    if alloc.reuse {
        for &p in &alloc.free[alloc.cursor..] {
            if alloc.allowed.is_none_or(|allowed| allowed.contains(&p)) {
                next = p;
                break;
            }
        }
    }
    if next < m { m } else { 0 }
}

/// Find the node at page `m` under `n`. An interior at `m` comes back as a dirty copy that replaces
/// no page, and each of its ancestors as a dirty copy that may still keep its page; a leaf at `m`
/// sets `leaf_lo` to its lower bound (`Some(None)`: unbounded) and nothing is copied.
fn cat_move(
    n: &Arc<Node>,
    lo: Option<&[u8]>,
    m: u32,
    leaf_lo: &mut Option<Option<Vec<u8>>>,
) -> Option<Arc<Node>> {
    if n.is_leaf() {
        if n.page_ref().page == m {
            *leaf_lo = Some(lo.map(<[u8]>::to_vec));
        }
        return None;
    }
    if n.page_ref().page == m {
        return Some(Node::new_interior_fresh(
            n.keys.to_vec(),
            n.children.clone(),
        ));
    }
    for (i, c) in n.children.iter().enumerate() {
        let child_lo = if i > 0 {
            Some(n.keys[i - 1].as_slice())
        } else {
            lo
        };
        match c {
            Child::OnDisk(p) => {
                if p.page == m {
                    *leaf_lo = Some(child_lo.map(<[u8]>::to_vec));
                    return None;
                }
            }
            Child::Resident(c) => {
                let r = cat_move(c, child_lo, m, leaf_lo);
                if leaf_lo.is_some() {
                    return None;
                }
                let Some(r) = r else { continue };
                let mut children = n.children.clone();
                children[i] = Child::Resident(r);
                return Some(Node::copy_with_children(n, children));
            }
        }
    }
    None
}

/// Make the commit write the catalog tree node at page `m` fresh (`m` is the migration page, the top
/// page of the file when it blocks trailing truncation; 0: none). The catalog tree is the last thing
/// every commit allocates, so its pages land at the top of the file, and a commit that changes no
/// catalog entry would otherwise leave them there. An interior is copied as a dirty node that
/// replaces no page; a leaf has its first entry put with the row it holds, which copies the leaf and
/// nothing in it. Each ancestor is a dirty copy that may still keep its page.
pub(crate) fn cat_migrate(store: &mut TableStore, m: u32) -> Result<()> {
    if m == 0 {
        return Ok(());
    }
    let Some(root) = store.tree_root().cloned() else {
        return Ok(());
    };
    let mut leaf_lo = None;
    if let Some(r) = cat_move(&root, None, m, &mut leaf_lo) {
        store.replace_tree_root(r);
        return Ok(());
    }
    let Some(lo) = leaf_lo else {
        return Ok(());
    };
    let b = KeyBound {
        lo_inc: lo.is_some(),
        lo,
        hi: None,
        hi_inc: false,
    };
    let mut first: Option<(Vec<u8>, Row)> = None;
    store.scan_range(&b, &mut |k, r| {
        first = Some((k.to_vec(), r.clone()));
        Ok(false)
    })?;
    match first {
        Some((key, row)) => store.put_unstaged(key, row),
        None => Ok(()),
    }
}

/// A loaded catalog tree: the loader's entry stream (every entry but the database and state
/// entries, in key order, each led by a kind byte and its name), its entry count, and each table's
/// state by its state key.
pub(crate) struct CatLoaded {
    pub(crate) store: TableStore,
    pub(crate) payload: Vec<u8>,
    pub(crate) items: usize,
    /// `ends[i]` is where entry `i` ends in `payload`: its decoder must stop exactly there.
    pub(crate) ends: Vec<usize>,
    pub(crate) state: HashMap<Vec<u8>, CatTableState>,
    /// The type directory's entries (group 10) in key order, which the loader resolves before any
    /// entry that references a type (format.md *Load*).
    pub(crate) directory: Vec<CatEntry>,
    /// The function entries (group 11, v76) in key order, installed once every type is.
    pub(crate) functions: Vec<CatEntry>,
    /// The operator, aggregate and cast entries (groups 12–14, v77) in key order, installed after
    /// the functions.
    pub(crate) definitions: Vec<CatEntry>,
}

/// Drop the catalog leaves under `n` from the pool: the load is the only reader of most of them
/// until an entry on one changes.
fn cat_drop_leaves(n: &Node, paging: &SharedPaging) {
    let page = n.page_ref().page;
    if page != 0 && n.is_leaf() {
        paging.invalidate(page);
    }
    for c in &n.children {
        match c {
            Child::OnDisk(p) => paging.invalidate(p.page),
            Child::Resident(c) => cat_drop_leaves(c, paging),
        }
    }
}

/// Read the catalog tree rooted at `root`.
pub(crate) fn load_catalog_tree(
    paging: &Arc<SharedPaging>,
    root: PageRef,
    remap: &RemapState,
) -> Result<CatLoaded> {
    let cap = paging.cap();
    let mut store = new_cat_store(cap, Some(paging));
    let skeleton = read_skeleton(paging, root, cat_shape(), remap)?;
    store.set_skeleton(Some(Arc::clone(&skeleton)), None);
    let entries = cat_scan(&store, None)?;
    cat_drop_leaves(&skeleton, paging);
    let mut out = CatLoaded {
        store,
        payload: Vec::new(),
        items: 0,
        ends: Vec::new(),
        state: HashMap::new(),
        directory: Vec::new(),
        functions: Vec::new(),
        definitions: Vec::new(),
    };
    // Each body is given back the fields its key carries, led by a kind byte (the entry stream the
    // loader's entry loop reads: 0 table, 1 type, 2 sequence, 3 collation, 4 statistics, 5 view,
    // 6 enum type). A
    // table definition stays without its roots (`decode_table_entry`); they come from its state
    // entry.
    let mut database = false;
    // The enum types (group 8) lead the entry stream, so every table and composite field that names
    // one resolves it (format.md *Enum-type entry*: loaded with the composite types).
    let (enums, rest): (Vec<CatEntry>, Vec<CatEntry>) = entries
        .into_iter()
        .partition(|e| e.key.first() == Some(&CAT_GROUP_ENUM));
    // The domains (group 9) follow the enums, before any type or table that names one (v58).
    let (domains, rest): (Vec<CatEntry>, Vec<CatEntry>) = rest
        .into_iter()
        .partition(|e| e.key.first() == Some(&CAT_GROUP_DOMAIN));
    // A statistics run shares one validated table name. Only reuse it
    // for the identical encoded prefix plus a five-byte suffix.
    let mut stats_prefix = Vec::new();
    let mut named = Vec::new();
    for e in enums.into_iter().chain(domains).chain(rest) {
        let (group, suffix) = if !stats_prefix.is_empty()
            && e.key.len() == stats_prefix.len() + 5
            && e.key.starts_with(&stats_prefix)
        {
            (CAT_GROUP_STATS, &e.key[stats_prefix.len()..])
        } else {
            let (group, name, suffix) = cat_split_key(&e.key)?;
            named.clear();
            push_string(&mut named, &name);
            stats_prefix.clear();
            if group == CAT_GROUP_STATS {
                stats_prefix.extend_from_slice(&e.key[..e.key.len() - 5]);
            }
            (group, suffix)
        };
        let body = e.body.expect("a scanned entry has a body");
        let p = &mut out.payload;
        match group {
            CAT_GROUP_DATABASE => {
                if !body.is_empty() {
                    return Err(corrupt("the catalog's database entry has a body"));
                }
                database = true;
                continue;
            }
            CAT_GROUP_STATE => {
                out.state
                    .insert(e.key.clone(), decode_cat_state(&body, cap)?);
                continue;
            }
            CAT_GROUP_TYPE_DIR => {
                out.directory.push(CatEntry::put(e.key, body));
                continue;
            }
            CAT_GROUP_FUNCTION => {
                out.functions.push(CatEntry::put(e.key, body));
                continue;
            }
            CAT_GROUP_OPERATOR | CAT_GROUP_AGGREGATE | CAT_GROUP_CAST => {
                out.definitions.push(CatEntry::put(e.key, body));
                continue;
            }
            CAT_GROUP_TYPE => {
                p.push(1);
                p.extend_from_slice(&named);
                p.extend_from_slice(&body);
            }
            CAT_GROUP_SEQUENCE => {
                p.push(2);
                p.extend_from_slice(&named);
                p.extend_from_slice(&body);
            }
            CAT_GROUP_COLLATION => {
                let Some((&flags, rest)) = body.split_first() else {
                    return Err(corrupt("empty collation entry"));
                };
                p.extend_from_slice(&[3, flags]);
                p.extend_from_slice(&named);
                p.extend_from_slice(rest);
            }
            CAT_GROUP_TABLE => {
                p.push(0);
                p.extend_from_slice(&named);
                p.extend_from_slice(&body);
            }
            CAT_GROUP_STATS => {
                let kind = suffix[2];
                if kind == 0 && (suffix[3] != 0 || suffix[4] != 0) {
                    return Err(corrupt("a statistics summary's item ordinal is not 0"));
                }
                p.extend_from_slice(&[4, kind]);
                p.extend_from_slice(&named);
                p.extend_from_slice(&suffix[..2]);
                if kind != 0 {
                    p.extend_from_slice(&suffix[3..5]);
                }
                p.extend_from_slice(&body);
            }
            CAT_GROUP_DOMAIN => {
                p.push(7);
                p.extend_from_slice(&named);
                p.extend_from_slice(&body);
            }
            CAT_GROUP_ENUM => {
                p.push(6);
                p.extend_from_slice(&named);
                p.extend_from_slice(&body);
            }
            _ => {
                // CAT_GROUP_VIEW: cat_split_key admits no other group.
                p.push(5);
                p.extend_from_slice(&named);
                p.extend_from_slice(&body);
            }
        }
        out.items += 1;
        out.ends.push(out.payload.len());
    }
    if !database {
        return Err(corrupt("the catalog tree has no database entry"));
    }
    Ok(out)
}

/// Split a catalog key (format.md *Catalog*, *Keys*) into its group, the name its `name_key` encodes
/// (empty for the database entry) and its suffix. A group above 14, a malformed or unterminated
/// `name_key`, a suffix of the wrong length for the group, or a name that is not valid UTF-8 is
/// corruption.
pub(crate) fn cat_split_key(key: &[u8]) -> Result<(u8, String, &[u8])> {
    let Some(&group) = key.first() else {
        return Err(corrupt("empty catalog key"));
    };
    if group > CAT_GROUP_MAX {
        return Err(corrupt("unknown catalog entry group"));
    }
    if group == CAT_GROUP_DATABASE {
        if key.len() != 1 {
            return Err(corrupt(
                "the catalog's database entry has a key longer than its group",
            ));
        }
        return Ok((group, String::new(), &[]));
    }
    let mut raw = Vec::new();
    let mut i = 1usize;
    loop {
        let Some(&b) = key.get(i) else {
            return Err(corrupt("unterminated catalog key"));
        };
        if b != 0 {
            raw.push(b);
            i += 1;
            continue;
        }
        match key.get(i + 1) {
            None => return Err(corrupt("unterminated catalog key")),
            Some(0x01) => {
                i += 2;
                break;
            }
            Some(0xFF) => {
                raw.push(0);
                i += 2;
            }
            Some(_) => return Err(corrupt("malformed catalog key")),
        }
    }
    let suffix = &key[i..];
    let want = if group == CAT_GROUP_STATS { 5 } else { 0 };
    if suffix.len() != want {
        return Err(corrupt(
            "a catalog key's suffix has the wrong length for its group",
        ));
    }
    let name =
        String::from_utf8(raw).map_err(|_| corrupt("a catalog entry's name is not valid UTF-8"))?;
    Ok((group, name, suffix))
}

/// What the integrity check learns from the stored catalog entries (integrity-check.md §3.1).
pub(crate) enum CatalogCheck {
    /// A table state entry does not decode.
    StateCorrupt(String),
    /// The state entries decode: each GiST index's root as its table's state entry records it, and
    /// why the stored entries are not the encoding of the snapshot's catalog (`None`: they are).
    Decoded {
        gist: HashMap<String, PageRef>,
        mismatch: Option<String>,
    },
}

/// Compare the stored catalog entries (in key order) with the encoding of `snap`'s catalog. The
/// GiST roots come from the stored state entries for an independent physical walk.
pub(crate) fn integrity_catalog(
    snap: &Snapshot,
    cap: Cap,
    stored: &[CatEntry],
) -> Result<CatalogCheck> {
    let mut stored_state: HashMap<&[u8], CatTableState> = HashMap::new();
    for e in stored {
        if e.key.first() == Some(&CAT_GROUP_STATE) {
            let body = e.body.as_deref().unwrap_or_default();
            match decode_cat_state(body, cap) {
                Ok(st) => stored_state.insert(&e.key, st),
                Err(e) => return Ok(CatalogCheck::StateCorrupt(e.message().to_owned())),
            };
        }
    }
    let mut tables = snap.catalog_and_stores();
    tables.sort_by(|a, b| a.0.cmp(b.0));
    let mut gist = HashMap::new();
    let mut keys = Vec::with_capacity(tables.len());
    let mut facts = Vec::with_capacity(tables.len());
    for (name, table, store) in &tables {
        let have = stored_state.get(cat_key(CAT_GROUP_STATE, name).as_slice());
        let mut index_roots = Vec::with_capacity(table.indexes.len());
        for (j, idx) in table.indexes.iter().enumerate() {
            let r = if idx.kind == IndexKind::Gist {
                let r = have
                    .and_then(|st| st.index_roots.get(j).copied())
                    .unwrap_or(PageRef::NONE);
                gist.insert(idx.name.clone(), r);
                r
            } else {
                snap.index_store(&idx.name)
                    .tree_root()
                    .map_or(PageRef::NONE, |n| n.page_ref())
            };
            index_roots.push(r);
        }
        keys.push(name.to_string());
        facts.push(CatTableState {
            root: store.tree_root().map_or(PageRef::NONE, |n| n.page_ref()),
            row_count: store.count().unwrap_or(0),
            index_roots,
        });
    }
    let want = match snap.cat_all_entries(&keys, &facts, cap) {
        Ok(want) => want,
        Err(e) if e.state() == SqlState::DataCorrupted => {
            return Ok(CatalogCheck::Decoded {
                gist,
                mismatch: Some(e.message().to_owned()),
            });
        }
        Err(e) => return Err(e),
    };
    let mismatch = (!cat_diff_grows(stored, want).0.is_empty())
        .then(|| "the stored catalog tree is not the encoding of the catalog".to_string());
    Ok(CatalogCheck::Decoded { gist, mismatch })
}

#[cfg(test)]
mod tests {
    use super::*;

    /// A catalog page at the migration page is moved only when the commit's next page is lower: with
    /// reuse held back, or every free page outside the pending batch's allowance, the move would
    /// land it at the top of the file again.
    #[test]
    fn cat_migrate_target_needs_a_lower_page() {
        const M: u32 = 9;
        let free = [3u32, 5];
        let none: HashSet<u32> = HashSet::new();
        let five: HashSet<u32> = [5].into_iter().collect();
        let alloc =
            |reuse: bool, cursor: usize, allowed: Option<&'static HashSet<u32>>| PageAlloc {
                exhausted: false,
                free: &[3, 5],
                cursor,
                next: 10,
                reuse,
                allowed,
                skipped: Vec::new(),
            };
        let none: &'static HashSet<u32> = Box::leak(Box::new(none));
        let five: &'static HashSet<u32> = Box::leak(Box::new(five));
        let cases = [
            ("a free page below", M, alloc(true, 0, None), M),
            ("reuse held back", M, alloc(false, 0, None), 0),
            ("no free page allowed", M, alloc(true, 0, Some(none)), 0),
            (
                "one allowed, after a skipped one",
                M,
                alloc(true, 0, Some(five)),
                M,
            ),
            (
                "the free pages already taken",
                M,
                alloc(true, free.len(), None),
                0,
            ),
            ("no migration page", 0, alloc(true, 0, None), 0),
        ];
        for (name, m, a, want) in cases {
            let cursor = a.cursor;
            assert_eq!(cat_migrate_target(m, &a), want, "{name}");
            assert!(
                a.cursor == cursor && a.next == 10 && a.skipped.is_empty(),
                "{name}: the check consumed a page"
            );
        }
    }

    /// `plan_catalog` on a catalog root interior (persisted at page 10) under which one leaf moved.
    /// With room in the list the root keeps its page and takes an entry; with none the catalog
    /// retains nothing and the entries its old root keyed are dropped, while another tree's entry
    /// is left alone.
    #[test]
    fn plan_catalog_retains_or_falls_back() {
        let on_disk = |page: u32| Child::OnDisk(PageRef::plain(page));
        let prev_root = Node::loaded_interior(
            vec![vec![5]],
            vec![on_disk(20), on_disk(21)],
            PageRef::plain(10),
        );
        // A dirty leaf in slot 0, under a dirty copy of the root that keeps the root's separators.
        let new_root = |same_keys: bool| {
            let dirty_leaf = Node::loaded(
                vec![vec![1]],
                vec![vec![Value::Bytea(Vec::new())]],
                vec![1],
                Vec::new(),
                PageRef::NONE,
            );
            let mut root = Node::copy_with_children(
                &prev_root,
                vec![Child::Resident(dirty_leaf), on_disk(21)],
            );
            Arc::get_mut(&mut root).unwrap().same_keys = same_keys;
            root
        };
        let ctx = |capacity: usize| {
            let mut e = RemapState::default();
            e.set(10, 1, PageRef::plain(21)); // the committed list: slot 1 of the old root moved earlier
            e.set(77, 0, PageRef::plain(78)); // another tree's entry
            let e0_parents = e.parents();
            remap::DeferCtx {
                remap: e,
                retain: HashSet::new(),
                retained: 0,
                retained_ids: Vec::new(),
                migrate: 0,
                capacity,
                cat_prev: Some(Arc::clone(&prev_root)),
                e0_parents,
            }
        };

        let mut d = ctx(3);
        d.plan_catalog(Some(&new_root(true)));
        assert!(
            d.retain.contains(&10) && d.remap.len() == 2 && d.remap.has(10, 1),
            "with room: retain {:?}, list {:?}",
            d.retain,
            d.remap
        );

        // (10,1) and (77,0) fill it; the new (10,0) does not fit.
        let mut d = ctx(2);
        d.plan_catalog(Some(&new_root(true)));
        assert!(
            d.retain.is_empty(),
            "without room the catalog retains nothing"
        );
        assert!(
            d.remap.len() == 1 && d.remap.has(77, 0),
            "without room the old root's entries go and the other tree's stays: {:?}",
            d.remap
        );

        // A root written fresh for another reason (its separators changed) retires the old root too.
        let mut d = ctx(3);
        d.plan_catalog(Some(&new_root(false)));
        assert!(
            d.retain.is_empty() && d.remap.len() == 1 && d.remap.has(77, 0),
            "a root written fresh: retain {:?}, list {:?}",
            d.retain,
            d.remap
        );
    }
}
