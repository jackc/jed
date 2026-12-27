//! Index/key access-path execution — the methods that turn a resolved access-plan bound into
//! rows: index_bound_rows and the point/range/keyset probe helpers over the PK and secondary indexes
//! (mirrors part of impl/go access_path.go). The filter-analysis that DETECTS a bound is in mod.rs.

use super::*;
use crate::cost::ScanUnits;
use crate::gin_jsonpath::GinTree;

impl Snapshot {
    /// Execute an index equality bound (cost.md §3 "index-bounded scan"): fetch the rows the
    /// equality admits, in index-entry order (= storage-key order among equal values), and
    /// return them with the scan's up-front units `(pages, slabs, fetches)` — the index-tree nodes
    /// overlapping the prefix range plus, per admitted entry, the table-tree nodes of that
    /// row's point lookup and its touched-column decompress slabs. The caller feeds the rows
    /// through the same ScanSource as any bounded scan (page_read block + per-row
    /// storage_row_read). A provably empty bound (NULL / contradictory equalities /
    /// out-of-range) returns nothing and charges nothing.
    pub(crate) fn index_bound_rows(
        &self,
        table_name: &str,
        ib: &IndexBound,
        params: &[Value],
        outer: &[&[Value]],
        mask: &[bool],
        left: &[Value],
    ) -> Result<(Vec<Row>, ScanUnits)> {
        if let Some(endpoint) = &ib.endpoint {
            let Some((bound, _)) = build_index_bound(ib, params, outer, left) else {
                return Ok((Vec::new(), (0, 0, 0)));
            };
            let index = self.index_store(&ib.name_key);
            let mut rows = Vec::new();
            let mut visit = |key: &[u8], _: &Row| {
                let mut row = Row::new();
                if key.len() <= endpoint.width
                    || endpoint
                        .cover
                        .decode(&key[..endpoint.width], mask, &mut row)
                        .is_none()
                {
                    return Err(EngineError::data_corrupted("invalid endpoint index entry"));
                }
                rows.push(row);
                Ok(false)
            };
            if endpoint.reverse {
                index.scan_range_rev(&bound, &mut visit)?;
            } else {
                index.scan_range(&bound, &mut visit)?;
            }
            let n = rows.len();
            return Ok((
                rows,
                (index.height() + n * self.store(table_name).height(), 0, n),
            ));
        }
        let (entries, units) =
            self.index_bound_entries(table_name, ib, params, outer, mask, left)?;
        Ok((entries.into_iter().map(|(_, row)| row).collect(), units))
    }

    /// Key-preserving form of [`Self::index_bound_rows`]. SELECT's wrapper drops the storage keys;
    /// mutation consumers keep them for phase-2 writes.
    pub(crate) fn index_bound_entries(
        &self,
        table_name: &str,
        ib: &IndexBound,
        params: &[Value],
        outer: &[&[Value]],
        mask: &[bool],
        left: &[Value],
    ) -> Result<(Vec<(Vec<u8>, Row)>, ScanUnits)> {
        let Some((bound, prefix_len)) = build_index_bound(ib, params, outer, left) else {
            return Ok((Vec::new(), (0, 0, 0))); // provably empty — read nothing, charge nothing
        };
        index_store_bound_entries(
            self.index_store(&ib.name_key),
            self.store(table_name),
            &ib.suffix,
            &bound,
            prefix_len,
            mask,
        )
    }

    /// Key-preserving core of the ordered-index gather. Candidate order and units match the existing
    /// SELECT contract; the already-recovered storage key is retained for mutation consumers.
    pub(crate) fn index_scan_bound_entries(
        &self,
        table_name: &str,
        name_key: &str,
        suffix: &[KeySlot],
        bound: &KeyBound,
        prefix_byte_len: usize,
        mask: &[bool],
    ) -> Result<(Vec<(Vec<u8>, Row)>, ScanUnits)> {
        index_store_bound_entries(
            self.index_store(name_key),
            self.store(table_name),
            suffix,
            bound,
            prefix_byte_len,
            mask,
        )
    }
}

impl Engine {
    /// Execute canonical logical intervals over the row's own B-tree. Storage keys are retained for
    /// mutation consumers, and each disjoint interval's page/slab block is summed; a point interval is
    /// a PK point descent and adds one `index_fetch` (cost.md §3).
    pub(crate) fn pk_key_set_rows(
        &self,
        store: &TableStore,
        ks: &PkKeySet,
        params: &[Value],
        outer: &[&[Value]],
        mask: &[bool],
        left: &[Value],
    ) -> Result<(Vec<(Vec<u8>, Row)>, ScanUnits)> {
        let mut entries: Vec<(Vec<u8>, Row)> = Vec::new();
        let mut pages = 0usize;
        let mut slabs = 0usize;
        let mut fetches = 0usize;
        for b in ks.intervals(params, outer, left) {
            let (es, p, s) = store.range_scan_with_units(&b, mask)?;
            entries.extend(es);
            pages += p;
            slabs += s;
            fetches += store.point_fetches(&b);
        }
        Ok((entries, (pages, slabs, fetches)))
    }
}

impl Snapshot {
    /// Probe the set's canonical intervals in the secondary index's key space. Each admitted index
    /// entry point-looks-up the table row in deterministic byte-key order.
    pub(crate) fn index_key_set_rows(
        &self,
        table_name: &str,
        ks: &IndexKeySet,
        params: &[Value],
        outer: &[&[Value]],
        mask: &[bool],
        left: &[Value],
    ) -> Result<(Vec<Row>, ScanUnits)> {
        let (entries, units) =
            self.index_key_set_entries(table_name, ks, params, outer, mask, left)?;
        Ok((entries.into_iter().map(|(_, row)| row).collect(), units))
    }

    pub(crate) fn index_key_set_entries(
        &self,
        table_name: &str,
        ks: &IndexKeySet,
        params: &[Value],
        outer: &[&[Value]],
        mask: &[bool],
        left: &[Value],
    ) -> Result<(Vec<(Vec<u8>, Row)>, ScanUnits)> {
        let mut rows: Vec<(Vec<u8>, Row)> = Vec::new();
        let mut pages = 0usize;
        let mut slabs = 0usize;
        let mut fetches = 0usize;
        for probe in ks.probes(params, outer, left) {
            let (r, (p, s, f)) = self.index_scan_bound_entries(
                table_name,
                &ks.name_key,
                &probe.suffix,
                &probe.bound,
                probe.prefix_len,
                mask,
            )?;
            rows.extend(r);
            pages += p;
            slabs += s;
            fetches += f;
        }
        Ok((rows, (pages, slabs, fetches)))
    }
}

