//! The committed-state snapshot's catalog accessors/mutators (mirrors impl/go snapshot.go): impl Snapshot
//! — table/index/composite-type/sequence/collation/GiST-tree lookup and put/remove, the writer's
//! copy-on-write clone(), dependency analysis, and composite-type validation. The Snapshot struct itself
//! stays in mod.rs with the other type definitions.

use super::*;

impl Snapshot {
    /// Refine candidate dirty domains without scanning rows or faulting pages. The transaction's
    /// clone keeps every unchanged tree root shared, including before the first durable commit.
    /// The relations whose row store differs from `base`'s (change-notifications.md §2.1): the
    /// unchanged-commit rule's store test, per relation, plus the relations created or dropped
    /// (a rename is both). Sorted by bytes.
    pub(crate) fn changed_relations(&self, base: &Snapshot) -> Vec<String> {
        let mut out: Vec<String> = Vec::new();
        for (name, store) in self.stores.iter() {
            let changed = base.stores.get(name).is_none_or(|old| {
                store.next_rowid() != old.next_rowid()
                    || match (store.tree_root(), old.tree_root()) {
                        (None, None) => false,
                        (Some(a), Some(b)) => !std::sync::Arc::ptr_eq(a, b),
                        _ => true,
                    }
            });
            if changed {
                out.push(name.clone());
            }
        }
        for name in base.stores.keys() {
            if !self.stores.contains_key(name) {
                out.push(name.clone());
            }
        }
        out.sort();
        out
    }

    /// The commit event of a change from `base` to this snapshot (change-notifications.md §2).
    pub(crate) fn pending_event(
        &self,
        database: &str,
        base: &Snapshot,
    ) -> crate::notify::PendingEvent {
        crate::notify::PendingEvent {
            database: database.to_string(),
            tables: self.changed_relations(base),
            schema_changed: self.cat_gen != base.cat_gen || self.seq_gen != base.seq_gen,
        }
    }

    pub(crate) fn changed_since(&self, base: &Snapshot) -> bool {
        fn stores_changed(
            stores: &HashMap<String, TableStore>,
            base: &HashMap<String, TableStore>,
        ) -> bool {
            stores.len() != base.len()
                || stores.iter().any(|(name, store)| {
                    base.get(name).is_none_or(|old| {
                        store.next_rowid() != old.next_rowid()
                            || match (store.tree_root(), old.tree_root()) {
                                (None, None) => false,
                                (Some(a), Some(b)) => !std::sync::Arc::ptr_eq(a, b),
                                _ => true,
                            }
                    })
                })
        }
        self.cat_gen != base.cat_gen
            || self.data_gen != base.data_gen
            || self.default_collation != base.default_collation
            || stores_changed(&self.stores, &base.stores)
            || stores_changed(&self.index_stores, &base.index_stores)
    }

    /// Exact relation revision used only for prepared-plan cache validation (estimator.md §6).
    pub(crate) fn estimator_revision(&self, name: &str) -> std::sync::Arc<EstimatorRevision> {
        let key = name.to_string();
        self.estimator_revision_by_key(&key)
    }

    pub(crate) fn estimator_revision_by_key(&self, key: &str) -> std::sync::Arc<EstimatorRevision> {
        self.estimator_revisions
            .get(key)
            .cloned()
            .unwrap_or_else(|| self.estimator_base_revision.clone())
    }

    /// Replace one relation's transactional revision token. The top-level statement tracker
    /// de-duplicates calls, so data-modifying CTEs still advance a relation exactly once.
    pub(crate) fn bump_estimator_revision(&mut self, name: &str) {
        std::sync::Arc::make_mut(&mut self.estimator_revisions).insert(
            name.to_string(),
            std::sync::Arc::new(EstimatorRevision::default()),
        );
    }

    pub(crate) fn column_statistics(
        &self,
        table: &str,
        column: usize,
    ) -> Option<&ColumnStatistics> {
        self.statistics
            .get(table)
            .and_then(|columns| columns.get(&column))
            .map(|statistics| &**statistics)
    }

    pub(crate) fn column_statistics_mut(
        &mut self,
        table: &str,
        column: usize,
    ) -> Option<&mut ColumnStatistics> {
        std::sync::Arc::make_mut(&mut self.statistics)
            .get_mut(table)
            .and_then(|columns| columns.get_mut(&column))
            .map(std::sync::Arc::make_mut)
    }

    pub(crate) fn statistics_sorted(&self) -> Vec<(&str, usize, &ColumnStatistics)> {
        let mut out = Vec::new();
        for (table, columns) in self.statistics.iter() {
            for (column, statistics) in columns {
                out.push((table.as_str(), *column, &**statistics));
            }
        }
        out.sort_by(|a, b| a.0.cmp(b.0).then_with(|| a.1.cmp(&b.1)));
        out
    }

    pub(crate) fn put_column_statistics(
        &mut self,
        table: &str,
        column: usize,
        statistics: ColumnStatistics,
    ) {
        self.data_gen += 1;
        let all = std::sync::Arc::make_mut(&mut self.statistics);
        all.entry(table.to_string())
            .or_default()
            .insert(column, std::sync::Arc::new(statistics));
    }

    /// One column's shared facts, for the catalog tree's sync.
    pub(crate) fn column_statistics_shared(
        &self,
        table: &str,
        column: usize,
    ) -> Option<&std::sync::Arc<ColumnStatistics>> {
        self.statistics
            .get(table)
            .and_then(|columns| columns.get(&column))
    }

    /// The snapshot's catalog objects, each map shared (format.rs `catalog_tree`).
    pub(crate) fn catalog_maps(&self) -> CatalogMaps {
        CatalogMaps {
            tables: std::sync::Arc::clone(&self.tables),
            types: std::sync::Arc::clone(&self.types),
            enums: std::sync::Arc::clone(&self.enums),
            domains: std::sync::Arc::clone(&self.domains),
            sequences: std::sync::Arc::clone(&self.sequences),
            views: std::sync::Arc::clone(&self.views),
            functions: std::sync::Arc::clone(&self.functions),
            operators: std::sync::Arc::clone(&self.operators),
            aggregates: std::sync::Arc::clone(&self.aggregates),
            casts: std::sync::Arc::clone(&self.casts),
            collations: std::sync::Arc::clone(&self.collations),
            statistics: std::sync::Arc::clone(&self.statistics),
            default_collation: self.default_collation.clone(),
        }
    }

    /// The snapshot's catalog tree (format.md *Catalog*), one of its stores under
    /// [`CAT_STORE_KEY`](crate::format::CAT_STORE_KEY); `None` before its first commit or load.
    pub(crate) fn cat_store(&self) -> Option<&TableStore> {
        self.stores.get(crate::format::CAT_STORE_KEY)
    }

    /// Install the catalog tree a commit edited or a load read.
    pub(crate) fn set_cat_store(&mut self, store: TableStore) {
        std::sync::Arc::make_mut(&mut self.stores)
            .insert(crate::format::CAT_STORE_KEY.to_string(), store);
    }

    pub(crate) fn mark_statistics_stale(&mut self, table: &str) {
        self.data_gen += 1;
        // A fact is replaced, never mutated in place, and only when it is not stale already: the
        // catalog tree's sync then finds the columns whose entries changed by identity.
        if !self
            .statistics
            .get(table)
            .is_some_and(|columns| columns.values().any(|statistics| !statistics.stale))
        {
            return;
        }
        let all = std::sync::Arc::make_mut(&mut self.statistics);
        if let Some(columns) = all.get_mut(table) {
            for statistics in columns.values_mut() {
                if !statistics.stale {
                    let mut stale = (**statistics).clone();
                    stale.stale = true;
                    *statistics = std::sync::Arc::new(stale);
                }
            }
        }
    }

    pub(crate) fn clear_statistics(&mut self, table: &str) {
        self.data_gen += 1;
        std::sync::Arc::make_mut(&mut self.statistics).remove(table);
    }

    pub(crate) fn clear_column_statistics(&mut self, table: &str, column: usize) {
        self.data_gen += 1;
        let key = table.to_string();
        let all = std::sync::Arc::make_mut(&mut self.statistics);
        if let Some(columns) = all.get_mut(&key) {
            columns.remove(&column);
            if columns.is_empty() {
                all.remove(&key);
            }
        }
    }

    /// Look up a table definition by exact name.
    pub fn table(&self, name: &str) -> Option<&Table> {
        self.tables.get(name)
    }

    pub(crate) fn table_by_key(&self, key: &str) -> Option<&Table> {
        self.tables.get(key)
    }

    /// How many tables the snapshot holds.
    pub(crate) fn table_count(&self) -> usize {
        self.tables.len()
    }

    /// The canonical name of every table in this snapshot, sorted ascending by exact name (the
    /// catalog's standing order — no map-iteration order may leak, CLAUDE.md §8). Secondary indexes
    /// are not tables and are excluded (api.md §6).
    pub fn table_names(&self) -> Vec<String> {
        let mut named: Vec<(&str, &str)> = self
            .tables
            .iter()
            .map(|(key, t)| (key.as_str(), t.name.as_str()))
            .collect();
        named.sort_by(|a, b| a.0.cmp(b.0));
        named
            .into_iter()
            .map(|(_, name)| name.to_string())
            .collect()
    }

    /// All tables in ascending name byte order — a deterministic order with no map-iteration
    /// leak (CLAUDE.md §8); the jed_tables / jed_columns generation order
    /// (spec/design/introspection.md §5).
    pub(crate) fn tables_sorted(&self) -> Vec<&Table> {
        let mut keys: Vec<&String> = self.tables.keys().collect();
        keys.sort();
        keys.into_iter().map(|k| &self.tables[k]).collect()
    }

    /// Look up a composite type definition by exact name.
    pub fn composite_type(&self, name: &str) -> Option<&CompositeType> {
        self.types.get(name)
    }

    /// Resolve a catalog [`Type`] to its self-contained [`ColType`] against this snapshot's composite
    /// definitions (spec/design/composite.md §4). Used by the DDL keyable-type gate to test a
    /// composite column's recursive key-encodability (encoding.md §2.15) without touching a store.
    pub(crate) fn resolve_col_type(&self, ty: &Type) -> ColType {
        crate::catalog::resolve_col_type(ty, &self.types, &self.enums)
    }

    /// A table column's resolved **stored** type ([`crate::catalog::store_col_type`]) against this
    /// snapshot's type catalog.
    pub(crate) fn store_col_type(&self, col: &Column) -> ColType {
        crate::catalog::store_col_type(col, &self.types, &self.enums)
    }

