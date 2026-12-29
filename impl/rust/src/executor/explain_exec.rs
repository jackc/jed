//! EXPLAIN / EXPLAIN ANALYZE execution — the Engine methods that render a deterministic plan dump
//! (execute_explain, execute_explain_analyze, and their plan-tree walkers). Mirrors impl/go's EXPLAIN
//! execution path.

use super::*;

/// Append relation `i`'s scan-pushed filter (planner.md §3.2) to its node detail:
/// `filter:conjuncts=N`, VERBOSE `filter=<expr>`. A computed relation's otherwise-empty detail is `-`.
fn pushed_filter_detail(sp: &SelectPlan, i: usize, detail: String, verbose: bool) -> String {
    let Some(pushed) = sp.pushed_filter(i) else {
        return if detail.is_empty() {
            "-".to_string()
        } else {
            detail
        };
    };
    let part = if verbose {
        format!("filter={}", render_rexpr(pushed))
    } else {
        format!("filter:conjuncts={}", conjunct_count(pushed))
    };
    if detail.is_empty() {
        part
    } else {
        format!("{detail}; {part}")
    }
}

pub(crate) fn select_actual_root_node(sp: &SelectPlan) -> String {
    if sp.limit.is_some() || sp.offset.is_some() {
        return "Limit".to_string();
    }
    if sp.distinct_on > 0 {
        return "Distinct".to_string();
    }
    if !sp.order.is_empty()
        && !sp.phys.pk_ordered
        && sp.phys.index_order.is_none()
        && sp.phys.nearest.is_none()
        && !sp.phys.join_pk_ordered
    {
        return "Sort".to_string();
    }
    if sp.distinct {
        return "Distinct".to_string();
    }
    if sp.has_window {
        return "Window".to_string();
    }
    if sp.is_agg {
        return "Aggregate".to_string();
    }
    if sp.has_post_join_filter() {
        return "Filter".to_string();
    }
    if sp.rels.len() > 1 {
        let hash = if sp.rels.len() >= 3 && sp.phys.join_steps.len() + 1 == sp.rels.len() {
            sp.phys
                .join_steps
                .last()
                .is_some_and(|step| step.hash_join.is_some())
        } else {
            sp.rels.len() == 2 && sp.phys.hash_join.is_some()
        };
        return if hash { "Hash Join" } else { "Nested Loop" }.to_string();
    }
    let Some(rel) = sp.rels.first() else {
        return "Result".to_string();
    };
    select_actual_rel_node(rel)
}

pub(crate) fn select_actual_rel_node(rel: &PlanRel) -> String {
    if let Some(srf) = &rel.srf {
        if srf.kind.is_catalog() {
            return format!("Catalog Scan {}", rel.table_name);
        }
        return format!("SRF {}", rel.table_name);
    }
    if rel.cte.is_some() {
        return format!("CTE Scan {}", rel.table_name);
    }
    if rel.derived.is_some() {
        return subquery_node(&rel.table_name);
    }
    format!("Scan {}", rel.table_name)
}

impl Engine {
    /// Plan the inner statement and render the plan (spec/design/explain.md). Plain EXPLAIN never
    /// executes the inner statement; EXPLAIN ANALYZE (`analyze`) runs it and reports its actual cost.
    /// The EXPLAIN statement's own cost is one `row_produced` per emitted plan row.
    pub(crate) fn execute_explain(
        &mut self,
        analyze: bool,
        verbose: bool,
        costs: bool,
        lane: bool,
        inner: Statement,
        params: &[Value],
    ) -> Result<Outcome> {
        // `EXPLAIN CREATE TABLE … AS` (create-table-as.md §7) renders the plan of the query the
        // statement runs. Its checks before anything is created run first — the target, the query's
        // analysis, the name — and an `IF NOT EXISTS` that skips a taken name renders no plan. Only
        // ANALYZE runs the statement itself.
        let (inner, run) = match inner {
            Statement::CreateTable(ct) if ct.as_query.is_some() => {
                if self.ctas_prepare(&ct, params)?.is_none() {
                    let ct = Statement::CreateTable(ct);
                    return self.explain_outcome(Vec::new(), analyze, costs, lane, &ct);
                }
                let query = &ct.as_query.as_ref().expect("checked above").query;
                (
                    super::create_table_as::ctas_query_statement(query),
                    Some(Statement::CreateTable(ct)),
                )
            }
            // `EXPLAIN CREATE MATERIALIZED VIEW` (materialized-views.md §7) renders its body's plan
            // after the checks before anything is created; only ANALYZE creates it.
            Statement::CreateView(cv) if cv.materialized => {
                let Some(body) = self.matview_prepared_body(&cv)? else {
                    let cv = Statement::CreateView(cv);
                    return self.explain_outcome(Vec::new(), analyze, costs, lane, &cv);
                };
                (
                    super::create_table_as::ctas_query_statement(&body),
                    Some(Statement::CreateView(cv)),
                )
            }
            inner => (inner, None),
        };
        // Bound values make EXPLAIN show the custom plan (estimator.md §6.1): a probe pass types
        // each `$N`, then every planning pass below — and an ANALYZE's execution — sees the values.
        // A `$N` still renders symbolically. Without values a `$N` is planned unbound.
        let mut planning = plan_params::begin();
        if !params.is_empty() {
            let types = self.explain_param_types(&inner, &planning)?.finalize()?;
            let bound = bind_params(params, &types, &self.input_zone())?;
            planning.bind(&bound);
        }
        if analyze {
            return self.execute_explain_analyze(verbose, costs, lane, inner, run, params);
        }
        let estimates = self
            .estimate_explain(&inner)?
            .into_iter()
            .map(|estimate| (estimate.rows, estimate.cost()))
            .collect();
        let mut r = ExplainRender::with_estimates(estimates);
        r.verbose = verbose;
        self.render_explain(&mut r, &inner, 0)?;
        self.explain_outcome(r.rows, analyze, costs, lane, run.as_ref().unwrap_or(&inner))
    }

    /// Estimates omit VALUES slots, assignments, conflict actions and RETURNING. Use the
    /// writable WITH typing pass, which stops each write at its bind point.
    fn explain_param_types(
        &mut self,
        inner: &Statement,
        planning: &plan_params::Planning,
    ) -> Result<ParamTypes> {
        let mut types = ParamTypes::default();
        let body = match inner {
            Statement::With(wq) if with_has_dml(wq) => {
                let (bindings, modes, _) = self.plan_explain_with_dml(wq, &mut types)?;
                return self.type_dml_parts(DmStmt::from_body(&wq.body), &modes, &bindings, types);
            }
            Statement::Insert(ins) => DmStmt::Insert(Box::new(ins.clone())),
            Statement::Update(upd) => DmStmt::Update(Box::new(upd.clone())),
            Statement::Delete(del) => DmStmt::Delete(Box::new(del.clone())),
            Statement::Merge(m) => DmStmt::Merge(Box::new(m.clone())),
            _ => {
                self.plan_explain_inner(inner)?;
                types.types = planning.probe_types();
                return Ok(types);
            }
        };
        self.type_dml_parts(Some(body), &[], &[], types)
    }