impl Engine {
    /// Execute a planned UPDATE/DELETE access path into the normalized keyed-row batch. A bound
    /// reading a correlated outer column (a MERGE target probe, merge.md §3) reads `env.outer`. This owns
    /// the access-method switch that used to be duplicated inline in both DML executors; per-row
    /// guards, residual evaluation, and phase-2 writes remain with the caller.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn execute_mutation_scan(
        &self,
        plan: &MutationScanPlan,
        table_name: &str,
        filter: Option<&RExpr>,
        params: &[Value],
        env: &EvalEnv,
        meter: &mut Meter,
        mask: &[bool],
    ) -> Result<MutationScanBatch> {
        // A WHERE contradiction (planner.md §3.1) reads no page and no row, and so charges nothing.
        if plan.contradiction {
            return Ok(MutationScanBatch {
                entries: Vec::new(),
                pages: 0,
                slabs: 0,
                fetches: 0,
            });
        }
        let snap = self.relation_snap(plan.db.as_deref(), table_name);
        let store = snap.store(table_name);
        let (entries, (pages, slabs, fetches)) = match plan.bound.as_ref() {
            None => {
                let (entries, pages, slabs) = store.scan_with_units(mask)?;
                (entries, (pages, slabs, 0))
            }
            Some(ScanBound::Pk(bp)) => match build_key_bound(bp, params, env.outer, &[]) {
                Some(bound) => {
                    let (entries, pages, slabs) = store.range_scan_with_units(&bound, mask)?;
                    (entries, (pages, slabs, store.point_fetches(&bound)))
                }
                None => (Vec::new(), (0, 0, 0)),
            },
            Some(ScanBound::Index(ib)) => {
                snap.index_bound_entries(table_name, ib, params, env.outer, mask, &[])?
            }
            Some(ScanBound::Gin(gb)) => {
                let query = filter.and_then(|f| gin_bound_query(f, gb));
                snap.gin_bound_rows(table_name, gb, query, &[], env, meter, mask, true)?
            }
            Some(ScanBound::Gist(gb)) => {
                let queries = match filter {
                    Some(f) => gist_query_operands(f, gb),
                    None => Vec::new(),
                };
                snap.gist_bound_rows(table_name, gb, &queries, &[], env, meter, mask, false)?
            }
            Some(ScanBound::PkSet(ks)) => {
                self.pk_key_set_rows(store, ks, params, env.outer, mask, &[])?
            }
            Some(ScanBound::IndexSet(ks)) => {
                let (mut entries, units) =
                    snap.index_key_set_entries(table_name, ks, params, env.outer, mask, &[])?;
                // Retain first-probe order while guaranteeing that phase 2 can never receive the
                // same row twice if a future index-key generalization makes probe sets overlap.
                let mut seen = HashSet::with_capacity(entries.len());
                entries.retain(|(key, _)| seen.insert(key.clone()));
                (entries, units)
            }
        };
        Ok(MutationScanBatch {
            entries,
            pages,
            slabs,
            fetches,
        })
    }
}