    /// Look up an enum type definition by exact name (spec/design/enum.md).
    pub fn enum_type(&self, name: &str) -> Option<&std::sync::Arc<crate::catalog::EnumType>> {
        self.enums.get(name)
    }

    /// The user-defined type (composite or enum) named `name` (exact), as a catalog [`Type`] — the
    /// shared type namespace (composite.md §1, enum.md §1).
    pub(crate) fn user_type(&self, name: &str) -> Option<Type> {
        // A registered host type is found before the database's own types (host-types.md §2).
        if let Some(e) = self.env.functions().hosts.host_type(name) {
            return Some(Type::Host(crate::host_type::HostTypeRef::of_entry(e)));
        }
        if let Some(ct) = self.types.get(name) {
            return Some(Type::Composite(crate::types::CompositeRef {
                name: ct.name.clone(),
            }));
        }
        self.enums.get(name).map(|e| {
            Type::Enum(crate::types::EnumRef {
                name: e.name.clone(),
            })
        })
    }

    /// The domain named `name` (exact), if any (spec/design/domain.md).
    pub(crate) fn domain(&self, name: &str) -> Option<&crate::catalog::DomainType> {
        self.domains.get(name)
    }

    /// Whether any user-defined type (composite, enum, or domain) is named `name` — the shared
    /// type namespace.
    pub(crate) fn type_name_taken(&self, name: &str) -> bool {
        self.user_type(name).is_some() || self.domains.contains_key(name)
    }

    /// Register (or replace, for `ALTER DOMAIN`) a domain. A schema change.
    pub(crate) fn put_domain(&mut self, d: crate::catalog::DomainType) {
        self.bump_cat_gen();
        std::sync::Arc::make_mut(&mut self.domains).insert(d.name.clone(), d);
    }

    /// Remove a domain (DROP DOMAIN). The caller has checked there are no dependents.
    pub(crate) fn remove_domain(&mut self, key: &str) {
        self.bump_cat_gen();
        std::sync::Arc::make_mut(&mut self.domains).remove(key);
    }

    /// All domains in ascending name byte order (no map-iteration leak, CLAUDE.md §8).
    pub(crate) fn domains_sorted(&self) -> Vec<&crate::catalog::DomainType> {
        let mut keys: Vec<&String> = self.domains.keys().collect();
        keys.sort();
        keys.into_iter().map(|k| &self.domains[k]).collect()
    }

    /// The shared domain map (the catalog writer and the loader's validation).
    pub(crate) fn domain_map(&self) -> &HashMap<String, crate::catalog::DomainType> {
        &self.domains
    }

    /// Register (or replace, for `ADD VALUE`) an enum type. A schema change: bumps the catalog
    /// generation, so cached plans re-resolve against the new label table.
    pub(crate) fn put_enum(&mut self, ty: crate::catalog::EnumType) {
        self.bump_cat_gen();
        std::sync::Arc::make_mut(&mut self.enums).insert(ty.name.clone(), std::sync::Arc::new(ty));
    }

    /// Remove an enum type (DROP TYPE). The caller has checked there are no dependents.
    pub(crate) fn remove_enum(&mut self, key: &str) {
        self.bump_cat_gen();
        std::sync::Arc::make_mut(&mut self.enums).remove(key);
    }

    /// All enum types in ascending name byte order (no map-iteration leak, CLAUDE.md §8).
    pub(crate) fn enum_types_sorted(&self) -> Vec<&std::sync::Arc<crate::catalog::EnumType>> {
        let mut keys: Vec<&String> = self.enums.keys().collect();
        keys.sort();
        keys.into_iter().map(|k| &self.enums[k]).collect()
    }

    /// Re-resolve the stored column types of every table whose columns mention the enum `name`
    /// (directly, as an array element, or inside a composite field) against this snapshot's type
    /// catalog — after `ALTER TYPE … ADD VALUE` replaced the label table, so the value codec knows
    /// the new label (spec/design/enum.md §3). `types` / `enums` are the main domain's type
    /// catalog (a temp domain resolves against it). No row or key changes.
    pub(crate) fn refresh_enum_columns(
        &mut self,
        name: &str,
        types: &HashMap<String, CompositeType>,
        enums: &crate::catalog::EnumMap,
    ) {
        let mut keys: Vec<String> = self
            .stores
            .iter()
            .filter(|(k, st)| {
                self.tables.contains_key(*k) && st.col_types().iter().any(|c| c.mentions_enum(name))
            })
            .map(|(k, _)| k.clone())
            .collect();
        keys.sort();
        if keys.is_empty() {
            return;
        }
        self.bump_cat_gen();
        for k in keys {
            let col_types: Vec<ColType> = self.tables[&k]
                .columns
                .iter()
                .map(|c| crate::catalog::store_col_type(c, types, enums))
                .collect();
            let pk = self.tables[&k].pk.clone();
            std::sync::Arc::make_mut(&mut self.stores)
                .get_mut(&k)
                .expect("a table has a store")
                .replace_col_types(col_types, &pk);
        }
    }

    /// Advance the catalog generation — called by every schema mutator (see `cat_gen`). A SELECT
    /// plan cached against a prior generation is thereby invalidated on the next execute.
    pub(crate) fn bump_cat_gen(&mut self) {
        self.cat_gen += 1;
        self.fn_reg = FnRegCell::default();
    }

    /// Bind this snapshot's NEW stores to a per-domain `MemoryBlockStore` paging context (the temp seam
    /// — spec/design/temp-tables.md §6, attached-databases.md §6). Set on a host-attached in-memory
    /// database's committed root at attach time (shared.rs) so its tables/indexes ride the same pager +
    /// packed-leaf path as an in-memory database. NEVER serialized (an attachment snapshot never is).
    pub(crate) fn set_store_paging(&mut self, paging: std::sync::Arc<crate::paging::SharedPaging>) {
        self.store_paging = Some(paging);
    }

    /// An empty snapshot over the handle's environment `env` (spec/design/environment.md) — a fresh
    /// session temp domain or an attached in-memory database.
    pub(crate) fn with_environment(env: crate::environment::Environment) -> Snapshot {
        Snapshot {
            env,
            ..Snapshot::default()
        }
    }

    /// Register a composite type (CREATE TYPE). The exact name is the key. The caller has
    /// already resolved field types and checked for a duplicate.
    pub(crate) fn put_type(&mut self, ty: CompositeType) {
        self.bump_cat_gen();
        std::sync::Arc::make_mut(&mut self.types).insert(ty.name.to_string(), ty);
    }

    /// Remove a composite type (DROP TYPE). The caller has checked there are no dependents.
    pub(crate) fn remove_type(&mut self, key: &str) {
        self.bump_cat_gen();
        std::sync::Arc::make_mut(&mut self.types).remove(key);
    }

    /// All composite types in ascending name byte order — the on-disk emission order
    /// (spec/fileformat/format.md) and a deterministic order with no hash-iteration leak (§8).
    pub(crate) fn composite_types_sorted(&self) -> Vec<&CompositeType> {
        let mut keys: Vec<&String> = self.types.keys().collect();
        keys.sort();
        keys.into_iter().map(|k| &self.types[k]).collect()
    }

    /// Look up a sequence by exact name.
    pub fn sequence(&self, name: &str) -> Option<&SequenceDef> {
        self.sequences.get(name)
    }

    /// Register a sequence (CREATE SEQUENCE). The exact name is the key. The caller has already
    /// validated the option set and checked the relation namespace for a collision.
    /// A new sequence or a changed definition bumps the sequence-definition generation; a counter-only
    /// update (`last_value`/`is_called`) does not (change-notifications.md §2.1).
    pub(crate) fn put_sequence(&mut self, seq: SequenceDef) {
        self.data_gen += 1;
        let redefined = match self.sequences.get(seq.name.as_str()) {
            None => true,
            Some(old) => {
                old.increment != seq.increment
                    || old.min_value != seq.min_value
                    || old.max_value != seq.max_value
                    || old.start != seq.start
                    || old.cache != seq.cache
                    || old.cycle != seq.cycle
                    || old.owned_by != seq.owned_by
            }
        };
        if redefined {
            self.seq_gen += 1;
        }
        std::sync::Arc::make_mut(&mut self.sequences).insert(seq.name.to_string(), seq);
    }

    /// Remove a sequence (DROP SEQUENCE). The caller has checked it exists.
    pub(crate) fn remove_sequence(&mut self, key: &str) {
        self.data_gen += 1;
        self.seq_gen += 1;
        std::sync::Arc::make_mut(&mut self.sequences).remove(key);
    }

    /// Look up a view by exact name (spec/design/views.md).
    pub fn view(&self, name: &str) -> Option<&ViewDef> {
        self.views.get(name)
    }

    /// Register (or replace, for a rewrite) a view. A schema change: bumps the catalog generation,
    /// which also marks the main domain changed for commit.
    pub(crate) fn put_view(&mut self, view: ViewDef) {
        self.bump_cat_gen();
        std::sync::Arc::make_mut(&mut self.views).insert(view.name.clone(), view);
    }

    /// Remove a view (DROP VIEW). The caller has checked it exists and has no dependent.
    pub(crate) fn remove_view(&mut self, key: &str) {
        self.bump_cat_gen();
        std::sync::Arc::make_mut(&mut self.views).remove(key);
    }

    /// Every view in ascending name byte order (no map-iteration leak, CLAUDE.md §8): the catalog
    /// emission order and the `jed_views` generation order.
    pub(crate) fn views_sorted(&self) -> Vec<&ViewDef> {
        let mut keys: Vec<&String> = self.views.keys().collect();
        keys.sort();
        keys.into_iter().map(|k| &self.views[k]).collect()
    }

    /// The views that depend on the table or view `name` of the given kind, in name byte order
    /// (spec/design/views.md §6).
    pub(crate) fn views_depending_on(&self, kind: ViewDepKind, name: &str) -> Vec<&ViewDef> {
        self.views_sorted()
            .into_iter()
            .filter(|v| v.deps.iter().any(|d| d.kind == kind && d.name == name))
            .collect()
    }

    /// The views a `CASCADE` drop removes (spec/design/views.md §6): the `seeds` and every view
    /// that depends on one of them, transitively.
    pub(crate) fn view_drop_closure(
        &self,
        seeds: impl IntoIterator<Item = String>,
    ) -> std::collections::BTreeSet<String> {
        let mut closure: std::collections::BTreeSet<String> = seeds.into_iter().collect();
        loop {
            let added: Vec<String> = self
                .views_sorted()
                .into_iter()
                .filter(|v| {
                    !closure.contains(&v.name)
                        && v.deps
                            .iter()
                            .any(|d| d.kind == ViewDepKind::View && closure.contains(&d.name))
                })
                .map(|v| v.name.clone())
                .collect();
            if added.is_empty() {
                return closure;
            }
            closure.extend(added);
        }
    }