    /// Render the plan AND run the inner statement, reporting the inner's ACTUAL accrued cost + row
    /// count on an `Analyze` root node (spec/design/explain.md §3). The plan is rendered from the
    /// pre-execution catalog; then the inner statement executes for real (a DML inner mutates, and
    /// the outer autocommit commits it — EXPLAIN ANALYZE of a write IS a write, classified by
    /// [`stmt_is_write`]). Privileges + the lifetime budget were already admitted on the EXPLAIN, and
    /// the write gate / commit are the outer autocommit's, so the inner runs through the raw
    /// [`Self::dispatch_stmt_body`]. The EXPLAIN statement's OWN cost is one `row_produced` per plan
    /// row (independent of the inner cost, which appears only in the root). `run`, when given, is the
    /// statement executed in place of the rendered `inner` — a `CREATE TABLE … AS`, whose rendered
    /// plan is its query's (create-table-as.md §7).
    pub(crate) fn execute_explain_analyze(
        &mut self,
        verbose: bool,
        costs: bool,
        lane: bool,
        inner: Statement,
        run: Option<Statement>,
        params: &[Value],
    ) -> Result<Outcome> {
        // Execute the inner statement for real, capturing its actual accrued cost + row count.
        let inner_for_output = run.clone().unwrap_or_else(|| inner.clone());
        let account = self.session.query_account();
        let before_read = account.used.get();
        let previous = std::mem::replace(&mut self.session.capture_plan, true);
        let read = self
            .try_scan_query(&inner_for_output, params, None)
            .and_then(|rows| match rows {
                Some(_) => Ok(rows),
                None => self.try_deferred_query(&inner_for_output, params, None),
            });
        self.session.capture_plan = previous;
        let read = read?;
        let native = read.is_some() && matches!(inner_for_output, Statement::Select(_)) && !verbose;
        let mut estimates = if native {
            Vec::new()
        } else {
            self.estimate_explain(&inner)?
                .into_iter()
                .map(|e| (e.rows, e.cost()))
                .collect::<Vec<_>>()
        };
        let mut body = ExplainRender::with_estimates(estimates.clone());
        if !native {
            body.verbose = verbose;
            if read.is_none() {
                body.plan = Some(Vec::new());
            }
            self.render_explain(&mut body, &inner, 0)?;
        }
        let (inner_cost, actual_rows) = if let Some(mut rows) = read {
            for row in rows.by_ref() {
                row?;
            }
            let stats = rows.stats();
            if native {
                estimates.extend(
                    stats
                        .plan
                        .first()
                        .map(|op| (op.estimated_rows, op.estimated_cost)),
                );
                for op in stats.plan {
                    body.rows.push(vec![
                        Value::Int(op.depth),
                        Value::Text(op.node.clone()),
                        Value::Text(op.detail.clone()),
                        Value::Int(op.estimated_rows),
                        Value::Int(op.estimated_cost),
                        Value::Int(op.actual_cost),
                    ]);
                }
            } else {
                for (row, node) in body.rows.iter_mut().zip(stats.plan) {
                    row[5] = Value::Int(node.actual_cost);
                    if verbose {
                        row.extend(
                            [
                                node.actual_rows,
                                node.input_rows,
                                node.rows_removed,
                                node.loops,
                                node.hash_build_rows,
                                node.hash_probe_rows,
                            ]
                            .map(|n| Value::Int(n.map_or(-1, |n| n as i64))),
                        );
                    }
                }
            }
            // The read's buffers and folds cannot outlive it (memory.md §5.3).
            let result = (stats.actual_cost, stats.actual_rows);
            drop(rows);
            account.release(account.used.get() - before_read);
            result
        } else {
            self.explain_actual
                .replace(Some(ActualCostProfile::default()));
            let inner_result = self.dispatch_stmt_body(run.unwrap_or(inner), params);
            let profile = self.explain_actual.replace(None).unwrap_or_default();
            let inner_out = inner_result?;
            let actual_rows = match &inner_out {
                // A DML statement without RETURNING reports its affected-row count; a query its row count.
                Outcome::Statement { rows_affected, .. } => rows_affected.unwrap_or(0),
                Outcome::Query { rows, .. } => rows.len() as i64,
            };
            // The analyzed statement's result is counted, then discarded (memory.md §5.3).
            if let Outcome::Query { rows, .. } = &inner_out {
                let acct = self.session.query_account();
                acct.release(acct.measure_rows(rows));
            }
            let inner_cost = inner_out.cost();
            let mut nodes = body.plan.take().unwrap();
            profile.apply(&mut nodes, inner_cost, false);
            if verbose {
                crate::PlanNode::finish_rows(&mut nodes, actual_rows);
            }
            for op in nodes {
                let mut row = vec![
                    Value::Int(op.depth),
                    Value::Text(op.node),
                    Value::Text(op.detail),
                    Value::Int(op.estimated_rows),
                    Value::Int(op.estimated_cost),
                    Value::Int(op.actual_cost),
                ];
                if verbose {
                    row.extend(
                        [
                            op.actual_rows,
                            op.input_rows,
                            op.rows_removed,
                            op.loops,
                            op.hash_build_rows,
                            op.hash_probe_rows,
                        ]
                        .map(|n| Value::Int(n.map_or(-1, |n| n as i64))),
                    );
                }
                body.rows.push(row);
            }
            (inner_cost, actual_rows)
        };
        // Assemble: the Analyze root carries the actual figures; the plan tree sits one level deeper.
        let mut r = ExplainRender::with_estimates(estimates.first().copied().into_iter().collect());
        r.actual.push(inner_cost);
        r.emit(
            0,
            "Analyze",
            format!("cost={inner_cost} rows={actual_rows}"),
        );
        if verbose {
            r.rows[0].extend([actual_rows, actual_rows, -1, 1, -1, -1].map(Value::Int));
        }
        for (i, mut row) in body.rows.into_iter().enumerate() {
            let Value::Int(depth) = &mut row[0] else {
                unreachable!()
            };
            *depth += 1;
            if verbose && row.len() == 6 {
                let counts = if i == 0 {
                    [actual_rows, -1, -1, 1, -1, -1]
                } else {
                    [-1; 6]
                };
                row.extend(counts.map(Value::Int));
            }
            r.rows.push(row);
        }
        self.explain_outcome(r.rows, true, costs, lane, &inner_for_output)
    }