impl Snapshot {
    /// The resolved type of the key column a GIN arm reads — its index's key column at the arm's
    /// column tag (gin.md §4.4; untagged = the one key column) — whose element type keys the query
    /// terms (gin.md §4.6).
    fn gin_key_col_type<'s>(
        &self,
        store: &'s TableStore,
        table_name: &str,
        index: &str,
        tag: Option<u8>,
    ) -> &'s ColType {
        let idx = self
            .table(table_name)
            .and_then(|t| t.indexes.iter().find(|i| i.name == index))
            .expect("a GIN bound names an index of its table");
        let cols = idx
            .column_ordinals()
            .expect("a GIN index keys plain columns");
        &store.col_types()[cols[tag.map_or(0, usize::from)]]
    }

    /// Extract and gather GIN postings (gin.md §6). A missing list requests
    /// a full scan, distinct from an empty list. Streaming SELECT can consume
    /// the storage keys directly, while mutations and joins need the rows.
    pub(super) fn gin_postings(
        &self,
        table_name: &str,
        gb: &GinBound,
        query: Option<&RExpr>,
        query_row: &[Value],
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Option<(Vec<PostingKey>, usize)>> {
        let store = self.store(table_name);
        // Extract the query's distinct terms. This (the opclass `extract_query_terms`) is a pure
        // planning step, NOT metered (cost.md §3) — evaluate `Q` on a scratch meter.
        // `query_row` is empty for a constant bound and the combined left row for a sibling INL.
        let Some(query) = query else {
            return Ok(Some((Vec::new(), 0)));
        };
        // A disjunctive bound's query is its `OR` node (gin.md §6.3): every arm's operand is
        // extracted, in source order, before any posting list is read.
        // A combined multi-column bound (gin.md §4.4): every column's tree, tagged, under one AND
        // on the one index — ALL-mode terms of every column merge into one skip-scan.
        if !gb.and_cols.is_empty() {
            let mut trees: Vec<GinTree> = Vec::with_capacity(gb.and_cols.len());
            for col in &gb.and_cols {
                let (strategy, operand) = gin_match(query, col.col_global, &col.opclass)
                    .expect("a combined GIN bound's columns each match (plan-time detection)");
                let qv = operand.eval_unmetered(query_row, env, meter)?;
                let ct = self.gin_key_col_type(store, table_name, &col.name_key, col.tag);
                match gin_query_terms(&col.opclass, ct, strategy, &qv)? {
                    // One provably-empty column empties the whole conjunction.
                    GinQuery::Empty => return Ok(Some((Vec::new(), 0))),
                    // Rows the index cannot enumerate: this column bounds nothing (the residual
                    // filter applies it).
                    GinQuery::FullScan => {}
                    GinQuery::Terms(terms) => trees.push(
                        GinTree::from_terms(strategy.is_any(), terms)
                            .map_terms(&|term| gin_posting_prefix(col.tag, &col.opclass, &term)),
                    ),
                    GinQuery::WithEmpty(terms) => {
                        let mut prefixes: Vec<Vec<u8>> = terms
                            .iter()
                            .map(|term| gin_posting_prefix(col.tag, &col.opclass, term))
                            .collect();
                        prefixes.push(gin_empty_item_prefix(col.tag));
                        trees.push(GinTree::from_terms(true, prefixes));
                    }
                    GinQuery::Tree(tree) => trees.push(
                        tree.map_terms(&|term| gin_posting_prefix(col.tag, &col.opclass, &term)),
                    ),
                }
            }
            if trees.is_empty() {
                return Ok(None);
            }
            let tree = GinTree::and_of(trees);
            let mut gather = GinGather::new(meter);
            let candidates = gather.eval(self.index_store(&gb.name_key), &tree)?;
            return Ok(Some((candidates, gather.finish())));
        }
        // Each arm gathers through its own (index, column) — several for a multi-arm bound.
        let single;
        let arm_defs: &[GinArm] = if gb.or_arms.is_empty() {
            single = [GinArm {
                strategy: gb.strategy,
                name_key: gb.name_key.clone(),
                opclass: gb.opclass.clone(),
                col_global: gb.col_global,
                tag: gb.tag,
            }];
            &single
        } else {
            &gb.or_arms
        };
        let arms: Vec<(&GinArm, &RExpr)> = if gb.or_arms.is_empty() {
            vec![(&arm_defs[0], query)]
        } else {
            gin_or_arms(query)
                .into_iter()
                .zip(arm_defs)
                .map(|(d, arm)| {
                    let (_, operand) = gin_match(d, arm.col_global, &arm.opclass)
                        .expect("a disjunctive GIN bound's arms each match (plan-time detection)");
                    (arm, operand)
                })
                .collect()
        };
        let mut queries: Vec<(&str, GinTree)> = Vec::with_capacity(arms.len());
        for (arm, operand) in arms {
            let strategy = arm.strategy;
            let qv = operand.eval_unmetered(query_row, env, meter)?;
            let ct = self.gin_key_col_type(store, table_name, &arm.name_key, arm.tag);
            match gin_query_terms(&arm.opclass, ct, strategy, &qv)? {
                GinQuery::Empty => {}
                // Rows the index cannot enumerate (they carry no terms) may match: scan them all and
                // let the residual filter keep the right ones (gin.md §6 / §2.1). One such arm makes
                // the whole disjunction fall back.
                GinQuery::FullScan => {
                    return Ok(None);
                }
                GinQuery::Terms(terms) => queries.push((
                    arm.name_key.as_str(),
                    GinTree::from_terms(strategy.is_any(), terms)
                        .map_terms(&|term| gin_posting_prefix(arm.tag, &arm.opclass, &term)),
                )),
                // `<@` / `= '{}'`: the element terms (if any) and then the empty item, one union
                // (gin.md §2/§6). The empty item's prefix sorts after every element's.
                GinQuery::WithEmpty(terms) => {
                    let mut prefixes: Vec<Vec<u8>> = terms
                        .iter()
                        .map(|term| gin_posting_prefix(arm.tag, &arm.opclass, term))
                        .collect();
                    prefixes.push(gin_empty_item_prefix(arm.tag));
                    queries.push((arm.name_key.as_str(), GinTree::from_terms(true, prefixes)));
                }
                GinQuery::Tree(tree) => queries.push((
                    arm.name_key.as_str(),
                    tree.map_terms(&|term| gin_posting_prefix(arm.tag, &arm.opclass, &term)),
                )),
            }
        }

        // Gather each term's posting list: the entry range [term, successor) of the GIN tree
        // (gin.md §4). The entry is `term ‖ storage_key` and every term self-delimits — an
        // `array_ops` element key is fixed-width or terminated (text, §4.2), a `jsonb_ops` term is a
        // flag byte plus a fixed or terminated body (§4.1) — so the range holds exactly this term's entries
        // and the storage key is the suffix after the term's own length.
        let mut gather = GinGather::new(meter);
        // The candidate storage keys, in ascending byte (= storage-key) order, so the point lookups
        // and the emitted rows follow storage order exactly as a full scan would (gin.md §6/§8).
        let candidates = if queries.len() == 1 {
            gather.eval(self.index_store(queries[0].0), &queries[0].1)?
        } else {
            // A disjunction: each arm's candidates in source order, unioned (gin.md §6.3).
            let mut union = BTreeSet::new();
            for (name, tree) in &queries {
                union.extend(gather.eval(self.index_store(name), tree)?);
            }
            union.into_iter().collect()
        };
        Ok(Some((candidates, gather.finish())))
    }

    /// Point-look-up a GIN gather's candidates in storage-key order (gin.md §6 step 4), adding each
    /// lookup's nodes to the gather's `pages`. Only mutations keep keys and need the complete row.
    pub(crate) fn gin_bound_rows(
        &self,
        table_name: &str,
        gb: &GinBound,
        query: Option<&RExpr>,
        query_row: &[Value],
        env: &EvalEnv,
        meter: &mut Meter,
        mask: &[bool],
        mutation: bool,
    ) -> Result<(Vec<(Vec<u8>, Row)>, ScanUnits)> {
        let store = self.store(table_name);
        let Some((candidates, mut pages)) =
            self.gin_postings(table_name, gb, query, query_row, env, meter)?
        else {
            let (rows, pages, slabs) = store.scan_with_units(mask)?;
            return Ok((rows, (pages, slabs, 0)));
        };
        let mut slabs = 0usize;
        let fetches = candidates.len();
        let mut slots = store.gin_slots(mask, false);
        let mut rows = Vec::with_capacity(candidates.len());
        for key in candidates {
            let (leaf, i, n, s) = slots.locate(&key)?;
            pages += n;
            slabs += s;
            rows.push(if mutation {
                (key.into_bytes(), leaf.row_at(i)?)
            } else {
                (Vec::new(), leaf.row_at_masked(i, mask)?)
            });
        }
        Ok((rows, (pages, slabs, fetches)))
    }

    /// Gather a GiST-bounded scan's candidate rows (spec/design/gist.md §5). Evaluates the
    /// query operands (one per key column, §5.2), then descends the index's R-tree visiting only children
    /// `consistent` with the query, collecting candidate storage keys at the leaves; each candidate
    /// row is point-looked-up in storage-key order. The original `&&`/`@>` predicate stays the
    /// residual WHERE filter (always-recheck, re-applied downstream), so the result is exactly the
    /// full-scan result — the bound only narrows which rows are fetched. Returns the candidate
    /// `(storage_key, row)` pairs + the up-front `(page_read, value_decompress)` block (tree nodes
    /// visited + each candidate's point-lookup); `gist_descent` (per interior node) is charged on
    /// `meter` directly here. Degenerate constant queries (gist.md §5): a NULL `Q` and an empty
    /// `&&` query match nothing (read nothing); an empty `@>` query (`col @> 'empty'`) leaves its
    /// column unconstrained, and a bound with no constrained column left matches every
    /// row and falls back to the full scan (the empty bound is invisible to the overlap-descend).
    pub(crate) fn gist_bound_rows(
        &self,
        table_name: &str,
        gb: &GistBound,
        queries: &[Option<GistOperand<'_>>],
        query_row: &[Value],
        env: &EvalEnv,
        meter: &mut Meter,
        mask: &[bool],
        keys_only: bool,
    ) -> Result<(Vec<(Vec<u8>, Row)>, ScanUnits)> {
        use crate::gist::{GistQuery, GistStrategy};
        let store = self.store(table_name);
        // Extracting a constant or once-per-outer sibling query is a planning step, NOT metered
        // (cost.md §3), and uses a scratch meter. Every component's operand is evaluated, in key
        // order, before any degenerate case is decided: a NULL query is 3VL-unknown for every row →
        // never TRUE (all strategies), and an empty `&&` query overlaps nothing, so either empties
        // the whole conjunction once every operand has evaluated.
        if queries.len() != gb.comps.len() || queries.iter().any(Option::is_none) {
            return Ok((Vec::new(), (0, 0, 0)));
        }
        let mut gquery = Vec::with_capacity(queries.len());
        let mut strats = Vec::with_capacity(queries.len());
        let mut matches_nothing = false;
        for (comp, query) in gb.comps.iter().zip(queries) {
            strats.push(comp.strategy);
            let qv = match query.as_ref().expect("checked above") {
                GistOperand::Native(expr) => expr.eval_unmetered(query_row, env, meter)?,
                GistOperand::Operator {
                    query,
                    symbol,
                    slot,
                } => {
                    let v = query.eval_unmetered(query_row, env, meter)?;
                    if matches!(v, Value::Null) {
                        matches_nothing = true;
                    } else {
                        let query = match slot {
                            Some(s) => crate::extension::coerce_sig_arg(s, v),
                            None => v,
                        };
                        gquery.push(GistQuery::Host {
                            symbol: symbol.to_string(),
                            query,
                        });
                    }
                    continue;
                }
                GistOperand::Predicate {
                    function,
                    args,
                    indexed,
                    prepare,
                } => {
                    // The bound routine must see the same values as the exact kernel,
                    // including an f32 widened for an f64 parameter.
                    let slots = &env
                        .exec
                        .session
                        .env
                        .functions()
                        .function(*function)
                        .arg_types;
                    let mut values = Vec::with_capacity(args.len() - 1);
                    for (i, arg) in args.iter().enumerate() {
                        if i != *indexed {
                            let v = arg.eval_unmetered(query_row, env, meter)?;
                            values.push(crate::extension::coerce_sig_arg(&slots[i], v));
                        }
                    }
                    if values.iter().any(|v| matches!(v, Value::Null)) {
                        matches_nothing = true;
                    } else {
                        gquery.push(GistQuery::Predicate(prepare(*indexed, &values)));
                    }
                    continue;
                }
            };
            match (comp.strategy, qv) {
                (_, Value::Null) => matches_nothing = true,
                // A constant the column use's class cannot hold equals no key (layout-classes.md
                // §13.7 7i item 6), as a NULL one.
                (GistStrategy::Equal, Value::Host(h))
                    if comp.host_key.as_ref().is_some_and(|hu| !hu.fits(&h)) =>
                {
                    matches_nothing = true
                }
                // scalar `=` (gist.md §6): encode the constant to its order-preserving key bytes.
                (GistStrategy::Equal, v) => {
                    let s = comp
                        .scalar_type
                        .expect("a scalar GiST bound carries its column scalar type");
                    // A query of another width of the key's family (an i32 beside an i16 key, an
                    // f64 beside an f32 one — a per-pair operator, builtin-registration.md §8 item
                    // 14) is the key's value when it converts exactly; otherwise no key equals it.
                    match point_value(s, &v) {
                        Some(pv) => {
                            let key = encode_key_value(s, &pv, None).expect(
                                "a fixed-width GiST scalar key is infallible (no collation)",
                            );
                            gquery.push(GistQuery::Scalar(key));
                        }
                        None => matches_nothing = true,
                    }
                }
                // `col @> 'empty'` is TRUE for every non-NULL row (the empty range is contained in
                // every range), but an empty bound is absorbed by `range_merge`, so it is invisible
                // to the overlap-descend (a false-negative trap, gist.md §5): this column is
                // unconstrained.
                (GistStrategy::Contains, Value::Range(rv)) if rv.empty => {
                    gquery.push(GistQuery::Any)
                }
                // `col && 'empty'` overlaps nothing.
                (_, Value::Range(rv)) if rv.empty => matches_nothing = true,
                (_, Value::Range(rv)) => gquery.push(GistQuery::Range(rv)),
                // not a range (impossible post-resolve)
                _ => matches_nothing = true,
            }
        }
        if matches_nothing {
            return Ok((Vec::new(), (0, 0, 0)));
        }
        // Every component unconstrained (a lone `col @> 'empty'`): fall back to the full scan; the
        // residual `@>` keeps every row.
        if gquery.iter().all(|q| matches!(q, GistQuery::Any)) {
            let (entries, pages, slabs) = store.scan_with_units(mask)?;
            return Ok((entries, (pages, slabs, 0)));
        }
        // Descend the statement-visible R-tree (gist.md §3/§4.1), so the
        // gather visits only consistent nodes — no per-query build. An index with no tree yet (never
        // populated) yields no candidates. `page_read` per node touched + `gist_descent` per interior.
        let (mut skeys, nodes, interior) = match self.gist_tree(&gb.name_key) {
            Some(tree) => tree.search(&gquery, &strats, Some(meter))?,
            None => (Vec::new(), 0, 0),
        };
        meter.charge(COSTS.gist_descent * interior as i64);
        let mut pages = nodes;
        // Point-look-up each candidate in storage-key order (the candidates ARE storage keys), so
        // the lookups and emitted rows follow storage order exactly as a full scan would.
        skeys.sort_unstable();
        skeys.dedup();
        let mut slabs = 0usize;
        let mut fetches = 0usize;
        let mut rows = Vec::with_capacity(skeys.len());
        for key in skeys {
            if keys_only {
                rows.push((key, Vec::new()));
                continue;
            }
            let (row, n, s) = store.get_with_units(&key, mask)?;
            pages += n;
            slabs += s;
            fetches += 1;
            rows.push((
                key,
                row.ok_or_else(|| {
                    crate::error::EngineError::data_corrupted(
                        "a GiST entry references a stored row",
                    )
                })?,
            ));
        }
        Ok((rows, (pages, slabs, fetches)))
    }
}

/// Store-explicit core of [`Snapshot::index_scan_bound_entries`]: gather the entries `istore` admits
/// within `bound` and point-look-up each one's row in `store`. A caller that must not resolve names
/// through the temp-first walk (the keyed referential-action gather, constraints.md §6.6) passes
/// the main snapshot's stores directly.
pub(crate) fn index_store_bound_entries(
    istore: &TableStore,
    store: &TableStore,
    suffix: &[KeySlot],
    bound: &KeyBound,
    prefix_byte_len: usize,
    mask: &[bool],
) -> Result<(Vec<(Vec<u8>, Row)>, ScanUnits)> {
    // The index store has no payload columns, so its mask is empty and its fused scan
    // contributes only the index-tree page_read count (no spill/compress units).
    let (entries, mut pages, _) = istore.range_scan_with_units(bound, &[])?;
    let mut slabs = 0usize;
    let mut fetches = 0usize;
    let mut rows = Vec::with_capacity(entries.len());
    for (ekey, _) in entries {
        // Skip the equality prefix by its known byte length, then each remaining key component by
        // its self-delimiting slot (indexes.md §5.1); the suffix after them is the row's storage
        // key (indexes.md §3). A corrupt entry yields an empty storage key (no row).
        let row_key = index_entry_row_key(&ekey, prefix_byte_len, suffix);
        let (row, n, s) = store.get_with_units(row_key, mask)?;
        pages += n;
        slabs += s;
        fetches += 1;
        rows.push((
            row_key.to_vec(),
            row.ok_or_else(|| {
                crate::error::EngineError::data_corrupted("an index entry references a stored row")
            })?,
        ));
    }
    Ok((rows, (pages, slabs, fetches)))
}

/// The encoded PK in a posting. Integer PKs and synthetic row IDs fit
/// inline, keeping merges and the common covering path allocation-free
/// per key. All comparisons are over the original storage bytes.
#[derive(Clone, PartialEq, Eq)]
pub(super) enum PostingKey {
    Inline([u8; 8], u8),
    Long(Box<[u8]>),
}

impl PostingKey {
    fn new(key: &[u8]) -> Self {
        if key.len() > 8 {
            return Self::Long(key.into());
        }
        let mut bytes = [0; 8];
        bytes[..key.len()].copy_from_slice(key);
        Self::Inline(bytes, key.len() as u8)
    }

    fn into_bytes(self) -> Vec<u8> {
        match self {
            Self::Inline(bytes, len) => bytes[..usize::from(len)].to_vec(),
            Self::Long(bytes) => bytes.into_vec(),
        }
    }
}

impl std::ops::Deref for PostingKey {
    type Target = [u8];

    fn deref(&self) -> &[u8] {
        match self {
            Self::Inline(bytes, len) => &bytes[..usize::from(*len)],
            Self::Long(bytes) => bytes,
        }
    }
}

impl Ord for PostingKey {
    fn cmp(&self, other: &Self) -> std::cmp::Ordering {
        self[..].cmp(&other[..])
    }
}

impl PartialOrd for PostingKey {
    fn partial_cmp(&self, other: &Self) -> Option<std::cmp::Ordering> {
        Some(self.cmp(other))
    }
}

/// Merge two ordered posting lists, emitting keys shared by both once.
fn merge_postings(left: Vec<PostingKey>, right: Vec<PostingKey>) -> Vec<PostingKey> {
    let mut union = Vec::with_capacity(left.len() + right.len());
    let mut left = left.into_iter().peekable();
    let mut right = right.into_iter().peekable();
    while let (Some(a), Some(b)) = (left.peek(), right.peek()) {
        match a.cmp(b) {
            std::cmp::Ordering::Less => union.push(left.next().unwrap()),
            std::cmp::Ordering::Greater => union.push(right.next().unwrap()),
            std::cmp::Ordering::Equal => {
                union.push(left.next().unwrap());
                right.next();
            }
        }
    }
    union.extend(left);
    union.extend(right);
    union
}

struct GinGather<'a> {
    pages: usize,
    pending: i64,
    meter: &'a mut Meter,
    scratch: Vec<u8>,
}