    /// Resolve a collation name for USE — query resolution and key encoding (spec/design/collation.md
    /// §2/§9). The collations the database has resolved (a cache populated on open from the file's
    /// reference entries, carrying their version pin) first, then the loaded set of the handle's
    /// environment (spec/design/environment.md). `None` ⇒ neither has it (the resolver raises 42704). `C` is handled
    /// by the caller (built-in). This is the reference-only read path: a collation is never baked into
    /// the file — the file references it by name and the table comes from a loaded bundle.
    pub(crate) fn resolve_collation(&self, name: &str) -> Option<std::sync::Arc<Collation>> {
        self.collations
            .get(name)
            .cloned()
            .or_else(|| self.env.collation(name))
    }

    /// Record a collation resolved from a file reference entry on open (its file metadata + the
    /// vendored table), keyed by name, so later resolution preserves the file's version pin.
    pub(crate) fn put_collation(&mut self, coll: std::sync::Arc<Collation>) {
        std::sync::Arc::make_mut(&mut self.collations).insert(coll.name.clone(), coll);
    }

    /// The slice-2d version-skew verdict for a referenced collation (spec/design/collation.md §12):
    /// `Some((file_unicode, file_cldr, loaded_unicode, loaded_cldr))` if this database's keys were
    /// built under a different `(unicode, cldr)` than the loaded bundle provides — the object that
    /// uses it is read-only (`XX002` on write). `None` ⇒ `Full` (same version, or this collation has
    /// no catalog-local file pin so it is freshly the loaded version — an in-memory-only database).
    /// A pure comparison of the file pin already in the catalog (§5) vs the environment's loaded set;
    /// the loaded table is present post-open (open refuses an absent reference), so a missing loaded
    /// table is not skew. The `Snapshot`-level wiring of `Environment::version_skew`.
    pub(crate) fn collation_skew(&self, name: &str) -> Option<(String, String, String, String)> {
        let cat = self.collations.get(name)?;
        self.env
            .version_skew(name, &cat.unicode_version, &cat.cldr_version)
            .map(|(lu, lc)| {
                (
                    cat.unicode_version.clone(),
                    cat.cldr_version.clone(),
                    lu,
                    lc,
                )
            })
    }

    /// The collations the database **schema references** — every column's frozen collation plus the
    /// per-database default — resolved (catalog-local set, then the binary's vendored set) and sorted
    /// by exact name. Under the reference-only model (spec/design/collation.md §2/§5) these, not an
    /// imported set, are what earn a metadata entry on disk: a collation is recorded because the
    /// schema uses it, regardless of whether it was ever passed to a (now-removed) import call. `C`
    /// columns (`collation == None`) reference nothing. A referenced name this build does not vendor
    /// is a bug surfaced here (the precursor to the slice-2d open-time verdict).
    pub(crate) fn referenced_collations(&self) -> Result<Vec<std::sync::Arc<Collation>>> {
        let mut names: std::collections::BTreeSet<String> = std::collections::BTreeSet::new();
        for t in self.tables.values() {
            for col in &t.columns {
                if let Some(n) = &col.collation {
                    names.insert(n.clone());
                }
            }
        }
        if let Some(d) = &self.default_collation {
            names.insert(d.clone());
        }
        names
            .into_iter()
            .map(|name| {
                self.resolve_collation(&name).ok_or_else(|| {
                    EngineError::new(
                        SqlState::UndefinedObject,
                        format!(
                            "collation \"{name}\" referenced by the schema is not provided by a loaded bundle"
                        ),
                    )
                })
            })
            .collect()
    }