    /// Wrap rendered plan rows as a query Outcome, charging the EXPLAIN's own cost — one
    /// `row_produced` per emitted plan row (a deterministic function of the plan-row count).
    pub(crate) fn explain_outcome(
        &self,
        rows: Vec<Vec<Value>>,
        analyze: bool,
        costs: bool,
        with_lane: bool,
        inner: &Statement,
    ) -> Result<Outcome> {
        let mut meter = self.session.new_meter();
        meter.charge(COSTS.row_produced * rows.len() as i64);
        let mut column_names = vec![
            "depth".to_string(),
            "node".to_string(),
            "detail".to_string(),
        ];
        let mut column_types = vec!["i32".to_string(), "text".to_string(), "text".to_string()];
        if costs {
            column_names.extend(["est_rows".to_string(), "est_cost".to_string()]);
            column_types.extend(["i64".to_string(), "i64".to_string()]);
        }
        if analyze {
            column_names.push("actual_cost".to_string());
            column_types.push("i64".to_string());
            if rows.first().is_some_and(|row| row.len() > 6) {
                for field in [
                    "actual_rows",
                    "input_rows",
                    "rows_removed",
                    "loops",
                    "hash_build_rows",
                    "hash_probe_rows",
                ] {
                    column_names.push(field.to_string());
                    column_types.push("i64".to_string());
                }
            }
        }
        if with_lane {
            column_names.push("lane".to_string());
            column_types.push("text".to_string());
        }
        let lane = with_lane.then(|| self.explain_lane(inner));
        let rows = rows
            .into_iter()
            .map(|row| {
                let mut out = row[..3].to_vec();
                if costs {
                    out.extend_from_slice(&row[3..5]);
                }
                if analyze {
                    out.extend_from_slice(&row[5..]);
                }
                if let Some(lane) = &lane {
                    out.push(Value::Text(lane.clone()));
                }
                out
            })
            .collect::<Vec<_>>();
        for row in &rows {
            meter.admit_row(row)?; // the EXPLAIN result rows (memory.md §5.1)
        }
        Ok(Outcome::Query {
            column_names,
            column_types,
            rows,
            cost: meter.accrued,
        })
    }

    fn explain_lane(&self, inner: &Statement) -> String {
        // Public Query checks write classification before either lazy lane. Sequence-mutating SELECTs
        // and top-level WITH statements containing DML therefore use the buffered write dispatcher.
        if self.stmt_is_write_with_views(inner) {
            return "buffered".to_string();
        }
        if matches!(inner, Statement::With(_) | Statement::SetOp(_)) {
            return "deferred".to_string();
        }
        if let Statement::Select(_) = inner
            && let Ok(QueryPlan::Select(sp)) = self.plan_explain_inner(inner)
            && pull_streaming_scan_eligible(&sp)
        {
            return "streaming".to_string();
        }
        "buffered".to_string()
    }

    /// Render the plan for the inner statement (spec/design/explain.md). A DML statement is rendered
    /// plan-only (never executing, so an EXPLAIN of a DELETE deletes nothing); a read query is
    /// planned by [`Self::plan_explain_inner`] and walked by [`Self::render_query_plan`].
    pub(crate) fn render_explain(
        &self,
        r: &mut ExplainRender,
        inner: &Statement,
        depth: i64,
    ) -> Result<()> {
        self.render_explain_with_bindings(r, inner, depth, &[])
    }

    fn render_explain_with_bindings(
        &self,
        r: &mut ExplainRender,
        inner: &Statement,
        depth: i64,
        bindings: &[&CteBinding],
    ) -> Result<()> {
        match inner {
            Statement::Insert(ins) => self.explain_insert(r, ins, depth, bindings),
            Statement::Update(upd) => self.explain_update(r, upd, depth, bindings),
            Statement::Delete(del) => self.explain_delete(r, del, depth, bindings),
            Statement::Merge(m) => self.explain_merge(r, m, depth, bindings),
            Statement::With(wq) if with_has_dml(wq) => self.render_explain_with_dml(r, wq, depth),
            _ => {
                let qp = self.plan_explain_inner(inner)?;
                // A top-level pure WITH is orchestrated directly by run_with rather than
                // exec_query_plan. Its wrapper is frame 0; only CTE/body query plans open frames.
                if matches!(inner, Statement::With(_))
                    && let QueryPlan::With(wp) = &qp
                {
                    return self.render_with_plan(r, wp, depth);
                }
                self.render_query_plan(r, &qp, depth)
            }
        }
    }

    pub(crate) fn plan_explain_with_dml(
        &self,
        wq: &WithQuery,
        ptypes: &mut ParamTypes,
    ) -> Result<(Vec<CteBinding>, Vec<CteMode>, Option<QueryPlan>)> {
        let mut bindings = self.plan_cte_bindings(
            &wq.ctes,
            wq.recursive,
            &[],
            None,
            ptypes,
            CtePrimary::Body(&wq.body),
        )?;
        let primary = match &wq.body {
            CteBody::Query(query) => {
                let visible: Vec<&CteBinding> = bindings.iter().collect();
                Some(self.plan_query(query, None, &visible, ptypes)?)
            }
            _ => None,
        };
        for cte in &wq.ctes {
            if cte.body.is_data_modifying() {
                add_dml_cte_refs(&bindings, &cte.body);
            }
        }
        if wq.body.is_data_modifying() {
            add_dml_cte_refs(&bindings, &wq.body);
        }
        let modes = cte_modes(&mut bindings);
        Ok((bindings, modes, primary))
    }

    fn render_explain_with_dml(
        &self,
        r: &mut ExplainRender,
        wq: &WithQuery,
        depth: i64,
    ) -> Result<()> {
        let (bindings, modes, primary) =
            self.plan_explain_with_dml(wq, &mut ParamTypes::default())?;
        r.emit(depth, "WITH", format!("ctes={}", bindings.len()));
        for (i, binding) in bindings.iter().enumerate() {
            r.emit(
                depth + 1,
                format!("CTE {}", binding.name),
                cte_detail(binding, modes[i]),
            );
            match &binding.source {
                // A write's reference may be planned later in this traversal (planner.md §3.4).
                CteSource::Query(_) if binding.at_reference => {}
                CteSource::Query(plan) => self.render_query_plan(r, plan, depth + 2)?,
                CteSource::Dml(dm) => match &dm.stmt {
                    DmStmt::Insert(insert) => {
                        let visible: Vec<&CteBinding> = bindings[..i].iter().collect();
                        self.explain_insert(r, insert, depth + 2, &visible)?
                    }
                    DmStmt::Update(update) => {
                        let visible: Vec<&CteBinding> = bindings[..i].iter().collect();
                        self.explain_update(r, update, depth + 2, &visible)?
                    }
                    DmStmt::Delete(delete) => {
                        let visible: Vec<&CteBinding> = bindings[..i].iter().collect();
                        self.explain_delete(r, delete, depth + 2, &visible)?
                    }
                    DmStmt::Merge(merge) => {
                        let visible: Vec<&CteBinding> = bindings[..i].iter().collect();
                        self.explain_merge(r, merge, depth + 2, &visible)?
                    }
                },
            }
        }
        if let Some(primary) = primary {
            return self.render_query_plan(r, &primary, depth + 1);
        }
        let visible: Vec<&CteBinding> = bindings.iter().collect();
        match &wq.body {
            CteBody::Insert(insert) => self.explain_insert(r, insert, depth + 1, &visible),
            CteBody::Update(update) => self.explain_update(r, update, depth + 1, &visible),
            CteBody::Delete(delete) => self.explain_delete(r, delete, depth + 1, &visible),
            CteBody::Merge(merge) => self.explain_merge(r, merge, depth + 1, &visible),
            CteBody::Query(_) => unreachable!("a query primary was planned above"),
        }
    }