impl<'a> GinGather<'a> {
    fn new(meter: &'a mut Meter) -> Self {
        Self {
            pages: 0,
            pending: 0,
            meter,
            scratch: Vec::new(),
        }
    }

    // Check the cumulative debit after each run and before each group of
    // probes, even when the gather ultimately emits no candidates.
    fn account(&mut self, n: usize) -> Result<()> {
        self.pending = self
            .pending
            .saturating_add(COSTS.gin_entry.saturating_mul(n as i64));
        if self.meter.pending_trips(self.pending) {
            self.meter.charge(self.pending);
            self.meter.guard()?;
        }
        Ok(())
    }

    fn finish(self) -> usize {
        self.meter.charge(self.pending);
        self.pages
    }

    fn append_run(&mut self, term_len: usize, run: &[u8], out: &mut Vec<PostingKey>) -> Result<()> {
        let start = out.len();
        crate::gin_runs::visit_run(term_len, run, &mut self.scratch, &mut |key| {
            out.push(PostingKey::new(key))
        })?;
        self.account(out.len() - start)
    }

    /// The posting range of `term`: every entry `term ‖ storage_key` (gin.md §4).
    fn posting_bound(term: &[u8]) -> KeyBound {
        KeyBound {
            lo: Some(term.to_vec()),
            lo_inc: true,
            hi: prefix_successor(term),
            hi_inc: false,
        }
    }