    /// The REINDEX / COLLATION UPGRADE migration (spec/design/collation.md §12): rebuild every
    /// collated key stored under a version-**skewed** collation against the **loaded** table and
    /// advance that collation's pin to the loaded version — clearing the skew so the affected tables
    /// are read-write again and their collated indexes regain pushdown (a `Full` index,
    /// encoding.md §2.12). Returns the number of collations re-pinned (`0` ⇒ nothing was skewed, a
    /// no-op).
    ///
    /// **Whole-database, per-collation pin.** The pin is **one entry per collation NAME** (§5), so a
    /// collation's pin may advance only once **every** key under it (across all tables) is rebuilt —
    /// else a not-yet-rebuilt table would falsely read as `Full` (silent corruption). This rebuilds
    /// all skewed collations' keys and re-pins them together; the caller swaps the result in atomically
    /// (one root publish). Adoption is **explicit** — never automatic on open (§12).
    ///
    /// `resolve_collation` already yields the loaded table data (the file entry carries the file
    /// *pin* but the loaded singles/contractions — `decode_collation_entry`), so re-encoding a key
    /// produces **loaded-version** sort keys; the re-pin only realigns the version label.
    pub(crate) fn upgrade_collations(&mut self, page_size: u32) -> Result<usize> {
        // 1. The skewed set: referenced collations whose file pin differs from the loaded version.
        let skewed: std::collections::BTreeSet<String> = self
            .referenced_collations()?
            .into_iter()
            .filter(|c| self.collation_skew(&c.name).is_some())
            .map(|c| c.name.clone())
            .collect();
        if skewed.is_empty() {
            return Ok(0);
        }
        let is_skewed = |coll: &Option<String>| coll.as_ref().is_some_and(|n| skewed.contains(n));

        // 2. Rebuild each affected table's collated trees under the loaded collations. Sorted table
        // order so no HashMap iteration order leaks (CLAUDE.md §8); the per-table rebuilds are
        // independent and the re-pin is order-free, so the result is order-invariant regardless, but
        // the sort keeps it manifestly so.
        let mut table_keys: Vec<String> = self.tables.keys().cloned().collect();
        table_keys.sort();
        for key in table_keys {
            let table = self
                .tables
                .get(&key)
                .expect("table key from this map")
                .clone();
            // A collated PK key is re-encoded ⇒ every row's storage key moves ⇒ a full table rewrite,
            // and since an index entry carries the storage key as its suffix (indexes.md §3) every
            // index of the table must be rebuilt too. Otherwise only the indexes whose own key
            // columns use a skewed collation are rebuilt (the table store keeps its keys). A skewed
            // collation used ONLY by a non-key column needs no rebuild — values are version-independent.
            let pk_skewed = table
                .pk
                .iter()
                .any(|&i| is_skewed(&table.columns[i].collation));
            let indexes: Vec<IndexDef> = table
                .indexes
                .iter()
                .filter(|idx| {
                    pk_skewed
                        || idx.column_ordinals().is_some_and(|cols| {
                            cols.iter().any(|&c| is_skewed(&table.columns[c].collation))
                        })
                })
                .cloned()
                .collect();
            for (column, definition) in table.columns.iter().enumerate() {
                if is_skewed(&definition.collation) {
                    self.clear_column_statistics(&key, column);
                }
            }
            if !pk_skewed && indexes.is_empty() {
                continue;
            }
            // The per-column collations resolved against the LOADED set (the table data is loaded;
            // only the pin label is the file version) — what re-encodes each key to the loaded version.
            let colls: Vec<Option<std::sync::Arc<Collation>>> = table
                .columns
                .iter()
                .map(|c| c.collation.as_ref().and_then(|n| self.resolve_collation(n)))
                .collect();
            let pk: Vec<(usize, Type)> = table
                .pk
                .iter()
                .map(|&i| (i, table.columns[i].ty.clone()))
                .collect();
            // The resolved column types (parallel to `table.columns`) — the vehicle a composite
            // PK/index key encoder needs (encoding.md §2.15) when re-keying under a loaded collation.
            let col_types: Vec<ColType> = self.store(&key).col_types().to_vec();
            // Read every (storage key, row) pair, fully materialized (a spilled non-key value must
            // survive a table rewrite). A collated key column never spills (§2.12 narrowing b), so
            // the keys are always inline.
            let mut entries: Vec<(Vec<u8>, Row)> = {
                let store = self.store(&key);
                let mut es = store.iter_entries()?;
                for (_, row) in &mut es {
                    store.resolve_all(row)?;
                }
                es
            };
            // The NEW storage key per row: re-encoded under the loaded collation if the PK moved,
            // else the existing key (unchanged — includes a synthetic rowid table, which has no PK).
            for (k, row) in &mut entries {
                if pk_skewed {
                    *k = encode_pk_key(&pk, &col_types, &colls, row)?;
                }
            }
            // 2a. Re-key the table store (fresh empty store via `put_table`, then re-insert).
            if pk_skewed {
                self.put_table(table.clone(), page_size);
                for (k, row) in &entries {
                    self.store_mut(&key).insert(k.clone(), row.clone())?;
                }
            }
            // 2b. Rebuild each affected index store from the (re-keyed) rows.
            let cap = self.cap_for(page_size);
            for def in &indexes {
                // The realign runs on a Snapshot with no Engine to evaluate an expression key; an
                // expression index is C-collated so its keys never change on a collation upgrade,
                // but a pk_skewed re-key moves its suffix — that (rare) rebuild is unsupported here
                // (0A000; drop the expression index, upgrade, recreate — indexes.md §7). A PARTIAL
                // index likewise needs the Engine to evaluate its predicate per row, so the realign
                // bails the same way (indexes.md §9).
                if def.column_ordinals().is_none() {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        "collation upgrade of a table with an expression index is not supported yet"
                            .to_string(),
                    ));
                }
                if def.predicate.is_some() {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        "collation upgrade of a table with a partial index is not supported yet"
                            .to_string(),
                    ));
                }
                let mut ekeys: Vec<(Vec<u8>, usize)> = Vec::new();
                for (k, row) in &entries {
                    ekeys.extend(
                        index_entry_keys_columns(&table.columns, &col_types, &colls, def, k, row)?
                            .into_iter()
                            .map(|ek| (ek, k.len())),
                    );
                }
                ekeys.sort_unstable();
                let mut fresh = TableStore::new(cap, Vec::new());
                index_build_insert(&mut fresh, def.kind, ekeys)?;
                self.put_index_store(def.name.to_string(), fresh);
            }
        }

        // 3. Advance each skewed collation's pin to the loaded version (realign the label to the
        // table data already in use). `referenced_collations` then resolves the advanced pin and the
        // commit persists it; `collation_skew` now returns `None` (Full) for each.
        for name in &skewed {
            if let Some(loaded) = self.env.collation(name) {
                self.put_collation(loaded);
            }
        }
        // A prepared DML plan may retain resolved collation identities even when the skewed
        // collation appears only on a non-key column (and therefore caused no `put_table` rebuild
        // above). The host migration is one catalog mutation for cache invalidation purposes.
        self.bump_cat_gen();
        Ok(skewed.len())
    }

    /// The per-database default collation name, or `None` for `C` (spec/design/collation.md §1).
    pub(crate) fn default_collation(&self) -> Option<&str> {
        self.default_collation.as_deref()
    }

    /// Set the per-database default collation (`db.set_default_collation`). `None` ⇒ `C`. The caller
    /// has validated the name is loaded.
    pub(crate) fn set_default_collation(&mut self, name: Option<String>) {
        self.default_collation = name;
    }

    /// All sequences in ascending name byte order — the on-disk emission order
    /// (spec/fileformat/format.md) and a deterministic order with no hash-iteration leak (§8).
    pub(crate) fn sequences_sorted(&self) -> Vec<&SequenceDef> {
        let mut keys: Vec<&String> = self.sequences.keys().collect();
        keys.sort();
        keys.into_iter().map(|k| &self.sequences[k]).collect()
    }

    /// The exact keys of every sequence **owned by** the table `name` (exact name) — the
    /// `serial`-created sequences `DROP TABLE` must auto-drop (spec/design/sequences.md §12). Returned
    /// in ascending key order so the auto-drop is deterministic (no hash-iteration leak, §8).
    pub(crate) fn sequences_owned_by(&self, name: &str) -> Vec<String> {
        let mut keys: Vec<String> = self
            .sequences
            .iter()
            .filter(|(_, s)| s.owned_by.as_ref().is_some_and(|o| o.table == name))
            .map(|(k, _)| k.clone())
            .collect();
        keys.sort();
        keys
    }

    /// A column (of a table, then of a view) whose expression `DEFAULT` names sequence `seq` in a
    /// constant `nextval` / `currval` / `setval` argument — the dependency PostgreSQL records by
    /// reading the constant as a `regclass`, which makes `DROP SEQUENCE` 2BP01 (sequences.md §1).
    /// Returns the first such column's description for the error message, scanning tables then
    /// views in name byte order and columns in ordinal order (CLAUDE.md §8).
    pub(crate) fn sequence_default_dependent(&self, seq: &str) -> Option<String> {
        let mut table_keys: Vec<&String> = self.tables.keys().collect();
        table_keys.sort();
        for tk in table_keys {
            let t = &self.tables[tk];
            for c in &t.columns {
                if c.default_expr
                    .as_ref()
                    .is_some_and(|d| expr_text_names_sequence(&d.expr_text, seq))
                {
                    return Some(format!(
                        "default value for column {} of table {}",
                        c.name, t.name
                    ));
                }
            }
        }
        let mut view_keys: Vec<&String> = self.views.keys().collect();
        view_keys.sort();
        for vk in view_keys {
            let v = &self.views[vk];
            for (i, d) in v.defaults.iter().enumerate() {
                if d.as_ref()
                    .is_some_and(|d| expr_text_names_sequence(&d.expr_text, seq))
                {
                    return Some(format!(
                        "default value for column {} of view {}",
                        v.columns[i], v.name
                    ));
                }
            }
        }
        None
    }

    /// Whether any table column or composite-type field still references the composite type
    /// `name` (exact name) — the `DROP TYPE ... RESTRICT` dependency check (2BP01). Returns
    /// the first dependent's description for the error detail, or `None` if there are no dependents.
    pub(crate) fn composite_dependent(&self, name: &str) -> Option<String> {
        let key = name.to_string();
        // `composite_ref` looks through one array level, so an `addr[]` column / field counts as a
        // dependent of `addr` exactly as a bare `addr` one does (spec/design/array.md §12).
        // Scanned in name byte order so the reported dependent is deterministic (CLAUDE.md §8).
        let mut tkeys: Vec<&String> = self.tables.keys().collect();
        tkeys.sort();
        for tk in tkeys {
            let t = &self.tables[tk];
            for c in &t.columns {
                if c.ty.user_type_name() == Some(key.as_str()) {
                    return Some(format!("column {} of table {}", c.name, t.name));
                }
            }
        }
        for ct in self.composite_types_sorted() {
            for f in &ct.fields {
                if f.ty.user_type_name() == Some(key.as_str()) {
                    return Some(format!("field {} of type {}", f.name, ct.name));
                }
            }
        }
        // A domain over the type (or an array of it) — its innermost base (domain.md §6).
        for d in self.domains_sorted() {
            if d.base_domain.is_none() && d.ty.user_type_name() == Some(key.as_str()) {
                return Some(format!("type {}", d.name));
            }
        }
        None
    }

    /// Every FK on a table **not** in `dropping` (a set of exact table keys) that references
    /// a table that **is** in `dropping` — the dependency scan for a multi-table `DROP TABLE`
    /// (spec/design/grammar.md §13, constraints.md §6.10). A dependent whose referencing table is
    /// itself being dropped does not count (the drop-set exclusion), so a FK between two tables
    /// both named in the same statement never blocks. Referencing tables are scanned in ascending
    /// exact key order (each table's `foreign_keys` is already name-ordered) for determinism
    /// (§8). `RESTRICT` raises 2BP01 on the first entry; `CASCADE` removes every entry's FK.
    pub(crate) fn foreign_key_dependents_excluding(
        &self,
        dropping: &BTreeSet<String>,
    ) -> Vec<FkDependent> {
        let mut out = Vec::new();
        let mut tkeys: Vec<&String> = self.tables.keys().collect();
        tkeys.sort();
        for tk in tkeys {
            if dropping.contains(tk) {
                continue; // the referencing table is itself being dropped — no dependency
            }
            let t = &self.tables[tk];
            for fk in &t.foreign_keys {
                let ref_key = fk.ref_table.to_string();
                if dropping.contains(&ref_key) {
                    let dropped_name = self
                        .tables
                        .get(&ref_key)
                        .map_or_else(|| fk.ref_table.clone(), |d| d.name.clone());
                    out.push(FkDependent {
                        ref_table_key: tk.clone(),
                        fk_name: fk.name.clone(),
                        ref_table_name: t.name.clone(),
                        dropped_name,
                    });
                }
            }
        }
        out
    }

    /// Remove the named FK constraint from `table_key` in place, preserving the table's store and
    /// rows — `DROP TABLE … CASCADE`'s removal of a dependent FK on a table that *survives* the
    /// drop (spec/design/grammar.md §13). Only the catalog `foreign_keys` list changes; an FK
    /// owns no B-tree (constraints.md §6), so there is nothing else to remove.
    pub(crate) fn remove_foreign_key(&mut self, table_key: &str, fk_name: &str) {
        if let Some(table) = std::sync::Arc::make_mut(&mut self.tables).get_mut(table_key) {
            self.cat_gen += 1;
            self.fn_reg = FnRegCell::default();
            table.foreign_keys.retain(|fk| fk.name != fk_name);
        }
    }

    /// Validate the loaded composite-type catalog (the on-disk two-pass load —
    /// spec/design/composite.md §3): every composite a field references must exist, the reference
    /// graph must be acyclic, and no type may nest deeper than [`MAX_COMPOSITE_DEPTH`]. A dangling,
    /// cyclic, or over-deep reference is a malformed file (`XX001`). Called once after the whole
    /// catalog is read, and **before** any store is built — so the subsequent `resolve_col_type`
    /// walks (and every later value-codec/comparator walk) recurse over a depth-bounded catalog and
    /// stay stack-safe (CLAUDE.md §13; cost.md §7b).
    pub(crate) fn validate_composite_types(&self) -> Result<()> {
        // Existence: every composite a field references (directly, or as an array element —
        // `composite_ref` looks through one array level) names a registered type.
        for ct in self.types.values() {
            for f in &ct.fields {
                if let Some(r) = f.ty.enum_ref()
                    && self.enum_type(&r.name).is_none()
                {
                    return Err(EngineError::new(
                        SqlState::DataCorrupted,
                        format!(
                            "composite type {} references unknown enum type {}",
                            ct.name, r.name
                        ),
                    ));
                }
                if let Some(r) = f.ty.composite_ref()
                    && self.composite_type(&r.name).is_none()
                {
                    return Err(EngineError::new(
                        SqlState::DataCorrupted,
                        format!(
                            "composite type {} references unknown type {}",
                            ct.name, r.name
                        ),
                    ));
                }
            }
        }
        // One DFS over the type → referenced-types graph that enforces BOTH acyclicity and the
        // nesting-depth bound (color: 0 unvisited, 1 on-stack, 2 done; `cache` memoizes each done
        // type's absolute nesting depth). Two guards make it stack-safe AND sound regardless of
        // visitation order: `levels_above >= MAX` bounds the native recursion on a fresh descent,
        // and the post-compute `depth > MAX` check catches an over-deep type reached via a memoized
        // (color-2) shortcut — which the descent guard alone would miss when the catalog is colored
        // bottom-up. Existence ran first, so every referenced type is present.
        fn visit(
            snap: &Snapshot,
            key: &str,
            levels_above: usize,
            color: &mut HashMap<String, u8>,
            cache: &mut HashMap<String, usize>,
        ) -> Result<usize> {
            if levels_above >= MAX_COMPOSITE_DEPTH {
                return Err(EngineError::new(
                    SqlState::DataCorrupted,
                    format!(
                        "composite type nesting exceeds the maximum depth of {MAX_COMPOSITE_DEPTH}"
                    ),
                ));
            }
            match color.get(key).copied().unwrap_or(0) {
                1 => {
                    return Err(EngineError::new(
                        SqlState::DataCorrupted,
                        format!("composite type definition cycle through {key}"),
                    ));
                }
                2 => return Ok(*cache.get(key).unwrap_or(&1)),
                _ => {}
            }
            color.insert(key.to_string(), 1);
            let mut child = 0;
            if let Some(ct) = snap.types.get(key) {
                for f in &ct.fields {
                    if let Some(r) = f.ty.composite_ref() {
                        let ck = r.name.to_string();
                        child = child.max(visit(snap, &ck, levels_above + 1, color, cache)?);
                    }
                }
            }
            let depth = 1 + child;
            if depth > MAX_COMPOSITE_DEPTH {
                return Err(EngineError::new(
                    SqlState::DataCorrupted,
                    format!(
                        "composite type nesting exceeds the maximum depth of {MAX_COMPOSITE_DEPTH}"
                    ),
                ));
            }
            color.insert(key.to_string(), 2);
            cache.insert(key.to_string(), depth);
            Ok(depth)
        }
        let mut color: HashMap<String, u8> = HashMap::new();
        let mut cache: HashMap<String, usize> = HashMap::new();
        let keys: Vec<String> = self.types.keys().cloned().collect();
        for k in keys {
            if color.get(&k).copied().unwrap_or(0) == 0 {
                visit(self, &k, 0, &mut color, &mut cache)?;
            }
        }
        Ok(())
    }

    /// The composite-type nesting depth of `ty` against this snapshot's type catalog, memoized in
    /// `cache` (exact name → depth): a scalar is 0, `T[]` is `depth(T)` (array levels are not
    /// composite levels — `composite_ref` looks through one array level the same way), and a
    /// composite is `1 + max(field depths)` (an empty composite is 1). The `CREATE TYPE` gate uses
    /// this against the *existing* catalog, every type of which already satisfies depth ≤
    /// [`MAX_COMPOSITE_DEPTH`] (the load + create invariant), so the recursion is bounded by the
    /// limit; memoization keeps a diamond-shaped reference graph linear (spec/design/cost.md §7b).
    pub(crate) fn composite_type_depth(
        &self,
        ty: &Type,
        cache: &mut HashMap<String, usize>,
    ) -> usize {
        let r = match ty.composite_ref() {
            Some(r) => r,
            None => return 0, // a scalar (or a scalar array) adds no composite level
        };
        let key = r.name.to_string();
        if let Some(&d) = cache.get(&key) {
            return d;
        }
        let depth = match self.types.get(&key) {
            Some(def) => {
                1 + def
                    .fields
                    .iter()
                    .map(|f| self.composite_type_depth(&f.ty, cache))
                    .max()
                    .unwrap_or(0)
            }
            None => 1,
        };
        cache.insert(key, depth);
        depth
    }

    /// The store for a table (panics if absent — callers resolve the table first).
    pub(crate) fn store(&self, name: &str) -> &TableStore {
        self.stores
            .get(name)
            .expect("store exists for a resolved table")
    }

    /// The store for a table, mutable (panics if absent).
    pub(crate) fn store_mut(&mut self, name: &str) -> &mut TableStore {
        std::sync::Arc::make_mut(&mut self.stores)
            .get_mut(name)
            .expect("store exists for a resolved table")
    }

    /// All rows of a table in primary-key (encoded byte) order, or None if the table is absent. A
    /// test/debug convenience (the SELECT path scans through `iter_in_key_order` directly, propagating
    /// I/O errors); every value is fully materialized — the helper's callers compare whole rows, so
    /// no unfetched reference may escape (large-values.md §14). The fault-`Result` is unwrapped here.
    pub(crate) fn rows_in_key_order(&self, name: &str) -> Option<Vec<Row>> {
        self.stores.get(name).map(|s| {
            let mut rows = s.iter_in_key_order().expect("test-helper read failed");
            for row in &mut rows {
                s.resolve_all(row).expect("test-helper resolve failed");
            }
            rows
        })
    }

    /// Register a new table and its (empty) store. The exact name is the key. The store carries
    /// the page payload `cap` (= `page_size − 16`) and the column types so the page-backed B-tree
    /// can weigh records for its size-driven split (spec/fileformat/format.md).
    pub(crate) fn put_table(&mut self, table: Table, page_size: u32) {
        // Resolve each column's `ColType` against the (already-registered) composite-type catalog
        // — the codec/coercion tree the store keeps so neither re-walks the type catalog per row
        // (spec/design/composite.md §4). Composite types are registered before any table (the
        // types-first catalog order / `CREATE TYPE`-before-`CREATE TABLE` rule), so the lookup
        // inside `resolve_col_type` always resolves.
        let col_types: Vec<ColType> = table
            .columns
            .iter()
            .map(|c| self.store_col_type(c))
            .collect();
        self.put_table_resolved(table, col_types, page_size);
    }

    /// Register a table whose column `ColType`s are **already resolved** — used when staging a TEMP
    /// table (spec/design/temp-tables.md §8): a temp table's composite columns must resolve against
    /// the MAIN snapshot's type catalog (composites are never temp — `CREATE TYPE` is persistent),
    /// not this (temp) snapshot's empty `types` map. The resolved [`ColType`] tree is fully
    /// self-contained (spec/design/composite.md §4), so the store needs nothing from the catalog
    /// thereafter. The plain [`put_table`](Snapshot::put_table) resolves against `self.types` and
    /// delegates here.
    pub(crate) fn put_table_resolved(
        &mut self,
        table: Table,
        col_types: Vec<ColType>,
        page_size: u32,
    ) {
        self.bump_cat_gen();
        let key = table.name.to_string();
        let cap = self.cap_for(page_size);
        let mut st = TableStore::new_table(cap, col_types, table.pk_indices());
        // Bind the domain's pager (`Snapshot::store_paging`) so the new store demand-pages like a
        // loaded one: its committed leaves demote at each commit (`demote_clean_leaves`) and fault
        // back through the pool, instead of staying fully-resident decoded for the handle's lifetime.
        // `None` only on a bare scratch engine that never persists.
        if let Some(paging) = &self.store_paging {
            st.attach_paging(paging.clone());
        }
        std::sync::Arc::make_mut(&mut self.stores).insert(key.clone(), st);
        std::sync::Arc::make_mut(&mut self.estimator_revisions).remove(&key);
        std::sync::Arc::make_mut(&mut self.tables).insert(key, table);
    }

    /// Replace a table's definition, keeping its store — a change no stored byte depends on (an
    /// `ALTER DOMAIN … RENAME TO` updating a column's domain name, domain.md §5).
    pub(crate) fn replace_table_def(&mut self, table: Table) {
        self.bump_cat_gen();
        std::sync::Arc::make_mut(&mut self.tables).insert(table.name.to_string(), table);
    }

    /// Remove a table's definition, its store, and its indexes' stores (DROP TABLE — the
    /// indexes have no independent life, spec/design/indexes.md §2).
    pub(crate) fn remove_table(&mut self, key: &str) {
        self.bump_cat_gen();
        if let Some(t) = self.tables.get(key) {
            // Disjoint field borrows: `t` reads `self.tables` while we mutate `self.index_stores`.
            let index_stores = std::sync::Arc::make_mut(&mut self.index_stores);
            for idx in &t.indexes {
                index_stores.remove(&idx.name);
            }
        }
        std::sync::Arc::make_mut(&mut self.tables).remove(key);
        std::sync::Arc::make_mut(&mut self.stores).remove(key);
        std::sync::Arc::make_mut(&mut self.estimator_revisions).remove(key);
        std::sync::Arc::make_mut(&mut self.statistics).remove(key);
    }

    /// Run the temporary tables' `ON COMMIT` actions on a committing transaction's working temp
    /// snapshot (spec/design/temp-tables.md §5.1): each `DELETE ROWS` table is emptied, then each
    /// `DROP` table is dropped as `DROP TABLE … CASCADE` drops it — with its indexes, the sequences
    /// it owns, and every surviving table's FK that references it (PostgreSQL's truncate-then-drop
    /// order). Before anything changes, a table outside the `DELETE ROWS` set that references one
    /// inside it fails the commit (0A000, PostgreSQL's `heap_truncate_check_FKs`). The actions touch
    /// disjoint tables, so the map's visiting order cannot change the result. Reports whether
    /// anything changed.
    pub(crate) fn apply_on_commit_actions(&mut self) -> Result<bool> {
        let mut truncates = BTreeSet::new();
        let mut drops = BTreeSet::new();
        for (name, t) in self.tables.iter() {
            match t.on_commit {
                crate::catalog::OnCommit::PreserveRows => {}
                crate::catalog::OnCommit::DeleteRows => {
                    truncates.insert(name.clone());
                }
                crate::catalog::OnCommit::Drop => {
                    drops.insert(name.clone());
                }
            }
        }
        self.check_truncate_foreign_keys(&truncates)?;
        let mut changed = false;
        for name in &truncates {
            changed |= self.truncate_table(name);
        }
        if !drops.is_empty() {
            for d in self.foreign_key_dependents_excluding(&drops) {
                self.remove_foreign_key(&d.ref_table_key, &d.fk_name);
            }
            // The temporary views that read a dropped table, or a sequence it owns, go with it, as
            // under DROP TABLE … CASCADE (views.md §10). Only temporary views can.
            let owned: Vec<String> = drops
                .iter()
                .flat_map(|t| self.sequences_owned_by(t))
                .collect();
            let seeds: Vec<String> = self
                .views_sorted()
                .into_iter()
                .filter(|v| {
                    v.deps.iter().any(|d| match d.kind {
                        ViewDepKind::Table => drops.contains(&d.name),
                        ViewDepKind::Sequence => owned.contains(&d.name),
                        _ => false,
                    })
                })
                .map(|v| v.name.clone())
                .collect();
            for view in self.view_drop_closure(seeds) {
                self.remove_view(&view);
            }
        }
        for name in &drops {
            for sk in self.sequences_owned_by(name) {
                self.remove_sequence(&sk);
            }
            self.remove_table(name);
            changed = true;
        }
        Ok(changed)
    }

    /// PostgreSQL's `heap_truncate_check_FKs` for the `ON COMMIT DELETE ROWS` set (temp-tables.md
    /// §5.1): emptying a table that a table outside the set references would strand that table's
    /// rows, so the commit fails with 0A000. The reported pair is the first truncated parent, then
    /// its first outside referencing table, each in ascending name order (jed has no OIDs to order
    /// by).
    fn check_truncate_foreign_keys(&self, truncates: &BTreeSet<String>) -> Result<()> {
        for parent in truncates {
            let mut children: Vec<&String> = self
                .tables
                .iter()
                .filter(|(key, t)| {
                    !truncates.contains(*key)
                        && t.foreign_keys.iter().any(|fk| fk.ref_table == *parent)
                })
                .map(|(key, _)| key)
                .collect();
            children.sort();
            if let Some(child) = children.first() {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "unsupported ON COMMIT and foreign key combination",
                )
                .with_detail(Some(format!(
                    "Table \"{}\" references \"{}\", but they do not have the same ON COMMIT setting.",
                    self.tables[*child].name, self.tables[parent].name
                ))));
            }
        }
        Ok(())
    }

    /// Empty a table's rows and every index's entries, keeping its definition (`ON COMMIT DELETE
    /// ROWS`, temp-tables.md §5.1); its statistics stay, marked stale as after any write. A table that
    /// is already empty is left untouched, so reports false.
    fn truncate_table(&mut self, name: &str) -> bool {
        let index_names: Vec<String> = self.tables[name]
            .indexes
            .iter()
            .map(|ix| ix.name.clone())
            .collect();
        let empty = self.stores[name].tree_root().is_none()
            && index_names
                .iter()
                .all(|ix| self.index_stores[ix].tree_root().is_none());
        if empty {
            return false;
        }
        let stores = std::sync::Arc::make_mut(&mut self.stores);
        let store = stores.get_mut(name).expect("a table has a store");
        *store = store.truncated();
        let index_stores = std::sync::Arc::make_mut(&mut self.index_stores);
        for ix in &index_names {
            let store = index_stores.get_mut(ix).expect("an index has a store");
            *store = store.truncated();
        }
        self.mark_statistics_stale(name);
        true
    }

    /// Empty a materialized view's table half for a refresh (materialized-views.md §3.1): every row
    /// and index entry goes, the synthetic rowid counter restarts at 0, and the statistics are
    /// marked stale as after any write.
    pub(crate) fn empty_matview_table(&mut self, name: &str) {
        self.bump_cat_gen();
        let index_names: Vec<String> = self.tables[name]
            .indexes
            .iter()
            .map(|ix| ix.name.clone())
            .collect();
        let stores = std::sync::Arc::make_mut(&mut self.stores);
        let store = stores.get_mut(name).expect("a table has a store");
        *store = store.emptied();
        let index_stores = std::sync::Arc::make_mut(&mut self.index_stores);
        for ix in &index_names {
            let store = index_stores.get_mut(ix).expect("an index has a store");
            *store = store.truncated();
        }
        self.mark_statistics_stale(name);
    }

    /// A materialized view of this database (materialized-views.md §5): the view entry flagged
    /// `materialized`, whose rows live in the same-named table.
    pub(crate) fn matview(&self, name: &str) -> Option<&ViewDef> {
        self.views.get(name).filter(|v| v.materialized)
    }

    /// Whether this database holds an unpopulated materialized view (the fast path of the `55000`
    /// admission gate, materialized-views.md §4).
    pub(crate) fn has_unpopulated_matview(&self) -> bool {
        self.views.values().any(|v| v.materialized && !v.populated)
    }

    /// The store of a secondary index (panics if absent — callers resolve the index first).
    pub(crate) fn index_store(&self, name_key: &str) -> &TableStore {
        self.index_stores
            .get(name_key)
            .expect("store exists for a resolved index")
    }

    /// The store of a secondary index, mutable (panics if absent).
    pub(crate) fn index_store_mut(&mut self, name_key: &str) -> &mut TableStore {
        std::sync::Arc::make_mut(&mut self.index_stores)
            .get_mut(name_key)
            .expect("store exists for a resolved index")
    }

    /// Total on-disk record bytes of every table store + index store in this snapshot — the temp
    /// budget's deterministic footprint measure (spec/design/temp-tables.md §7), summed over the
    /// session temp snapshot. Iteration order does not matter (it is a sum).
    pub(crate) fn storage_bytes(&self) -> u64 {
        // The catalog tree is a store too, and is not a table's bytes.
        let tables: u64 = self
            .stores
            .iter()
            .filter(|(name, _)| name.as_str() != crate::format::CAT_STORE_KEY)
            .map(|(_, s)| s.stored_bytes())
            .sum();
        let indexes: u64 = self.index_stores.values().map(|s| s.stored_bytes()).sum();
        tables + indexes
    }

    /// Register a new (empty) secondary index on `table_key`: insert its definition into the
    /// table's `indexes` in ascending name byte order (the catalog/planner order —
    /// spec/design/indexes.md §6) and create its zero-column store.
    pub(crate) fn put_index(&mut self, table_key: &str, def: IndexDef, page_size: u32) {
        self.bump_cat_gen();
        let name_key = def.name.to_string();
        let cap = self.cap_for(page_size);
        let mut fresh = TableStore::new(cap, Vec::new());
        if let Some(paging) = &self.store_paging {
            // Bind the domain pager, like put_table_resolved / put_index_store.
            fresh.attach_paging(paging.clone());
        }
        std::sync::Arc::make_mut(&mut self.index_stores).insert(name_key.clone(), fresh);
        let table = std::sync::Arc::make_mut(&mut self.tables)
            .get_mut(table_key)
            .expect("table exists");
        let pos = table
            .indexes
            .iter()
            .position(|i| i.name > name_key)
            .unwrap_or(table.indexes.len());
        table.indexes.insert(pos, def);
    }

    /// Replace a table column's expression default **in place**, leaving the table's rows and store
    /// untouched — used by `ALTER SEQUENCE … RENAME` of an owned sequence to rewrite the owning
    /// column's `nextval` default (spec/design/sequences.md §15.3). `put_table` cannot be used here:
    /// it rebuilds a fresh empty store. A no-op if the table or column ordinal is absent.
    pub(crate) fn set_column_default_expr(
        &mut self,
        table_key: &str,
        column: usize,
        default_expr: DefaultExpr,
    ) {
        if let Some(table) = std::sync::Arc::make_mut(&mut self.tables).get_mut(table_key)
            && let Some(col) = table.columns.get_mut(column)
        {
            col.default_expr = Some(default_expr);
            self.cat_gen += 1;
            self.fn_reg = FnRegCell::default();
        }
    }

    /// Publish one validated ALTER TABLE catalog entry without touching row bytes.
    pub(crate) fn alter_table_catalog(
        &mut self,
        old_key: &str,
        table: Table,
        rename_table: bool,
        index_rename: Option<(&str, &str)>,
    ) {
        self.bump_cat_gen();
        let new_key = if rename_table {
            table.name.to_string()
        } else {
            old_key.to_string()
        };
        if rename_table {
            std::sync::Arc::make_mut(&mut self.tables).remove(old_key);
            if let Some(store) = std::sync::Arc::make_mut(&mut self.stores).remove(old_key) {
                std::sync::Arc::make_mut(&mut self.stores).insert(new_key.clone(), store);
            }
            if let Some(statistics) = std::sync::Arc::make_mut(&mut self.statistics).remove(old_key)
            {
                std::sync::Arc::make_mut(&mut self.statistics).insert(new_key.clone(), statistics);
            }
        }
        std::sync::Arc::make_mut(&mut self.tables).insert(new_key.clone(), table.clone());
        if let Some((old, new)) = index_rename {
            let old = old.to_string();
            let new = new.to_string();
            if let Some(store) = std::sync::Arc::make_mut(&mut self.index_stores).remove(&old) {
                std::sync::Arc::make_mut(&mut self.index_stores).insert(new.clone(), store);
            }
            if let Some(tree) = std::sync::Arc::make_mut(&mut self.gist_trees).remove(&old) {
                std::sync::Arc::make_mut(&mut self.gist_trees).insert(new, tree);
            }
        }
        if !rename_table {
            return;
        }
        let keys: Vec<String> = self.tables.keys().cloned().collect();
        for key in keys {
            let Some(old) = self.tables.get(&key) else {
                continue;
            };
            if !old.foreign_keys.iter().any(|fk| fk.ref_table == old_key) {
                continue;
            }
            let mut changed = old.clone();
            for fk in &mut changed.foreign_keys {
                if fk.ref_table == old_key {
                    fk.ref_table = table.name.clone();
                }
            }
            std::sync::Arc::make_mut(&mut self.tables).insert(key, changed);
        }
        let seq_keys: Vec<String> = self.sequences.keys().cloned().collect();
        for key in seq_keys {
            let Some(seq) = self.sequences.get(&key) else {
                continue;
            };
            if !seq.owned_by.as_ref().is_some_and(|o| o.table == old_key) {
                continue;
            }
            let mut changed = seq.clone();
            changed.owned_by.as_mut().unwrap().table = table.name.clone();
            std::sync::Arc::make_mut(&mut self.sequences).insert(key, changed);
        }
    }

    /// Publish an ADD COLUMN catalog and its fully materialized replacement rows. Existing storage
    /// keys are supplied by the executor: retained for a normal append or re-encoded for an inline
    /// PRIMARY KEY. The table store is rebuilt with the new column codec/leaf shape.
    pub(crate) fn alter_table_rewrite(
        &mut self,
        table: Table,
        col_types: Vec<ColType>,
        entries: &[(Vec<u8>, Row)],
        next_rowid: i64,
        page_size: u32,
        memo: std::sync::Weak<crate::compress_memo::CompressMemo>,
    ) -> Result<()> {
        let key = table.name.to_string();
        self.put_table_resolved(table, col_types, page_size);
        let store = self.store_mut(&key);
        store.set_compress_memo(memo);
        store.bump_rowid_to(next_rowid);
        for (k, row) in entries {
            if !store.insert(k.clone(), row.clone())? {
                unreachable!("ADD COLUMN retains distinct existing storage keys")
            }
        }
        Ok(())
    }

    pub(crate) fn sync_alter_constraint_indexes(
        &mut self,
        old: &Table,
        next: &Table,
        entries: &std::collections::HashMap<String, Vec<(Vec<u8>, usize)>>,
        page_size: u32,
        index_rename: Option<(&str, &str)>,
    ) -> Result<()> {
        let live: std::collections::HashSet<String> =
            next.indexes.iter().map(|i| i.name.to_string()).collect();
        for i in &old.indexes {
            let k = i.name.to_string();
            if !live.contains(&k) && index_rename.is_none_or(|(from, _)| from != k) {
                std::sync::Arc::make_mut(&mut self.index_stores).remove(&k);
                std::sync::Arc::make_mut(&mut self.gist_trees).remove(&k);
            }
        }
        // A RENAME CONSTRAINT of a UNIQUE / EXCLUDE moved its backing index's store to the new name
        // (`alter_table_catalog`), so the renamed index is a prior one: keep its entries.
        let prior: std::collections::HashSet<String> = old
            .indexes
            .iter()
            .map(|i| match index_rename {
                Some((from, to)) if i.name == from => to.to_string(),
                _ => i.name.to_string(),
            })
            .collect();
        for i in &next.indexes {
            let k = i.name.to_string();
            let rebuild = entries.contains_key(&k);
            if prior.contains(&k) && !rebuild {
                continue;
            }
            if rebuild {
                std::sync::Arc::make_mut(&mut self.index_stores).remove(&k);
                std::sync::Arc::make_mut(&mut self.gist_trees).remove(&k);
            }
            let mut s = TableStore::new(self.cap_for(page_size), Vec::new());
            if let Some(p) = &self.store_paging {
                s.attach_paging(p.clone());
            }
            crate::executor::index_build_insert(
                &mut s,
                i.kind,
                entries.get(&k).cloned().unwrap_or_default(),
            )?;
            std::sync::Arc::make_mut(&mut self.index_stores).insert(k, s);
        }
        Ok(())
    }

    pub(crate) fn rebuild_alter_indexes(
        &mut self,
        old: &Table,
        next: &Table,
        entries: &std::collections::HashMap<String, Vec<(Vec<u8>, usize)>>,
        page_size: u32,
    ) -> Result<()> {
        for ix in &old.indexes {
            let key = ix.name.to_string();
            std::sync::Arc::make_mut(&mut self.index_stores).remove(&key);
            std::sync::Arc::make_mut(&mut self.gist_trees).remove(&key);
        }
        let cap = self.cap_for(page_size);
        for ix in &next.indexes {
            let key = ix.name.to_string();
            let mut store = TableStore::new(cap, Vec::new());
            if let Some(paging) = &self.store_paging {
                store.attach_paging(paging.clone());
            }
            crate::executor::index_build_insert(
                &mut store,
                ix.kind,
                entries.get(&key).cloned().unwrap_or_default(),
            )?;
            std::sync::Arc::make_mut(&mut self.index_stores).insert(key, store);
        }
        Ok(())
    }

    pub(crate) fn cascade_dropped_unique_fks(&mut self, parent: &str, dropped: &[Vec<usize>]) {
        if dropped.is_empty() {
            return;
        }
        self.bump_cat_gen(); // direct catalog writes must still mark main changed (changed_since)
        for child in std::sync::Arc::make_mut(&mut self.tables).values_mut() {
            if child.name == parent {
                continue;
            }
            child.foreign_keys.retain(|fk| {
                fk.ref_table != parent
                    || !dropped.iter().any(|c| *c == sorted_unique(&fk.ref_columns))
            });
        }
    }

    /// Repair cross-table FK ordinals and owned-sequence links after DROP COLUMN compacts a table's
    /// dense ordinals. A referenced dropped column has already passed CASCADE validation, so its FK
    /// is removed; every surviving reference is mapped to the compacted ordinal.
    pub(crate) fn remap_alter_column_dependents(
        &mut self,
        parent: &str,
        original_to_new: &[Option<usize>],
        pending_sequences: &std::collections::HashSet<String>,
    ) {
        self.bump_cat_gen(); // catalog writes below bypass the generation-bumping funnels
        let parent_key = parent.to_string();
        for (key, child) in std::sync::Arc::make_mut(&mut self.tables) {
            if key == &parent_key {
                continue;
            }
            let mut changed = false;
            let mut fks = Vec::with_capacity(child.foreign_keys.len());
            for fk in &child.foreign_keys {
                if fk.ref_table != parent {
                    fks.push(fk.clone());
                    continue;
                }
                let mapped: Option<Vec<usize>> = fk
                    .ref_columns
                    .iter()
                    .map(|&old| original_to_new.get(old).copied().flatten())
                    .collect();
                if let Some(ref_columns) = mapped {
                    let mut next = fk.clone();
                    changed |= next.ref_columns != ref_columns;
                    next.ref_columns = ref_columns;
                    fks.push(next);
                } else {
                    changed = true;
                }
            }
            if changed {
                child.foreign_keys = fks;
            }
        }
        let sequences = std::sync::Arc::make_mut(&mut self.sequences);
        let keys: Vec<String> = sequences.keys().cloned().collect();
        for key in keys {
            if pending_sequences.contains(&key) {
                continue;
            }
            let Some(seq) = sequences.get(&key) else {
                continue;
            };
            let Some(owner) = &seq.owned_by else {
                continue;
            };
            if owner.table != parent {
                continue;
            }
            let mapped = original_to_new
                .get(usize::from(owner.column))
                .copied()
                .flatten();
            if let Some(column) = mapped {
                let mut next = seq.clone();
                next.owned_by.as_mut().unwrap().column = column as u16;
                sequences.insert(key, next);
            } else {
                sequences.remove(&key);
            }
        }
    }

    /// Register a loaded index store under its (exact) name — the file loader's hook
    /// (format.rs): the owning table's `indexes` list came from its catalog entry, so only
    /// the store is registered here.
    pub(crate) fn put_index_store(&mut self, name_key: String, mut store: TableStore) {
        // An index store created in-session binds the domain's pager like a table store
        // (put_table_resolved) so it joins the post-commit residency flip; a store loaded from a
        // file already attached it.
        if let Some(paging) = &self.store_paging
            && !store.is_file_backed()
        {
            store.attach_paging(paging.clone());
        }
        std::sync::Arc::make_mut(&mut self.index_stores).insert(name_key, store);
    }

    /// A table's data store by exact name, or `None` (the deterministic-simulation checkers).
    #[cfg(feature = "sim")]
    pub(crate) fn sim_store(&self, name: &str) -> Option<&TableStore> {
        self.stores.get(name)
    }

    /// A secondary index's store by exact name, or `None` (the deterministic-simulation checkers).
    #[cfg(feature = "sim")]
    pub(crate) fn sim_index_store(&self, name: &str) -> Option<&TableStore> {
        self.index_stores.get(name)
    }

    /// Every table data store's name, sorted (the deterministic-simulation live checker).
    #[cfg(feature = "sim")]
    pub(crate) fn sim_store_names(&self) -> Vec<String> {
        let mut names: Vec<String> = self.stores.keys().cloned().collect();
        names.sort();
        names
    }

    /// Every secondary index store's name, sorted (the deterministic-simulation live checker).
    #[cfg(feature = "sim")]
    pub(crate) fn sim_index_store_names(&self) -> Vec<String> {
        let mut names: Vec<String> = self.index_stores.keys().cloned().collect();
        names.sort();
        names
    }

    /// Iterate every table data store — the store-page reachability walk (format.rs `reachable_pages`,
    /// the within-session compaction basis) reads each store's tree root + column types.
    pub(crate) fn stores_iter(&self) -> impl Iterator<Item = &TableStore> {
        self.stores.values()
    }

    /// Every table data store, without the catalog tree.
    pub(crate) fn table_stores_iter(&self) -> impl Iterator<Item = &TableStore> {
        self.stores
            .iter()
            .filter(|(name, _)| name.as_str() != crate::format::CAT_STORE_KEY)
            .map(|(_, store)| store)
    }

    /// Iterate every secondary/unique index store (empty-payload trees, never spillable).
    pub(crate) fn index_stores_iter(&self) -> impl Iterator<Item = &TableStore> {
        self.index_stores.values()
    }

    /// Every table data store, in ascending name byte order (a backup's walk, spec/design/
    /// page-service.md §9).
    pub(crate) fn stores_by_name(&self) -> Vec<&TableStore> {
        let mut names: Vec<&String> = self.stores.keys().collect();
        names.sort();
        names.into_iter().map(|name| &self.stores[name]).collect()
    }

    /// The page capacities this snapshot's stores split at: its domain paging context's (an
    /// encrypted file's layout — spec/fileformat/encrypted.md §1), else the plaintext layout at
    /// `page_size` (an in-memory or temp domain, or a store not yet bound to one).
    pub(crate) fn cap_for(&self, page_size: u32) -> crate::format::Cap {
        self.store_paging
            .as_ref()
            .map_or(crate::format::Cap::plain(page_size), |p| p.cap())
    }

    /// This snapshot's domain paging context ([`Snapshot::store_paging`]), the pager its pages are
    /// read through.
    pub(crate) fn store_paging(&self) -> Option<&std::sync::Arc<crate::paging::SharedPaging>> {
        self.store_paging.as_ref()
    }

    /// The statement-visible tree, if this GiST index has a current opclass.
    pub(crate) fn gist_tree(&self, name_key: &str) -> Option<&crate::gist::disk::GistIndex> {
        self.gist_trees.get(name_key)
    }

    /// Install the roots only after the new pages have been written. Pinned
    /// readers keep their own stores and old, authenticated root references.
    pub(crate) fn publish_gist_roots(&mut self, roots: crate::gist::disk::GistRoots) {
        for (name, tree) in roots {
            let Some(tree) = tree else {
                // An empty tree cannot keep pre-delete page hints alive.
                self.index_store_mut(&name).gist_hints = None;
                continue;
            };
            if self
                .index_store(&name)
                .disk_gist
                .as_ref()
                .is_some_and(|old| std::sync::Arc::ptr_eq(old, &tree))
            {
                continue;
            }
            self.index_store_mut(&name).publish_gist(tree.clone());
            if tree.usable() {
                std::sync::Arc::make_mut(&mut self.gist_trees)
                    .insert(name, crate::gist::disk::GistIndex::Paged(tree));
            }
        }
    }

    /// This snapshot's catalog over empty stores of capacity `cap` in `paging`: the start of a
    /// rebuild under another page layout (DEK rotation and conversion, spec/design/encryption.md §5).
    /// Each store keeps its column types and synthetic-rowid counter.
    pub(crate) fn emptied(
        &self,
        cap: crate::format::Cap,
        paging: &std::sync::Arc<crate::paging::SharedPaging>,
    ) -> Snapshot {
        let empty = |store: &TableStore| {
            let mut fresh = TableStore::with_shape(cap, store.shape().clone());
            fresh.bump_rowid_to(store.next_rowid());
            fresh.attach_paging(std::sync::Arc::clone(paging));
            fresh
        };
        let mut out = self.clone();
        out.stores = std::sync::Arc::new(
            self.stores
                .iter()
                .map(|(k, v)| (k.clone(), empty(v)))
                .collect(),
        );
        out.index_stores = std::sync::Arc::new(
            self.index_stores
                .iter()
                .map(|(k, v)| (k.clone(), empty(v)))
                .collect(),
        );
        out.gist_trees = std::sync::Arc::new(HashMap::new());
        out.store_paging = Some(std::sync::Arc::clone(paging));
        out
    }

    /// Copy every record of every table and index store into `target` (from [`emptied`]), each store
    /// in ascending key order with its values fully materialized, so each rebuilt tree is the one
    /// ascending insertion builds under `target`'s layout (encrypted.md §12). Stores go in name byte
    /// order, tables before indexes. `stage` runs whenever the copied versions pass `stage_bytes`, and
    /// once at the end, so the caller can write the dirty pages out and keep memory bounded. A record
    /// the target layout cannot store fails here, before anything is written.
    pub(crate) fn rebuild_rows(
        &self,
        target: &mut Snapshot,
        stage_bytes: i64,
        stage: &mut dyn FnMut(&mut Snapshot) -> Result<()>,
    ) -> Result<()> {
        for index in [false, true] {
            let map = if index {
                &self.index_stores
            } else {
                &self.stores
            };
            let mut names: Vec<&String> = map.keys().collect();
            names.sort();
            for name in names {
                let source = &map[name];
                if let Some(tree) = &source.disk_gist {
                    // The scratch writer streams the original tree, rebinding
                    // all pointers under the target layout, even for opaque keys.
                    target.index_store_mut(name).publish_gist(tree.clone());
                    continue;
                }
                source.scan_range(&crate::pmap::KeyBound::unbounded(), &mut |key, row| {
                    let mut row = row.clone();
                    source.resolve_all(&mut row)?;
                    let stores = if index {
                        &mut target.index_stores
                    } else {
                        &mut target.stores
                    };
                    std::sync::Arc::make_mut(stores)
                        .get_mut(name)
                        .expect("an emptied snapshot has every store")
                        .insert(key.to_vec(), row)?;
                    if target.staged_bytes() >= stage_bytes {
                        stage(target)?;
                    }
                    Ok(true)
                })?;
            }
        }
        target.rebuild_gist_trees()?;
        stage(target)
    }

    /// Retain pristine disk roots. Rebuild only the resident (new or edited)
    /// trees in canonical leaf-set order for the next statement.
    pub(crate) fn rebuild_gist_trees(&mut self) -> Result<()> {
        // Collect (index name key, opclass) for every GiST index, dropping the borrow on
        // `self.tables` before mutating `self.gist_trees`.
        let mut specs: Vec<(String, Vec<crate::gist::GistOpclass>)> = Vec::new();
        for table in self.tables.values() {
            for idx in &table.indexes {
                if idx.kind != IndexKind::Gist {
                    continue;
                }
                let ops = crate::gist::disk::gist_ops(table, idx);
                // A host opclass whose routines are unknown: no resident tree (host-types.md §9).
                if ops
                    .iter()
                    .any(|op| matches!(op, crate::gist::GistOpclass::Host(g) if !g.usable()))
                {
                    continue;
                }
                specs.push((idx.name.to_string(), ops));
            }
        }
        let live: std::collections::HashSet<&str> = specs.iter().map(|(k, _)| k.as_str()).collect();
        let gist_trees = std::sync::Arc::make_mut(&mut self.gist_trees);
        gist_trees.retain(|k, _| live.contains(k.as_str()));
        for (name_key, ops) in &specs {
            if let Some(tree) = self
                .index_stores
                .get(name_key)
                .and_then(|store| store.disk_gist.as_ref())
            {
                gist_trees.insert(
                    name_key.clone(),
                    crate::gist::disk::GistIndex::Paged(tree.clone()),
                );
                continue;
            }
            let tree = match self.index_stores.get(name_key) {
                Some(store) => {
                    let tree = store.canonical_gist(ops)?;
                    if !store
                        .resident_gist
                        .as_ref()
                        .is_some_and(|old| std::sync::Arc::ptr_eq(old, &tree))
                    {
                        std::sync::Arc::make_mut(&mut self.index_stores)
                            .get_mut(name_key)
                            .unwrap()
                            .resident_gist = Some(tree.clone());
                    }
                    tree
                }
                None => std::sync::Arc::new(crate::gist::GistTree::new()),
            };
            gist_trees.insert(
                name_key.clone(),
                crate::gist::disk::GistIndex::Resident(tree),
            );
        }
        Ok(())
    }

    /// Remove one secondary index (DROP INDEX): its definition from the owning table and
    /// its store.
    pub(crate) fn remove_index(&mut self, table_key: &str, name_key: &str) {
        self.bump_cat_gen();
        if let Some(t) = std::sync::Arc::make_mut(&mut self.tables).get_mut(table_key) {
            t.indexes.retain(|i| i.name != name_key);
        }
        std::sync::Arc::make_mut(&mut self.index_stores).remove(name_key);
    }

    /// Find the table owning the named index (exact name): `(table_key, &IndexDef)`.
    pub(crate) fn find_index(&self, name: &str) -> Option<(&str, &IndexDef)> {
        let key = name.to_string();
        self.tables.iter().find_map(|(tk, t)| {
            t.indexes
                .iter()
                .find(|i| i.name == key)
                .map(|i| (tk.as_str(), i))
        })
    }

    /// The stored bytes every store of this snapshot has staged since its last publication — a
    /// working snapshot's pending writes (spec/design/memory.md §7).
    pub(crate) fn staged_bytes(&self) -> i64 {
        self.stores
            .values()
            .chain(self.index_stores.values())
            .fold(0i64, |sum, store| sum.saturating_add(store.staged_bytes()))
    }

    /// Forget every store's per-key staged record, keeping the balance (memory.md §7.2): run when a
    /// savepoint frame starts sharing this snapshot's staged versions. Copies a store map only when
    /// one of its stores records a key.
    pub(crate) fn forget_staged_keys(&mut self) {
        if self.stores.values().any(|s| s.has_staged_keys()) {
            for store in std::sync::Arc::make_mut(&mut self.stores).values_mut() {
                store.forget_staged_keys();
            }
        }
        if self.index_stores.values().any(|s| s.has_staged_keys()) {
            for store in std::sync::Arc::make_mut(&mut self.index_stores).values_mut() {
                store.forget_staged_keys();
            }
        }
    }

    /// Clear every store's staged bytes: this working snapshot is being published by a commit
    /// (memory.md §7). Copies a store map only when one of its stores changed since publication.
    pub(crate) fn clear_staged(&mut self) {
        if self.stores.values().any(|s| s.has_staging()) {
            for store in std::sync::Arc::make_mut(&mut self.stores).values_mut() {
                store.clear_staged();
            }
        }
        if self.index_stores.values().any(|s| s.has_staging()) {
            for store in std::sync::Arc::make_mut(&mut self.index_stores).values_mut() {
                store.clear_staged();
            }
        }
    }

    /// Demote every store's clean, persisted resident leaves to `OnDisk` references — the
    /// post-commit residency flip over the whole snapshot (bplus-reshape.md B4), run after a
    /// successful persist so the published committed tree is the skeletal `interiors + OnDisk
    /// leaves` shape on every host. Table stores and btree/GIN index stores flip; a GiST leaf-key
    /// store's nodes are never persisted (its on-disk form is the R-tree), so it no-ops naturally.
    /// Deferral (deferred-interior.md §9.4): the fold -- every stale interior of every tree (one whose
    /// page keys an entry in `parents`), and each of its ancestors, becomes a dirty node the commit
    /// writes fresh, so the commit can publish an empty remap list.
    pub(crate) fn unstale(&mut self, parents: &std::collections::HashSet<u32>) {
        if parents.is_empty() {
            return;
        }
        for store in std::sync::Arc::make_mut(&mut self.stores).values_mut() {
            store.unstale(parents);
        }
        for store in std::sync::Arc::make_mut(&mut self.index_stores).values_mut() {
            store.unstale(parents);
        }
    }

    pub(crate) fn demote_clean_leaves(&mut self) {
        for store in std::sync::Arc::make_mut(&mut self.stores).values_mut() {
            store.demote_clean_leaves();
        }
        for store in std::sync::Arc::make_mut(&mut self.index_stores).values_mut() {
            store.demote_clean_leaves();
        }
    }

    /// Every table with its store, as `(exact key, table, store)` tuples, for the on-disk
    /// serializer (spec/fileformat/format.md). The serializer sorts by the exact key so
    /// hash-map iteration order never leaks (CLAUDE.md §8).
    pub(crate) fn catalog_and_stores(&self) -> Vec<(&str, &Table, &TableStore)> {
        self.tables
            .iter()
            .map(|(k, t)| (k.as_str(), t, self.stores.get(k).expect("store exists")))
            .collect()
    }
}