    /// Render an INSERT plan: the Insert root (with an ON CONFLICT note), then the row source — a
    /// planned SELECT subtree (INSERT … SELECT) or a Values leaf (INSERT … VALUES). Resolves the
    /// source but never writes.
    pub(crate) fn explain_insert(
        &self,
        r: &mut ExplainRender,
        ins: &Insert,
        depth: i64,
        bindings: &[&CteBinding],
    ) -> Result<()> {
        // A write through an updatable view renders its base-table statement (views.md §15.5).
        let mut ins = ins.clone();
        self.rewrite_insert_target(&mut ins)?;
        let ins = &ins;
        if self.table(&ins.table).is_none() {
            return Err(EngineError::new(
                SqlState::UndefinedTable,
                format!("table does not exist: {}", ins.table),
            )
            .at_target(ins.table_pos.0));
        }
        r.emit(depth, format!("Insert {}", ins.table), insert_detail(ins));
        match &ins.source {
            InsertSource::Query(source) => {
                let mut ptypes = ParamTypes::default();
                let plan = self.plan_query(source, None, bindings, &mut ptypes)?;
                self.render_query_plan(r, &plan, depth + 1)
            }
            InsertSource::Values(rows) => {
                r.emit(depth + 1, "Values", format!("rows={}", rows.len()));
                Ok(())
            }
        }
    }

    /// Render an UPDATE plan: the Update root (with the assignment count), the residual Filter, then
    /// the target scan with its chosen access path. Resolves the WHERE + the scan bound via the same
    /// detectors the executor uses, but never writes.
    pub(crate) fn explain_update(
        &self,
        r: &mut ExplainRender,
        upd: &Update,
        depth: i64,
        bindings: &[&CteBinding],
    ) -> Result<()> {
        // A write through an updatable view renders its base-table statement (views.md §15.5).
        let mut upd = upd.clone();
        let vw = self.rewrite_update_target(&mut upd)?;
        let upd = &upd;
        let table = self.table(&upd.table).ok_or_else(|| {
            EngineError::new(
                SqlState::UndefinedTable,
                format!("table does not exist: {}", upd.table),
            )
            .at_target(upd.table_pos.0)
        })?;
        let (filter, mask) = self.explain_update_target(table, upd, bindings, vw.as_ref())?;
        r.emit(
            depth,
            format!("Update {}", upd.table),
            format!("sets={}", upd.assignments.len()),
        );
        self.render_dml_scan(r, table, &upd.table, filter.as_ref(), &mask, depth + 1);
        Ok(())
    }

    /// Render a MERGE plan (spec/design/merge.md §12, explain.md §4): the Merge root, the matching
    /// loop — a left `Nested Loop` over the source subtree and the per-source-row target probe `Scan`
    /// — and, with a NOT MATCHED BY SOURCE clause, the full target `Scan`. A joined UPDATE / DELETE
    /// (grammar.md §64) renders the same tree under its own root. Resolves the statement but never
    /// writes.
    pub(crate) fn explain_merge(
        &self,
        r: &mut ExplainRender,
        m: &Merge,
        depth: i64,
        bindings: &[&CteBinding],
    ) -> Result<()> {
        // A MERGE into a view renders its base-table statement (views.md §15.5).
        let mut m = m.clone();
        let mv = self.merge_target(&mut m)?;
        let m = &m;
        let table = self.merge_table(m);
        let plan =
            self.plan_merge_detached(m, table, mv.as_ref(), bindings, &mut ParamTypes::default())?;
        let detail = if m.origin == crate::ast::MergeOrigin::Merge {
            format!("when={}", m.clauses.len())
        } else {
            "joined".to_string()
        };
        r.emit(depth, super::merge::merge_root_node(m), detail);
        let on = if r.verbose {
            format!("on={}", render_rexpr(plan.on()))
        } else {
            format!("on:conjuncts={}", conjunct_count(plan.on()))
        };
        match plan.hash() {
            Some(hash) => r.emit(
                depth + 1,
                "Hash Join",
                format!("left; keys={}; {on}", hash.keys.len()),
            ),
            None => r.emit(depth + 1, "Nested Loop", format!("left; {on}")),
        }
        self.render_query_plan(r, plan.source(), depth + 2)?;
        let mask = super::merge::merge_touched(&plan, table.columns.len());
        let probe = plan.probe();
        let bound = self
            .plan_mutation_scan(
                m.db.as_deref(),
                table,
                Some(probe),
                where_contradicts(Some(probe)),
            )
            .bound;
        r.emit(
            depth + 2,
            format!("Scan {}", table.name),
            self.scan_detail(&table.name, bound.as_ref(), false, &mask),
        );
        if plan.has_by_source() {
            self.render_dml_scan(
                r,
                table,
                &table.name,
                plan.target_filter(),
                &mask,
                depth + 1,
            );
        }
        Ok(())
    }

    /// Render a DELETE plan: the Delete root, the residual Filter, then the target scan with its
    /// chosen access path. Resolves the WHERE + the scan bound but never writes.
    pub(crate) fn explain_delete(
        &self,
        r: &mut ExplainRender,
        del: &Delete,
        depth: i64,
        bindings: &[&CteBinding],
    ) -> Result<()> {
        // A write through an updatable view renders its base-table statement (views.md §15.5).
        let mut del = del.clone();
        let vw = self.rewrite_delete_target(&mut del)?;
        let del = &del;
        let table = self.table(&del.table).ok_or_else(|| {
            EngineError::new(
                SqlState::UndefinedTable,
                format!("table does not exist: {}", del.table),
            )
            .at_target(del.table_pos.0)
        })?;
        let (filter, mask) = self.explain_delete_target(table, del, bindings, vw.as_ref())?;
        r.emit(depth, format!("Delete {}", del.table), "-");
        self.render_dml_scan(r, table, &del.table, filter.as_ref(), &mask, depth + 1);
        Ok(())
    }

    /// Resolve an UPDATE/DELETE WHERE predicate against a single-table scope (the same prologue the
    /// executors use), or `None` for a bare (no-WHERE) statement. A write through a view puts its
    /// views' WHERE clauses first (views.md §15.2).
    fn explain_dml_filter(
        &self,
        table: &Table,
        where_: Option<&Expr>,
        bindings: &[&CteBinding],
        vw: Option<&ViewWrite>,
        alias: Option<&str>,
        ptypes: &mut ParamTypes,
    ) -> Result<Option<RExpr>> {
        let mut scope = Scope::write_target(self, table, vw, alias);
        scope.ctes = bindings;
        let mut filter = self.resolve_write_filter(&scope, table, vw, where_, ptypes)?;
        if let Some(f) = filter.as_mut() {
            self.mark_uncorrelated_for_explain(f);
        }
        Ok(filter)
    }