    /// Read `bound` of the entry tree, charging its overlap nodes and entries, and return the
    /// storage keys of its entries (the suffix after the term) in ascending order.
    fn read(
        &mut self,
        istore: &TableStore,
        bound: &KeyBound,
        term: &[u8],
    ) -> Result<Vec<PostingKey>> {
        self.pages += istore.overlap_node_count(bound);
        let mut keys = Vec::new();
        istore.scan_range(bound, &mut |run, _| {
            self.append_run(term.len(), run, &mut keys)?;
            Ok(true)
        })?;
        Ok(keys)
    }

    /// The candidates of a query tree (gin.md §2.2/§6), ascending. A term is its whole posting list.
    /// An `Or` unions its leaves' lists (in byte order), then its children's candidates (in order). An
    /// `And` intersects its leaves by the skip-scan (§6.2) — or, with no leaf, starts from its first
    /// child — then intersects each following child's candidates in order, stopping once none
    /// survives. Mode ALL is an `And` of terms and mode ANY an `Or`, so `= ANY` and `?` (one term) read
    /// that lone list, array `=` gathers the same superset as `@>` (the residual `=` makes it exact),
    /// and the `jsonb_ops` gathers are supersets the residual rechecks (§2.1).
    fn eval(&mut self, istore: &TableStore, tree: &GinTree) -> Result<Vec<PostingKey>> {
        match tree {
            GinTree::Term(term) => self.posting_list(istore, term),
            GinTree::Or(leaves, rest) => {
                if rest.is_empty()
                    && let [a, b] = leaves.as_slice()
                {
                    return Ok(merge_postings(
                        self.posting_list(istore, a)?,
                        self.posting_list(istore, b)?,
                    ));
                }
                let mut union = BTreeSet::new();
                for term in leaves {
                    union.extend(self.posting_list(istore, term)?);
                }
                for child in rest {
                    union.extend(self.eval(istore, child)?);
                }
                Ok(union.into_iter().collect())
            }
            GinTree::And(leaves, rest) => {
                let mut rest = rest.iter();
                let mut candidates = if leaves.is_empty() {
                    match rest.next() {
                        Some(first) => self.eval(istore, first)?,
                        None => return Ok(Vec::new()),
                    }
                } else {
                    self.intersect(istore, leaves.clone())?
                };
                for child in rest {
                    if candidates.is_empty() {
                        break;
                    }
                    let found: BTreeSet<PostingKey> =
                        self.eval(istore, child)?.into_iter().collect();
                    candidates.retain(|key| found.contains(key));
                }
                Ok(candidates)
            }
        }
    }

    /// A term's whole posting list (a prefix range scan).
    fn posting_list(&mut self, istore: &TableStore, term: &[u8]) -> Result<Vec<PostingKey>> {
        self.read(istore, &Self::posting_bound(term), term)
    }