/// Whether persisted expression text calls `nextval` / `currval` / `setval` with a lone
/// string-literal first argument that names `seq` — a constant argument, which is what PostgreSQL
/// reads as a `regclass` (an expression such as `'a' || 'b'` is a text value resolved at run time,
/// and records nothing). Token-level, so it reads unparsable stored text too.
pub(crate) fn expr_text_names_sequence(text: &str, seq: &str) -> bool {
    let Ok(tokens) = crate::lexer::lex(text) else {
        return false;
    };
    !sequence_arg_tokens(&tokens, seq).is_empty()
}

/// The positions of the string tokens that are a constant `nextval` / `currval` / `setval` first
/// argument naming `seq` (`expr_text_names_sequence`'s rule).
fn sequence_arg_tokens(tokens: &[crate::token::Token], seq: &str) -> Vec<usize> {
    use crate::token::Token;
    let mut out = Vec::new();
    for (i, w) in tokens.windows(4).enumerate() {
        let call = matches!(&w[0], Token::Word(n)
            if matches!(n.as_str(), "nextval" | "currval" | "setval"))
            && matches!(w[1], Token::LParen)
            && matches!(w[3], Token::RParen | Token::Comma);
        if let (Token::Str(s), true) = (&w[2], call)
            && crate::parser::parse_name_text(s).is_ok_and(|n| n == seq)
        {
            out.push(i + 2);
        }
    }
    out
}