    /// Run execution's uncorrelated pass over a DML filter in mark-only mode, so DML EXPLAIN plans
    /// the same filter execution does before it chooses the target's access path (estimator.md
    /// §9.3): each uncorrelated subquery becomes an unrun shared slot, which is a constant GIN /
    /// GiST operand and estimates as an unknown value. Nothing runs: plain EXPLAIN never executes a
    /// subquery, so a key-bound IN source has no values here, while execution has run it.
    fn mark_uncorrelated_for_explain(&self, filter: &mut RExpr) {
        self.explain_mark_only.set(true);
        let mut ignored = 0i64;
        // Marking alone cannot fail.
        let _ = self.fold_uncorrelated_in_filter(filter, &[], CteCtx::empty(), &mut ignored);
        self.explain_mark_only.set(false);
    }

    /// Emit the residual Filter (when present) and the target Scan for an UPDATE/DELETE, choosing the
    /// access path with the SAME detectors the executor uses (PK bound, then GIN, then GiST —
    /// UPDATE/DELETE do not use secondary B-tree index bounds, indexes.md §5). The scan detail also
    /// reports the statement's resolved touched-set width.
    pub(crate) fn render_dml_scan(
        &self,
        r: &mut ExplainRender,
        table: &Table,
        name: &str,
        filter: Option<&RExpr>,
        mask: &[bool],
        depth: i64,
    ) {
        let mut d = depth;
        if let Some(f) = filter {
            let mut detail = if r.verbose {
                format!("filter={}", render_rexpr(f))
            } else {
                format!("conjuncts={}", conjunct_count(f))
            };
            if where_contradicts(Some(f)) {
                detail.push_str("; contradiction");
            }
            r.emit(d, "Filter", detail);
            d += 1;
        }
        let bound = self.dml_scan_bound(table, filter);
        r.emit(
            d,
            format!("Scan {name}"),
            self.scan_detail(name, bound.as_ref(), false, mask),
        );
    }

    pub(super) fn explain_delete_target(
        &self,
        table: &Table,
        del: &Delete,
        bindings: &[&CteBinding],
        vw: Option<&ViewWrite>,
    ) -> Result<(Option<RExpr>, Vec<bool>)> {
        let mut ptypes = ParamTypes::default();
        let filter = self.explain_dml_filter(
            table,
            del.filter.as_ref(),
            bindings,
            vw,
            del.alias.as_deref(),
            &mut ptypes,
        )?;
        let mut mask = vec![false; table.columns.len()];
        if let Some(filter) = &filter {
            collect_touched(filter, 0, &mut mask);
        }
        if let Some(items) = &del.returning {
            let (nodes, _, _) = self.resolve_returning(
                del.db.as_deref(),
                &del.table,
                items,
                ReturningKind::Delete,
                bindings,
                &mut ptypes,
                vw,
                del.alias.as_deref(),
            )?;
            let mut ret_mask = vec![false; 2 * mask.len()];
            for node in &nodes {
                collect_touched(node, 0, &mut ret_mask);
            }
            for (i, touched) in mask.iter_mut().enumerate() {
                *touched |= ret_mask[i];
            }
        }
        Ok((filter, mask))
    }

    /// Resolve SET, WHERE and RETURNING in execution order. An earlier occurrence of a
    /// parameter can select an overload in a later clause, even during estimation.
    pub(super) fn explain_update_target(
        &self,
        table: &Table,
        upd: &Update,
        bindings: &[&CteBinding],
        vw: Option<&ViewWrite>,
    ) -> Result<(Option<RExpr>, Vec<bool>)> {
        let mut mask = vec![false; table.columns.len()];
        let mut scope = Scope::write_target(self, table, vw, upd.alias.as_deref());
        scope.ctes = bindings;
        let mut ptypes = ParamTypes::default();
        let mut assigned = vec![false; mask.len()];
        for assignment in &upd.assignments {
            let idx = assigned_column(table, assignment)?;
            assigned[idx] = true;
            if assignment.is_default {
                continue;
            }
            let col = &table.columns[idx];
            let source = match &col.ty {
                Type::Scalar(target) => {
                    resolve(
                        &scope,
                        &assignment.value,
                        Some(*target),
                        &mut AggCtx::Forbidden,
                        &mut ptypes,
                    )?
                    .0
                }
                Type::Composite(_)
                | Type::Range(_)
                | Type::Array(_)
                | Type::Record(_)
                | Type::Enum(_)
                | Type::Host(_) => resolve_container_update(
                    &scope,
                    col,
                    &assignment.value,
                    &mut AggCtx::Forbidden,
                    &mut ptypes,
                )?,
            };
            collect_touched(&source, 0, &mut mask);
        }
        let filter = self.explain_dml_filter(
            table,
            upd.filter.as_ref(),
            bindings,
            vw,
            upd.alias.as_deref(),
            &mut ptypes,
        )?;
        if let Some(filter) = &filter {
            collect_touched(filter, 0, &mut mask);
        }
        if let Some(items) = &upd.returning {
            let (nodes, _, _) = self.resolve_returning(
                upd.db.as_deref(),
                &upd.table,
                items,
                ReturningKind::Update,
                bindings,
                &mut ptypes,
                vw,
                upd.alias.as_deref(),
            )?;
            let n = mask.len();
            let mut ret_mask = vec![false; 2 * n];
            for node in &nodes {
                collect_touched(node, 0, &mut ret_mask);
            }
            for i in 0..n {
                mask[i] |= ret_mask[n + i] || (ret_mask[i] && !assigned[i]);
            }
        }
        Ok((filter, mask))
    }

    /// EXPLAIN compatibility wrapper over the typed mutation physical plan used by execution. The
    /// unqualified explain surface has no database qualifier.
    pub(crate) fn dml_scan_bound(
        &self,
        table: &Table,
        filter: Option<&RExpr>,
    ) -> Option<ScanBound> {
        self.plan_mutation_scan(None, table, filter, where_contradicts(filter))
            .bound
    }