    /// The ALL-mode intersection (gin.md §6.2). The terms are ordered by their posting range's
    /// skeleton overlap count (ties by bytes); the first list is read whole, and each following term
    /// is probed at the surviving candidates in leaf groups — runs of consecutive candidates whose
    /// probe keys fall in one leaf — each charging its root-to-leaf path once and one `gin_entry` per
    /// step of the cheaper leaf-local match (gin.md §6.2). Stops once no candidate survives. The spans and the grouping read only the
    /// resident skeleton and are unmetered.
    fn intersect(&mut self, istore: &TableStore, terms: Vec<Vec<u8>>) -> Result<Vec<PostingKey>> {
        let height = istore.height();
        if terms.len() < 2 {
            return match terms.first() {
                Some(term) => self.posting_list(istore, term),
                None => Ok(Vec::new()),
            };
        }
        // Order the terms by span; a term whose posting range lies in one leaf is peeked — its
        // leaf's run records read (charging the path) — and ordered by its run count and bytes, so
        // a short list in a shared leaf still drives (gin.md §6.2).
        let mut peek = |bound: &KeyBound| -> Result<_> {
            let (es, p, _) = istore.range_scan_with_units(bound, &[])?;
            self.pages += p;
            let bytes: usize = es.iter().map(|(k, _)| k.len()).sum();
            let runs: Vec<Vec<u8>> = es.into_iter().map(|(k, _)| k).collect();
            Ok((runs.len(), bytes, Some(runs)))
        };
        let mut ordered = Vec::with_capacity(terms.len());
        for term in terms {
            let bound = Self::posting_bound(&term);
            let span = istore.overlap_node_count(&bound);
            let (runs, bytes, peeked) = if span <= height {
                peek(&bound)?
            } else {
                (usize::MAX, usize::MAX, None)
            };
            ordered.push((span, runs, bytes, term, peeked));
        }
        ordered.sort_by(|a, b| (a.0, a.1, a.2, &a.3).cmp(&(b.0, b.1, b.2, &b.3)));
        // A short list can straddle two leaves. Break a leading two-leaf
        // tie by peeking just the first pair, already in term byte order.
        if ordered[0].0 == height + 1 && ordered[1].0 == height + 1 {
            for (_, runs, bytes, term, peeked) in &mut ordered[..2] {
                (*runs, *bytes, *peeked) = peek(&Self::posting_bound(term))?;
            }
            if (ordered[1].1, ordered[1].2) < (ordered[0].1, ordered[0].2) {
                ordered.swap(0, 1);
            }
        }
        let mut ordered = ordered.into_iter();
        let (_, _, _, driver, peeked) = ordered.next().expect("two or more terms");
        let mut candidates = match peeked {
            Some(runs) => {
                let mut keys = Vec::new();
                for run in &runs {
                    self.append_run(driver.len(), run, &mut keys)?;
                }
                keys
            }
            None => self.posting_list(istore, &driver)?,
        };
        let mut ordered = ordered.map(|(_, _, _, t, _)| t);
        let probe = |term: &[u8], key: &[u8]| [term, key].concat();
        let span = |lo: Vec<u8>, hi: Vec<u8>| KeyBound {
            lo: Some(lo),
            lo_inc: true,
            hi: Some(hi),
            hi_inc: true,
        };
        for term in ordered.by_ref() {
            if candidates.is_empty() {
                break;
            }
            let mut survivors = Vec::new();
            let mut i = 0;
            while i < candidates.len() {
                let first = probe(&term, &candidates[i]);
                // The same-leaf predicate is monotone in the upper key.
                // Exponential search keeps isolated probes cheap too.
                let shares = |j: usize| {
                    istore.overlap_node_count(&span(first.clone(), probe(&term, &candidates[j])))
                        == height
                };
                let mut j = i;
                let mut stop = i + 1;
                while stop < candidates.len() && shares(stop) {
                    j = stop;
                    stop = i + (stop - i) * 2;
                }
                stop = stop.min(candidates.len());
                while j + 1 < stop {
                    let mid = j + (stop - j) / 2;
                    if shares(mid) {
                        j = mid;
                    } else {
                        stop = mid;
                    }
                }
                // One leaf: the runs from `term ‖ c_i` through the run holding (or following) `c_j`
                // — the first run past `term ‖ c_j` (gin.md §4.5/§6.2). The group charges the nodes
                // that range overlaps (its root-to-leaf path when the run is in the same leaf), then
                // the cheaper leaf-local match — a probe per candidate, or a merge with the runs'
                // storage keys — one `gin_entry` per step.
                let last = probe(&term, &candidates[j]);
                let group = &candidates[i..=j];
                self.account(group.len())?;
                // The run past `term ‖ c_j` ends the charged range; membership is found by a lookup
                // per candidate when the group is small, else by one scan of the group's runs — the
                // same answer and charges either way.
                let (end, found) = if group.len() <= GIN_GROUP_LOOKUPS {
                    probe_group_lookups(istore, &term, group)?
                } else {
                    probe_group_scan(istore, &term, group, &first, &last)?
                };
                self.pages += istore.overlap_node_count(&span(first, end.unwrap_or(last)));
                survivors.extend(found);
                i = j + 1;
            }
            candidates = survivors;
        }
        Ok(candidates)
    }
}

/// A skip-scan leaf group of at most this many candidates finds each candidate's run by its own lookup;
/// a larger one scans the group's runs once (gin.md §6.2). An implementation choice: both find the
/// same postings and the group's charges do not depend on it.
const GIN_GROUP_LOOKUPS: usize = 4;

/// One leaf group's surviving candidates by a lookup per candidate — the first run at or after
/// `term ‖ c` holds `c` if any run does — and the key of the run at or after the last candidate.
fn probe_group_lookups(
    istore: &TableStore,
    term: &[u8],
    group: &[PostingKey],
) -> Result<(Option<Vec<u8>>, Vec<PostingKey>)> {
    let mut found = Vec::new();
    let mut decoded: Option<(Vec<u8>, Vec<Vec<u8>>)> = None;
    let mut end = None;
    for c in group {
        let Some(run) = crate::gin_runs::run_at_or_after(istore, term, c)? else {
            break;
        };
        if decoded.as_ref().is_none_or(|(r, _)| *r != run) {
            let keys = crate::gin_runs::decode_run(term.len(), &run)?;
            decoded = Some((run.clone(), keys));
        }
        let (_, keys) = decoded.as_ref().expect("decoded above");
        if keys.binary_search_by(|k| k.as_slice().cmp(c)).is_ok() {
            found.push(c.clone());
        }
        // A candidate with no run at or after it ends the loop, so after the last candidate this is
        // the run at or after it.
        end = Some(run);
    }
    Ok((end, found))
}

/// One leaf group's surviving candidates by one scan of its runs, from `term ‖ c_first` through the
/// first run past `last` (= `term ‖ c_last`), and that run's key.
fn probe_group_scan(
    istore: &TableStore,
    term: &[u8],
    group: &[PostingKey],
    first: &[u8],
    last: &[u8],
) -> Result<(Option<Vec<u8>>, Vec<PostingKey>)> {
    let mut bound = GinGather::posting_bound(term);
    bound.lo = Some(first.to_vec());
    let mut found = Vec::new();
    let mut end = None;
    let mut at = 0;
    let mut scratch = Vec::new();
    istore.scan_range(&bound, &mut |run, _| {
        // The old lookup would skip runs before the next probe. Match
        // exactly those runs using one forward cursor in each sequence.
        if at < group.len() && run[term.len()..] >= group[at][..] {
            crate::gin_runs::visit_run(term.len(), run, &mut scratch, &mut |key| {
                while at < group.len() && &group[at][..] < key {
                    at += 1;
                }
                if at < group.len() && &group[at][..] == key {
                    found.push(group[at].clone());
                    at += 1;
                }
            })?;
        }
        if run > last {
            end = Some(run.to_vec());
            return Ok(false);
        }
        Ok(true)
    })?;
    Ok((end, found))
}

/// The outcome of a GIN opclass's `extract_query_terms` (gin.md §2/§6): the distinct query terms to
/// gather (sorted), a provably-empty bound, or the full-scan fallback for a query whose matches the
/// index cannot enumerate.
pub(crate) enum GinQuery {
    Terms(Vec<Vec<u8>>),
    /// The distinct element terms (sorted, possibly none) plus the empty item, mode ANY: `<@`, and
    /// array `=` against an empty array (gin.md §2, format v64).
    WithEmpty(Vec<Vec<u8>>),
    /// A jsonpath strategy's AND/OR term tree (gin.md §2.2).
    Tree(GinTree),
    Empty,
    FullScan,
}