/// Rewrites an expression `DEFAULT` for `ALTER SEQUENCE old RENAME TO new` (sequences.md §15.3):
/// each constant `nextval` / `currval` / `setval` argument naming `old` becomes `new` (as an
/// identifier, quoted when it must be), so the default follows the sequence as PostgreSQL's
/// `regclass` constant does. Returns `None` when the default does not name `old`. Text that no
/// longer parses stays unparsed (unparsable-definitions.md).
pub(crate) fn rename_sequence_in_default(
    de: Option<&crate::catalog::DefaultExpr>,
    old: &str,
    new: &str,
) -> Option<crate::catalog::DefaultExpr> {
    use crate::token::Token;
    let de = de?;
    let mut tokens = crate::lexer::lex(&de.expr_text).ok()?;
    let positions = sequence_arg_tokens(&tokens, old);
    if positions.is_empty() {
        return None;
    }
    for i in positions {
        tokens[i] = Token::Str(crate::parser::quote_identifier(new));
    }
    let end = tokens
        .iter()
        .position(|t| matches!(t, Token::Eof))
        .unwrap_or(tokens.len());
    let expr_text = crate::parser::render_tokens(&tokens[..end]);
    let (expr, unparsed) = crate::format::parse_stored_expression(&expr_text);
    Some(crate::catalog::DefaultExpr {
        expr_text,
        expr,
        unparsed,
        // A rename rewrites the text, not its resolution (a default records none anyway).
        host_deps: de.host_deps.clone(),
    })
}