    /// Resolve the inner statement into a [`QueryPlan`] WITHOUT executing it — the read-query forms
    /// (SELECT, a top-level set operation, and a read-only top-level WITH). A top-level WITH is
    /// planned as a nested WITH expression (there are no enclosing CTEs to inherit at the top level),
    /// which produces the same [`WithPlan`] to render.
    pub(crate) fn plan_explain_inner(&self, inner: &Statement) -> Result<QueryPlan> {
        let mut ptypes = ParamTypes::default();
        match inner {
            Statement::Select(sel) => self.plan_query(
                &QueryExpr::Select(Box::new(sel.clone())),
                None,
                &[],
                &mut ptypes,
            ),
            Statement::SetOp(so) => self.plan_query(
                &QueryExpr::SetOp(Box::new(so.clone())),
                None,
                &[],
                &mut ptypes,
            ),
            Statement::With(wq) => {
                let Some(body) = wq.body.as_query() else {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        "writable WITH requires the DML EXPLAIN renderer",
                    ));
                };
                let we = WithExpr {
                    ctes: wq.ctes.clone(),
                    recursive: wq.recursive,
                    body: Box::new(body.clone()),
                };
                let wp = self.plan_with_expr(&we, None, &[], &mut ptypes)?;
                Ok(QueryPlan::With(Box::new(wp)))
            }
            _ => Err(EngineError::new(
                SqlState::FeatureNotSupported,
                "EXPLAIN of this statement is not yet supported",
            )),
        }
    }

    /// Walk a [`QueryPlan`] arm at the given depth: a SELECT plan, a set operation, a VALUES
    /// relation, or a WITH plan.
    pub(crate) fn render_query_plan(
        &self,
        r: &mut ExplainRender,
        qp: &QueryPlan,
        depth: i64,
    ) -> Result<()> {
        r.frame_depth += 1;
        let result = match qp {
            QueryPlan::Select(sp) => self.render_select_plan(r, sp, depth),
            QueryPlan::SetOp(sop) => self.render_set_op_plan(r, sop, depth),
            QueryPlan::Values(vp) => {
                self.render_values_plan(r, vp, depth);
                Ok(())
            }
            QueryPlan::With(wp) => self.render_with_plan(r, wp, depth),
        };
        r.frame_depth -= 1;
        result
    }

    /// Emit a [`SelectPlan`]'s nodes in operator order — outermost first, each the pre-order parent
    /// of the next, so the tree reads top-down as the pipeline reads bottom-up: Limit, Sort, Distinct,
    /// Window, Aggregate, Filter (WHERE), then the FROM tree. A Sort is emitted only when the order is
    /// NOT elided; an elided ORDER BY (served by scan / index / join order) is noted on the FROM tree's
    /// top node instead (spec/design/explain.md §5).
    pub(crate) fn render_select_plan(
        &self,
        r: &mut ExplainRender,
        sp: &SelectPlan,
        depth: i64,
    ) -> Result<()> {
        let start = r.plan.as_ref().map_or(r.rows.len(), Vec::len);
        let mut d = depth;
        if sp.limit.is_some() || sp.offset.is_some() {
            r.emit(d, "Limit", limit_detail(sp.limit, sp.offset));
            d += 1;
        }
        // A DISTINCT ON dedups after its sort, so its Distinct renders above the Sort (explain.md §4).
        if sp.distinct_on > 0 {
            r.emit(d, "Distinct", format!("on={}", sp.distinct_on));
            d += 1;
        }
        let mut order_note = String::new();
        if !sp.order.is_empty() && sp.phys.nearest.is_none() {
            if sp.phys.pk_ordered {
                order_note = "pk ordered".to_string();
                if sp.phys.pk_reverse {
                    order_note.push_str(" (reverse)");
                }
            } else if let Some(io) = &sp.phys.index_order {
                order_note = format!("index order: {}", io.name_key);
                if io.reverse {
                    order_note.push_str(" (reverse)");
                }
            } else if sp.phys.join_pk_ordered {
                order_note = "join pk ordered".to_string();
            } else {
                let mut detail = format!("keys={}", sp.order.len());
                if let Some(k) = sp.phys.top_k {
                    detail.push_str(&format!(", top-k={k}"));
                }
                r.emit(d, "Sort", detail);
                d += 1;
            }
        }
        if sp.distinct {
            r.emit(d, "Distinct", "-");
            d += 1;
        }
        if sp.has_window {
            r.emit(d, "Window", format!("funcs={}", sp.window_specs.len()));
            d += 1;
        }
        if sp.is_agg {
            r.emit(d, "Aggregate", agg_detail(sp, r.verbose));
            d += 1;
        }
        if let Some(f) = sp.post_join_filter() {
            let mut detail = if r.verbose {
                format!("filter={}", f.render())
            } else {
                format!("conjuncts={}", f.conjunct_count())
            };
            if sp.where_contradiction() {
                detail.push_str("; contradiction");
            }
            for join in &sp.phys.existence_filters {
                detail.push_str(join.explain());
            }
            r.emit(d, "Filter", detail);
            d += 1;
        }
        self.render_from(r, sp, d, &order_note)?;
        if r.verbose && r.plan.as_ref().map_or(r.rows.len(), Vec::len) > start {
            let output = format!(
                "output=[{}]",
                sp.projections
                    .iter()
                    .map(render_rexpr)
                    .collect::<Vec<_>>()
                    .join(", ")
            );
            if let Some(nodes) = &mut r.plan {
                let detail = &mut nodes[start].detail;
                if detail == "-" {
                    *detail = output;
                } else {
                    detail.push_str("; ");
                    detail.push_str(&output);
                }
                return Ok(());
            }
            let detail = match &r.rows[start][2] {
                Value::Text(s) if s != "-" => format!("{s}; {output}"),
                _ => output,
            };
            r.rows[start][2] = Value::Text(detail);
        }
        Ok(())
    }

    /// Emit the FROM tree: a left-deep chain of physical joins over the plan's relations, or a
    /// single relation leaf, or a Result node for a FROM-less query. `order_note`, when non-empty,
    /// records an elided ORDER BY on the tree's top node.
    pub(crate) fn render_from(
        &self,
        r: &mut ExplainRender,
        sp: &SelectPlan,
        depth: i64,
        order_note: &str,
    ) -> Result<()> {
        let n = sp.rels.len();
        if n == 0 {
            r.emit(depth, "Result", with_note("-", order_note));
            return Ok(());
        }
        self.render_join_tree(r, sp, n, depth, order_note)
    }

    /// Emit the left-deep join over the first `n` relations: the outermost node is the last join
    /// (`joins[n-2]`), whose left subtree is the join over the first `n-1` relations and whose right
    /// child is `rels[n-1]`. `note` tags the outermost node with an elided ORDER BY.
    pub(crate) fn render_join_tree(
        &self,
        r: &mut ExplainRender,
        sp: &SelectPlan,
        n: usize,
        depth: i64,
        note: &str,
    ) -> Result<()> {
        if sp.phys.relation_order.len() == sp.rels.len()
            && sp.phys.join_steps.len() + 1 == sp.rels.len()
            && sp.rels.len() >= 3
        {
            return self.render_nway_join_tree(r, sp, n, depth, note);
        }
        if n == 1 {
            return self.render_rel_leaf(r, sp, 0, depth, note);
        }
        // The join renders its residual ON; conjuncts pushed to a relation render there
        // (planner.md §3.3).
        let kind = sp.joins[n - 2].kind;
        let on = sp.join_on(n - 2);
        let (node, detail) = if n == 2 {
            match &sp.phys.hash_join {
                Some(hash) => (
                    "Hash Join",
                    match &on {
                        Some(on) if r.verbose => format!(
                            "{}; keys={}; on={}",
                            join_kind_text(kind),
                            hash.keys.len(),
                            on.render()
                        ),
                        Some(on) => format!(
                            "{}; keys={}; on:conjuncts={}",
                            join_kind_text(kind),
                            hash.keys.len(),
                            on.conjunct_count()
                        ),
                        None => format!("{}; keys={}", join_kind_text(kind), hash.keys.len()),
                    },
                ),
                None => ("Nested Loop", join_detail(kind, on.as_ref(), r.verbose)),
            }
        } else {
            ("Nested Loop", join_detail(kind, on.as_ref(), r.verbose))
        };
        r.emit(depth, node, with_note(detail, note));
        if n == 2 && sp.phys.relation_order.len() == 2 {
            self.render_rel_leaf(r, sp, sp.phys.relation_order[0], depth + 1, "")?;
            return self.render_rel_leaf(r, sp, sp.phys.relation_order[1], depth + 1, "");
        }
        self.render_join_tree(r, sp, n - 1, depth + 1, "")?;
        self.render_rel_leaf(r, sp, n - 1, depth + 1, "")
    }

    fn render_nway_join_tree(
        &self,
        r: &mut ExplainRender,
        sp: &SelectPlan,
        n: usize,
        depth: i64,
        note: &str,
    ) -> Result<()> {
        if n == 1 {
            return self.render_rel_leaf(r, sp, sp.phys.relation_order[0], depth, note);
        }
        let step = &sp.phys.join_steps[n - 2];
        // Each join's residual ON (planner.md §3.3).
        let ons: Vec<_> = step
            .on_indices
            .iter()
            .filter_map(|index| sp.join_on(*index))
            .collect();
        let step_kind = step.on_indices.iter().fold(
            if step.on_indices.is_empty() {
                JoinKind::Cross
            } else {
                JoinKind::Inner
            },
            |kind, index| match sp.joins[*index].kind {
                JoinKind::Left | JoinKind::Right | JoinKind::Full => sp.joins[*index].kind,
                _ => kind,
            },
        );
        let kind = join_kind_text(step_kind);
        let on_detail = match ons.len() {
            0 => String::new(),
            1 if !r.verbose => format!("; on:conjuncts={}", ons[0].conjunct_count()),
            _ if !r.verbose => format!(
                "; on:predicates={},conjuncts={}",
                ons.len(),
                ons.iter().map(FilterChain::conjunct_count).sum::<i64>()
            ),
            1 => format!("; on={}", ons[0].render()),
            _ => format!(
                "; on=[{}]",
                ons.iter()
                    .map(FilterChain::render)
                    .collect::<Vec<_>>()
                    .join(", ")
            ),
        };
        let (node, detail) = match &step.hash_join {
            Some(hash) => (
                "Hash Join",
                format!("{kind}; keys={}{on_detail}", hash.keys.len()),
            ),
            None => ("Nested Loop", format!("{kind}{on_detail}")),
        };
        r.emit(depth, node, with_note(detail, note));
        self.render_nway_join_tree(r, sp, n - 1, depth + 1, "")?;
        self.render_rel_leaf(r, sp, sp.phys.relation_order[n - 1], depth + 1, "")
    }

    /// Emit one relation: a base-table Scan (with its access path), an SRF, a CTE Scan, or a Subquery
    /// (a derived table, whose inner plan recurses one level deeper). `note` tags a base Scan with an
    /// elided ORDER BY (only a single base-table relation can carry one).
    pub(crate) fn render_rel_leaf(
        &self,
        r: &mut ExplainRender,
        sp: &SelectPlan,
        i: usize,
        depth: i64,
        note: &str,
    ) -> Result<()> {
        let rel = &sp.rels[i];
        if let Some(srf) = &rel.srf {
            // A catalog relation (introspection.md §5) is computed, not scanned — its own node name
            // (it is a relation, not a function) plus the database scope it reads.
            if srf.kind.is_catalog() {
                r.emit(
                    depth,
                    format!("Catalog Scan {}", rel.table_name),
                    with_note(
                        pushed_filter_detail(
                            sp,
                            i,
                            format!("db={}", srf.introspect_scope),
                            r.verbose,
                        ),
                        note,
                    ),
                );
                return Ok(());
            }
            r.emit(
                depth,
                format!("SRF {}", rel.table_name),
                with_note(pushed_filter_detail(sp, i, String::new(), r.verbose), note),
            );
            Ok(())
        } else if rel.cte.is_some() {
            r.emit(
                depth,
                format!("CTE Scan {}", rel.table_name),
                with_note(pushed_filter_detail(sp, i, String::new(), r.verbose), note),
            );
            // A CTE inlined at its reference renders the body planned there (planner.md §3.4).
            match &rel.derived {
                Some(body) => self.render_query_plan(r, body, depth + 1),
                None => Ok(()),
            }
        } else if let Some(derived) = &rel.derived {
            r.emit(
                depth,
                subquery_node(&rel.table_name),
                with_note(pushed_filter_detail(sp, i, String::new(), r.verbose), note),
            );
            self.render_query_plan(r, derived, depth + 1)
        } else {
            // An index-nested-loop bound (per-outer-row seek) takes precedence over the
            // once-materialized bound in the access-path label (cost.md §3 "JOIN").
            let (bound, inl) = match sp.phys.rel_inl_bounds[i].as_ref() {
                Some(b) => (Some(b), true),
                None => (sp.phys.rel_bounds[i].as_ref(), false),
            };
            let path = if let Some(n) = &sp.phys.nearest {
                format!(
                    "GiST nearest: using {}; touched={}",
                    n.name,
                    count_true(&sp.rel_masks[i])
                )
            } else {
                self.scan_detail(&rel.table_name, bound, inl, &sp.rel_masks[i])
            };
            let detail = pushed_filter_detail(sp, i, path, r.verbose);
            r.emit(
                depth,
                format!("Scan {}", rel.table_name),
                with_note(detail, note),
            );
            Ok(())
        }
    }

    /// Emit a set operation: any trailing Limit / Sort on the combined result, the Union / Intersect
    /// / Except node, then the left and right operand plans as children.
    pub(crate) fn render_set_op_plan(
        &self,
        r: &mut ExplainRender,
        sop: &SetOpPlan,
        depth: i64,
    ) -> Result<()> {
        let mut d = depth;
        if sop.limit.is_some() || sop.offset.is_some() {
            r.emit(d, "Limit", limit_detail(sop.limit, sop.offset));
            d += 1;
        }
        if !sop.order.is_empty() {
            r.emit(d, "Sort", format!("keys={}", sop.order.len()));
            d += 1;
        }
        r.emit(d, set_op_node_name(sop.op), set_op_detail(sop.all));
        self.render_query_plan(r, &sop.lhs, d + 1)?;
        self.render_query_plan(r, &sop.rhs, d + 1)
    }

    /// Emit a VALUES relation as a leaf node carrying its row count.
    pub(crate) fn render_values_plan(&self, r: &mut ExplainRender, vp: &ValuesPlan, depth: i64) {
        r.emit(depth, "Values", format!("rows={}", vp.rows.len()));
    }

    /// Emit a WITH plan: the WITH node, each common-table expression as a CTE child (its body one
    /// level deeper), then the main body plan.
    pub(crate) fn render_with_plan(
        &self,
        r: &mut ExplainRender,
        wp: &WithPlan,
        depth: i64,
    ) -> Result<()> {
        r.emit(depth, "WITH", format!("ctes={}", wp.bindings.len()));
        for (i, b) in wp.bindings.iter().enumerate() {
            let mode = if i < wp.modes.len() {
                wp.modes[i]
            } else {
                CteMode::Inline
            };
            r.emit(depth + 1, format!("CTE {}", b.name), cte_detail(b, mode));
            // A data-modifying CTE has no query body to walk (writable-cte.md §3); only a query CTE
            // recurses. This EXPLAIN slice reaches a WITH only through the read-only path, so a Dml
            // binding does not currently arise, but the guard keeps the walk total. A body planned
            // at its reference renders there instead (planner.md §3.4).
            if let CteSource::Query(plan) = &b.source
                && !b.expanded.get()
            {
                self.render_query_plan(r, plan, depth + 2)?;
            }
        }
        self.render_query_plan(r, &wp.body, depth + 1)
    }

    /// Render a Scan node's attributes: the access path (from the relation's chosen scan bound,
    /// `None` = a full scan), then the touched-column count when the query references any column.
    pub(crate) fn scan_detail(
        &self,
        table_name: &str,
        b: Option<&ScanBound>,
        inl: bool,
        mask: &[bool],
    ) -> String {
        let mut parts = vec![self.access_path(table_name, b, inl)];
        let n = count_true(mask);
        if n > 0 {
            parts.push(format!("touched={n}"));
        }
        parts.join("; ")
    }

    /// Render the chosen access path for a relation (spec/design/explain.md §5): a full scan, a
    /// primary-key range bound, or a secondary-index / GIN / GiST bound (the last three by index name,
    /// the stored exact name). `inl` marks an index-nested-loop bound (cost.md §3 "JOIN") — a
    /// per-outer-row seek whose source is a sibling column — with a leading label.
    pub(crate) fn access_path(&self, table_name: &str, b: Option<&ScanBound>, inl: bool) -> String {
        let prefix = if inl { "Index-nested-loop " } else { "" };
        match b {
            None => "Full scan".to_string(),
            Some(ScanBound::Pk(pb)) => format!("{prefix}PK bound: {}", render_pk_bound(pb)),
            Some(ScanBound::Index(ib)) if ib.endpoint.is_some() => {
                format!("Index endpoint: using {}", ib.name_key)
            }
            // A full partial-index scan has no access predicate (indexes.md §9.2).
            Some(ScanBound::Index(ib)) if ib.eq_cols.is_empty() && ib.range.is_none() => {
                format!("{prefix}Index scan: using {}", ib.name_key)
            }
            Some(ScanBound::Index(ib)) => format!("{prefix}Index bound: using {}", ib.name_key),
            Some(ScanBound::Gin(gb)) => format!("{prefix}GIN bound: using {}", gb.name_key),
            Some(ScanBound::Gist(gp)) => format!("{prefix}GiST bound: using {}", gp.name_key),
            Some(ScanBound::PkSet(ks)) if !ks.tuple.is_empty() => {
                let names: Vec<&str> = ks.tuple.iter().map(|m| m.name.as_str()).collect();
                let specs: Vec<&IntervalSpec> = ks
                    .tuple
                    .iter()
                    .flat_map(|m| m.specs.iter().flatten())
                    .collect();
                format!(
                    "{prefix}PK interval set: {}{}",
                    names.join(", "),
                    interval_specs_label(specs)
                )
            }
            Some(ScanBound::PkSet(ks)) => format!(
                "{prefix}PK interval set: {}{}",
                self.first_pk_col_name(table_name),
                interval_specs_label(&ks.specs)
            ),
            Some(ScanBound::IndexSet(ks)) => {
                let specs: Vec<&IntervalSpec> = ks
                    .tuple
                    .iter()
                    .flat_map(|m| m.specs.iter().flatten())
                    .collect();
                let members = if ks.tuple.len() > 1 {
                    let names: Vec<&str> = ks.tuple.iter().map(|m| m.name.as_str()).collect();
                    format!(" ({})", names.join(", "))
                } else {
                    String::new()
                };
                format!(
                    "{prefix}Index interval set: using {}{members}{}",
                    ks.name_key,
                    interval_specs_label(specs)
                )
            }
        }
    }

    /// The name of a table's first primary-key column (in key order), or `pk` when the table is not
    /// found or has no primary key (a defensive fallback — the plan-only path already resolved the
    /// table, and a bounded scan implies a single-column PK).
    pub(crate) fn first_pk_col_name(&self, table_name: &str) -> String {
        if let Some(t) = self.table(table_name)
            && let Some(&i) = t.pk.first()
            && i < t.columns.len()
        {
            return t.columns[i].name.clone();
        }
        "pk".to_string()
    }
}