/// A GIN query value's terms under its operator class and strategy — what the gather reads, and
/// what the planner prices from GIN term statistics (statistics.md §6.1).
/// `col` is the indexed column's resolved type (an array's element type keys its terms). Fails only
/// on a query value whose kind disagrees with it, which resolution rules out.
pub(crate) fn gin_query_terms(
    opclass: &GinOpclass,
    col: &ColType,
    strategy: GinStrategy,
    qv: &Value,
) -> Result<GinQuery> {
    Ok(match (opclass, col) {
        (GinOpclass::Array, ColType::Array(elem)) => array_query_terms(strategy, elem, qv)?,
        (GinOpclass::Array, _) => unreachable!("an array_ops column is an array"),
        (GinOpclass::Jsonb, _) => jsonb_query_terms(strategy, qv),
        (GinOpclass::Host(g), _) => host_query_terms(g, strategy, qv),
    })
}

/// A host GIN opclass's query terms (builtin-registration.md §7 step 7e): `extract_query`'s terms,
/// framed, under its mode. A NULL query is never TRUE (the operators are strict); `any` with no
/// terms matches nothing; `all` with no terms and `everything` read every row.
fn host_query_terms(
    g: &crate::host_type::HostGinEntry,
    strategy: GinStrategy,
    qv: &Value,
) -> GinQuery {
    use crate::host_type::GinSearchMode;
    let GinStrategy::Host(i) = strategy else {
        return GinQuery::Empty;
    };
    if matches!(qv, Value::Null) || i >= g.ops.len() {
        return GinQuery::Empty;
    }
    let (raw, mode) = (g.extract_query)(&g.ops[i].0, qv);
    let terms = super::access_encode::gin_host_terms(raw);
    match mode {
        GinSearchMode::Everything => GinQuery::FullScan,
        GinSearchMode::All if terms.is_empty() => GinQuery::FullScan,
        _ if terms.is_empty() => GinQuery::Empty,
        _ => GinQuery::Tree(GinTree::from_terms(mode == GinSearchMode::Any, terms)),
    }
}

/// `array_ops` query terms (gin.md §2/§6). Each term is the element's order-preserving key encoding
/// (§4) — the SAME bytes the entries carry, so a term doubles as its posting-list prefix. Encoding
/// now (vs. later) lets us dedup distinct terms by bytes (the encoding is a bijection: byte-dedup ==
/// value-dedup, byte-sort == value-sort) generically over every admitted element type.
fn array_query_terms(strategy: GinStrategy, elem: &ColType, qv: &Value) -> Result<GinQuery> {
    // A composite query element whose fields are not of the column's field types (an anonymous
    // `ROW(…)` compared field by field) would not key like the stored elements it may equal, so
    // the bound reads every row and the residual decides (gin.md §4.6).
    if matches!(elem, ColType::Composite { .. }) {
        let fits = match (strategy, qv) {
            (GinStrategy::Member, v) => gin_value_fits(elem, v),
            (_, Value::Array(arr)) => arr.elements.iter().all(|v| gin_value_fits(elem, v)),
            _ => true,
        };
        if !fits {
            return Ok(GinQuery::FullScan);
        }
    }
    let mut terms: Vec<Vec<u8>> = Vec::new();
    let mut has_null = false;
    let mut is_empty = false;
    if strategy == GinStrategy::Member {
        // `c = ANY(col)`: the query operand is a SCALAR, not an array. A NULL `c` can equal no
        // element, so the bound is provably empty (gin.md §6). `c` may be a different numeric
        // type than the elements (an integer against `decimal[]`, a decimal against `i32[]`);
        // gin_query_term converts it to the element type or reports that no element can equal it.
        match qv {
            Value::Null => return Ok(GinQuery::Empty),
            v => match gin_query_term(elem, v)? {
                Some(term) => terms.push(term),
                None => return Ok(GinQuery::Empty),
            },
        }
    } else {
        let arr = match qv {
            // A NULL whole-array query is 3VL-NULL for every row → never TRUE (both @> and &&).
            Value::Array(a) => a,
            _ => return Ok(GinQuery::Empty), // NULL (or not an array — impossible post-resolve)
        };
        // A query element no stored element can equal (an `f64` constant not exactly representable
        // as `f32` against an `f32[]` index — gin_query_term). It reaches no posting list, so `@>`
        // and array `=` (which need EVERY query element present) are provably empty; `&&` skips it.
        let mut unmatchable = false;
        for el in &arr.elements {
            match el {
                Value::Null => has_null = true, // a NULL element carries no term
                v => match gin_query_term(elem, v)? {
                    Some(term) => terms.push(term),
                    None => unmatchable = true,
                },
            }
        }
        is_empty = arr.elements.is_empty();
        // `<@` and `&&` merely skip an unmatchable query element; `@>` and `=` need every one.
        if unmatchable && !matches!(strategy, GinStrategy::Overlaps | GinStrategy::ContainedBy) {
            return Ok(GinQuery::Empty);
        }
    }
    terms.sort_unstable();
    terms.dedup();
    Ok(match strategy {
        // `@> '{}'`: every non-NULL array contains the empty array — not derivable from the
        // index (which knows only rows that HAVE terms), so fall back to the full scan.
        GinStrategy::Contains if is_empty => GinQuery::FullScan,
        // `@>` a query containing a NULL element is never TRUE (strict element equality).
        GinStrategy::Contains if has_null => GinQuery::Empty,
        // `col <@ Q`: Q's element terms and the empty item (a NULL element of Q matches nothing, so
        // it is skipped like `&&`'s) — gin.md §2.
        GinStrategy::ContainedBy => GinQuery::WithEmpty(terms),
        // `col = '{}'` equals exactly the rows holding an empty array, which carry the empty item.
        GinStrategy::Equal if is_empty => GinQuery::WithEmpty(terms),
        // `col = Q` with NO non-NULL term and some NULL element (`'{NULL}'`). The rows it matches
        // (`{NULL}`, …) carry NO index entry, so the index cannot enumerate them: fall back to the
        // full scan (gin.md §6). NOT a provably-empty bound — and a `Q` with ≥1 non-NULL element is
        // NOT caught here (it gathers, even when it also has a NULL element).
        GinStrategy::Equal if terms.is_empty() => GinQuery::FullScan,
        // `&&` with no non-NULL term (empty or all-NULL `Q`) overlaps nothing.
        GinStrategy::Overlaps if terms.is_empty() => GinQuery::Empty,
        _ => GinQuery::Terms(terms),
    })
}