fn render_pk_bound(bound: &PkBound) -> String {
    let mut parts = Vec::new();
    for ec in &bound.eq_cols {
        for src in &ec.srcs {
            parts.push(format!("{} = {}", ec.name, render_bound_src(src)));
        }
        if !ec.ranges.is_empty() {
            parts.push(render_bound_terms(&ec.name, &ec.ranges));
        }
    }
    if let Some(range) = &bound.range {
        parts.push(render_bound_terms(&range.name, &range.terms));
    }
    parts.join(" and ")
}

/// A derived relation's node (spec/design/explain.md §4): `Subquery <alias>`, or a bare `Subquery`
/// for an unaliased derived table or parenthesized join, which has no label.
fn subquery_node(label: &str) -> String {
    if label.is_empty() {
        "Subquery".to_string()
    } else {
        format!("Subquery {label}")
    }
}

/// An interval set's structural disjunct count, plus how many of those disjuncts are
/// `key = ANY(array)` arrays, whose point count is known only at execution (explain.md §5).
fn interval_specs_label<'a>(specs: impl IntoIterator<Item = &'a IntervalSpec>) -> String {
    let (mut count, mut arrays) = (0, 0);
    for spec in specs {
        count += 1;
        arrays += usize::from(spec.array.is_some());
    }
    let mut label = format!("; intervals={count}");
    if arrays > 0 {
        label.push_str(&format!("; arrays={arrays}"));
    }
    label
}