/// Whether `v` is a value of the resolved type `ct` exactly — the kind the column stores, an integer
/// within its width — so its key is the key of an equal stored value (gin.md §4.6). NULL fits
/// anywhere (a NULL field keys as the NULL slot).
pub(super) fn gin_value_fits(ct: &ColType, v: &Value) -> bool {
    match (ct, v) {
        (_, Value::Null) => true,
        (ColType::Composite { fields, .. }, Value::Composite(vals)) => {
            fields.len() == vals.len()
                && fields
                    .iter()
                    .zip(vals)
                    .all(|(f, v)| gin_value_fits(&f.ty, v))
        }
        (ColType::Array(e), Value::Array(arr)) => arr.elements.iter().all(|v| gin_value_fits(e, v)),
        (ColType::Range(e), Value::Range(r)) => [&r.lower, &r.upper]
            .into_iter()
            .flatten()
            .all(|b| gin_value_fits(e, b)),
        (ColType::Enum(_), Value::Enum(_)) => true,
        (ColType::Host(h), Value::Host(v)) => v.type_name() == h.entry.name,
        // The preloaded uuid's and bytea's inline values (host-types.md §2.2).
        (ColType::Host(h), Value::Uuid(_)) => h.entry.is_uuid(),
        (ColType::Host(h), Value::Bytea(_)) => h.entry.is_bytea(),
        // A built-in's inline value (date's, time's): its codec's kind (builtin-registration.md §3.6 item 5).
        (ColType::Host(h), v) if h.entry.inline_scalarless().is_some_and(|k| k.holds(v)) => true,
        (ColType::Host(_), _) => false,
        // A composite field is never the top-level fixed-width decimal slot.
        (ColType::FixedDecimal { .. }, v) => matches!(v, Value::Decimal(_)),
        (ColType::Scalar(s), v) => match v {
            Value::Int(n) => s.is_integer() && *n >= s.min() && *n <= s.max(),
            Value::Text(_) => *s == ScalarType::Text,
            Value::Bpchar(_) => *s == ScalarType::Bpchar,
            Value::Bool(_) => *s == ScalarType::Bool,
            Value::Decimal(_) => *s == ScalarType::Decimal,
            Value::Bytea(_) => *s == ScalarType::CarrierVarbytes,
            Value::Float32(_) => *s == ScalarType::Float32,
            Value::Float64(_) => *s == ScalarType::Float64,
            _ => false,
        },
        _ => false,
    }
}

/// `jsonb_ops` query terms (gin.md §2.1). `@>` gathers the query document's own index terms (ALL);
/// `?` the one key term; `?|` / `?&` the key terms of the array's non-NULL elements (ANY / ALL). A
/// NULL operand is provably empty; a term-less `@>` query and a key-less `?&` fall back to the full
/// scan (`{}` is contained by every object, `?& '{}'` holds for every document); a key-less `?|`
/// matches nothing.
fn jsonb_query_terms(strategy: GinStrategy, qv: &Value) -> GinQuery {
    let terms = match (strategy, qv) {
        (_, Value::Null) => return GinQuery::Empty,
        // `@?` / `@@` (gin.md §2.2): the tree PostgreSQL extracts from the path, or the full scan
        // when nothing is extractable. The path text is a jsonpath value's canonical text, already
        // compiled at resolve; a term never depends on the environment's casing table.
        (GinStrategy::JsonPathExists | GinStrategy::JsonPathMatch, Value::JsonPath(text)) => {
            let Ok(path) = crate::jsonpath::JsonPath::compile(text, None) else {
                return GinQuery::FullScan;
            };
            return match crate::gin_jsonpath::jsonpath_gin_tree(
                &path,
                strategy == GinStrategy::JsonPathExists,
            ) {
                Some(tree) => GinQuery::Tree(tree),
                None => GinQuery::FullScan,
            };
        }
        (GinStrategy::JsonContains, Value::Jsonb(doc)) => {
            let terms = crate::json::gin_jsonb_index_terms(doc);
            if terms.is_empty() {
                return GinQuery::FullScan;
            }
            terms
        }
        (GinStrategy::JsonHasKey, Value::Text(k)) => vec![crate::json::gin_jsonb_key_term(k)],
        (GinStrategy::JsonHasAnyKey | GinStrategy::JsonHasAllKeys, Value::Array(arr)) => {
            let mut terms: Vec<Vec<u8>> = arr
                .elements
                .iter()
                .filter_map(|e| match e {
                    Value::Text(k) => Some(crate::json::gin_jsonb_key_term(k)),
                    _ => None, // a NULL key is skipped (json-sql-functions.md §1.2)
                })
                .collect();
            terms.sort_unstable();
            terms.dedup();
            if terms.is_empty() {
                return if strategy == GinStrategy::JsonHasAllKeys {
                    GinQuery::FullScan
                } else {
                    GinQuery::Empty
                };
            }
            terms
        }
        _ => unreachable!("a jsonb_ops strategy's operand type is fixed by resolution"),
    };
    GinQuery::Terms(terms)
}

/// The GIN term for one non-NULL query value against an index whose elements are `elem` — the
/// element's order-preserving key encoding (gin.md §4), the same bytes the entries carry — or
/// `None` when the value can equal NO stored element. A float query value may be the OTHER float
/// width (`f64 = ANY(f32[])` compares by promoting the `f32` elements, float.md §2), so it is first
/// converted to the element width: an `f32` value widens exactly; an `f64` value narrows only when
/// it is exactly an `f32` (or NaN — every NaN is one value, float.md §3), else no `f32` element can
/// equal it. The float key canonicalizes `-0 → +0` and every NaN (encoding.md §2.8), so term
/// equality is exactly SQL float `=`. Integer and decimal compare by value (`2 = 2.0`), so a
/// value of one against elements of the other is converted too (gin.md §2 *Numeric terms*): an
/// integer becomes a decimal exactly; a decimal becomes an integer only when it is integral and in
/// the element's range, else no element can equal it. An integer outside a narrower element's range
/// equals no element either. Every other value takes the shared element term ([`gin_element_term`]),
/// which never collates or fails.
fn gin_query_term(elem: &ColType, v: &Value) -> Result<Option<Vec<u8>>> {
    if let (ColType::Host(u), Value::Host(h)) = (elem, v)
        && u.entry.class_rule.is_some()
        && !u.fits(h)
    {
        // A value the element use's class cannot hold equals no element (layout-classes.md §13.7
        // 7i item 6).
        return Ok(None);
    }
    let ColType::Scalar(scalar) = elem else {
        // An enum, composite, or jsonb query element has the column's element type (gin.md §4.6).
        return gin_element_term(elem, v).map(Some);
    };
    let scalar = *scalar;
    Ok(match (scalar, v) {
        (ScalarType::Float32, Value::Float64(x)) => {
            let narrowed = *x as f32;
            (x.is_nan() || f64::from(narrowed) == *x).then(|| encode_f32_key(narrowed))
        }
        (ScalarType::Float64, Value::Float32(x)) => Some(encode_f64_key(f64::from(*x))),
        (ScalarType::Decimal, Value::Int(n)) => Some(gin_element_term(
            elem,
            &Value::Decimal(Decimal::from_i64(*n)),
        )?),
        (_, Value::Decimal(d)) if scalar.is_integer() => {
            let integral = d.trunc_to_scale(0).cmp_value(d) == std::cmp::Ordering::Equal;
            match d.to_i64_round().filter(|_| integral) {
                Some(n) if n >= scalar.min() && n <= scalar.max() => {
                    Some(gin_element_term(elem, &Value::Int(n))?)
                }
                _ => None,
            }
        }
        (_, Value::Int(n)) if scalar.is_integer() && (*n < scalar.min() || *n > scalar.max()) => {
            None
        }
        _ => Some(gin_element_term(elem, v)?),
    })
}
