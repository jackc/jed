//! Query-expression orchestration (mirrors impl/go plan_query.go): the execute_select/execute_set_op/
//! execute_with entry points, CTE binding/materialization (incl. recursive and WITH-on-DML), and the
//! plan_query/plan_set_op/plan_values planners with their executors — as Engine methods.

use super::pipeline::CteBuffer;
use super::*;

/// A `WITH`'s CTE buffers die with the statement part that materialized them (memory.md §5.3) —
/// essential for a nested `WITH` re-run per outer row.
fn release_cte_buffers(acct: &crate::cost::QueryAccount, buffers: &[CteBuffer]) {
    for buf in buffers {
        acct.release(buf.bytes(acct));
    }
}

impl Engine {
    /// Run a SELECT as a top-level statement: `run_select`, then wrap as a query Outcome
    /// (the projection types are internal — only `INSERT ... SELECT` consumes them).
    pub(crate) fn execute_select(&mut self, sel: Select, params: &[Value]) -> Result<Outcome> {
        let r = self.run_select(sel, params)?;
        Ok(Outcome::Query {
            column_names: r.column_names,
            column_types: type_names(&r.column_types),
            rows: r.rows,
            cost: r.cost,
        })
    }

    /// Execute a set operation (spec/design/grammar.md §25): run the operand query expressions,
    /// unify their column types, combine the rows per the operator + ALL flag, then apply the
    /// trailing ORDER BY / LIMIT / OFFSET. Cost is `lhs.cost + rhs.cost` — the combine, sort, and
    /// window are unmetered (spec/design/cost.md §3).
    pub(crate) fn execute_set_op(&mut self, so: SetOp, params: &[Value]) -> Result<Outcome> {
        let r = self.run_set_op(so, params)?;
        Ok(Outcome::Query {
            column_names: r.column_names,
            column_types: type_names(&r.column_types),
            rows: r.rows,
            cost: r.cost,
        })
    }

    /// Execute a `WITH` query (spec/design/cte.md) — the host-API entry point; `run_with` does the
    /// CTE orchestration.
    pub(crate) fn execute_with(&mut self, wq: WithQuery, params: &[Value]) -> Result<Outcome> {
        // A WITH containing any data-modifying part (a data-modifying CTE or a data-modifying
        // primary) runs through the writable-CTE orchestrator (spec/design/writable-cte.md): it
        // pins the pre-statement snapshot and runs the parts in lexical order, all-or-nothing. A
        // pure-query WITH keeps the existing read-only path (cte.md) unchanged.
        if with_has_dml(&wq) {
            return self.execute_with_dml(wq, params);
        }
        let r = self.run_with(wq, params)?;
        Ok(Outcome::Query {
            column_names: r.column_names,
            column_types: type_names(&r.column_types),
            rows: r.rows,
            cost: r.cost,
        })
    }

    /// Run a query expression to a `SelectResult`. The top-level orchestrator (CLAUDE.md §2):
    /// (1) PLAN the whole expression tree once against an empty scope chain, threading one
    /// `ParamTypes` so `$N` inference is statement-wide; (2) finalize + bind the parameters;
    /// (3) the `fold_uncorrelated` pass executes each globally-uncorrelated subquery once and
    /// folds it to a constant (preserving the once-only cost — spec/design/cost.md §3);
    /// (4) EXECUTE the plan against an empty outer-row environment. Correlated subqueries that
    /// survive the fold are re-executed per outer row by the evaluator (grammar.md §26).
    pub(crate) fn run_query_expr(
        &self,
        qe: QueryExpr,
        params: &[Value],
        capture: Option<&mut Option<std::rc::Rc<[crate::PlanNode]>>>,
    ) -> Result<SelectResult> {
        let mut planning = plan_params::begin();
        let mut ptypes = ParamTypes::default();
        let mut plan = self.plan_query(&qe, None, &[], &mut ptypes)?;
        let bound = bind_params(params, &ptypes.finalize()?, &self.input_zone())?;
        // A plan that read a parameter's value is planned again with the bound values: the custom
        // plan (estimator.md §6.1).
        if planning.bind(&bound) {
            plan = self.plan_query(&qe, None, &[], &mut ParamTypes::default())?;
        }
        if let Some(dest) = capture {
            *dest = Self::capture_nodes(self.estimate_query_plan(&plan, None), |r| {
                self.render_query_plan(r, &plan, 0)
            });
        }
        let mut subquery_cost: i64 = 0;
        self.fold_uncorrelated_in_plan(&mut plan, &bound, CteCtx::empty(), &mut subquery_cost)?;
        let mut r = self.exec_query_plan(&plan, &[], &bound, CteCtx::empty())?;
        r.cost += subquery_cost;
        Ok(r)
    }

    /// Plan every CTE in a `WITH` list into bindings (spec/design/cte.md §2, writable-cte.md). Each
    /// body is planned against the prefix of EARLIER bindings and against `parent` — the scope
    /// enclosing the query that owns the `WITH` (`None` at the statement top level; a nested `WITH`
    /// passes its own `parent`, so a body may correlate to an enclosing query level but never sees
    /// the owning query's FROM, cte.md §7). A body is never correlated to a reference site. Under `WITH RECURSIVE` a query CTE that
    /// references its own name is the recursive shape (its binding is pushed BEFORE planning the
    /// recursive term, so the self-reference resolves to it). A **data-modifying** CTE body resolves
    /// only its `RETURNING` schema here (its effect runs later, in the orchestrator) — a data-modifying
    /// body is never the recursive `UNION` shape, so it is always `NonRecursive`. The `refs` counters
    /// are bumped as later query bodies / a query primary reference each binding (a data-modifying
    /// part's references are static-counted by the orchestrator, since it is not planned here).
    ///
    /// `primary` is the query that owns the list: a CTE that the later bodies and `primary` name
    /// exactly once is a candidate to be inlined at its reference (planner.md §3.4). Its definition
    /// is planned with reference expansion off, so a chain of such CTEs plans each body a bounded
    /// number of times.
    pub(crate) fn plan_cte_bindings<'a>(
        &'a self,
        ctes: &[Cte],
        recursive: bool,
        inherited: &[&CteBinding],
        parent: Option<&Scope<'a>>,
        ptypes: &mut ParamTypes,
        primary: CtePrimary<'_>,
    ) -> Result<Vec<CteBinding>> {
        let mut bindings: Vec<CteBinding> = Vec::new();
        let nested = matches!(primary, CtePrimary::Query(_));
        // Duplicate names are rejected in list order, before anything is planned, so a name indexes
        // at most one binding.
        let mut seen: HashSet<&str> = HashSet::with_capacity(ctes.len());
        for cte in ctes {
            if !seen.insert(cte.name.as_str()) {
                return Err(EngineError::new(
                    SqlState::DuplicateAlias,
                    format!("WITH query name {} specified more than once", cte.name),
                ));
            }
        }
        // A RECURSIVE list is planned in dependency order, so a CTE may read one declared after
        // it; a cycle between CTEs is mutual recursion, 0A000 (recursive-cte.md §3). The bindings
        // keep that order, which is also their materialization order.
        let order: Vec<usize> = if recursive {
            recursive_cte_order(ctes)?
        } else {
            (0..ctes.len()).collect()
        };
        let candidates = cte_inline_candidates(ctes, &order, primary);
        for ci in order {
            let cte = &ctes[ci];
            let lname = cte.name.to_string();
            let search_cycle = cte.search.is_some() || cte.cycle.is_some();
            let shape = match (recursive, cte.body.as_query()) {
                (true, Some(q)) => {
                    analyze_recursive_cte(&lname, q, search_cycle, self.host_registry())?
                }
                _ => CteShape::NonRecursive,
            };
            match shape {
                CteShape::Recursive { union_all } => outline(|| -> Result<()> {
                    // The body is `anchor UNION[ALL] recursive_term` (analyze_recursive_cte verified).
                    let q = cte
                        .body
                        .as_query()
                        .expect("a recursive shape implies a query body");
                    let (anchor, recursive_term) = match q {
                        QueryExpr::SetOp(so) => (&so.lhs, &so.rhs),
                        _ => unreachable!("analyze_recursive_cte ensures a UNION body"),
                    };
                    // A SEARCH / CYCLE clause types its cycle mark before the body is planned
                    // (PostgreSQL's order — recursive-cte.md §9).
                    let mark = match &cte.cycle {
                        Some(c) => Some(self.resolve_cycle_mark(c, ptypes)?),
                        None => None,
                    };
                    // Plan the anchor (self NOT in scope) — its column types fix the relation.
                    let visible: Vec<&CteBinding> =
                        inherited.iter().copied().chain(bindings.iter()).collect();
                    let anchor_plan = self.plan_query(anchor, parent, &visible, ptypes)?;
                    drop(visible);
                    // The anchor's binding is built in its own frame, off both recursions.
                    let (added, sc) = outline(|| -> Result<_> {
                        let mut table =
                            cte_synthetic_table(&lname, &anchor_plan, cte.columns.as_deref())?;
                        // SEARCH / CYCLE add columns after the CTE's own (recursive-cte.md §9).
                        let sc = if search_cycle {
                            let sc = self.plan_search_cycle(
                                cte,
                                &table,
                                anchor_plan.column_types(),
                                mark.as_ref(),
                                ptypes,
                            )?;
                            let mut names: Vec<String> =
                                table.columns.iter().map(|c| c.name.clone()).collect();
                            names.extend(sc.names.iter().cloned());
                            let mut types = anchor_plan.column_types().to_vec();
                            types.extend(sc.types.iter().cloned());
                            let mut derivs = anchor_plan.column_derivs().to_vec();
                            derivs.extend(sc.types.iter().map(|_| Deriv::None));
                            let mut typmods = anchor_plan.column_decls().to_vec();
                            typmods.extend(sc.types.iter().map(|_| OutputDecl::default()));
                            table = cte_synthetic_table_cols(
                                &lname,
                                &names,
                                &types,
                                Some(&derivs),
                                Some(&typmods),
                                None,
                            )?;
                            Some(sc)
                        } else {
                            None
                        };
                        let added = sc.as_ref().map_or(0, |sc| sc.names.len());
                        bindings.push(CteBinding {
                            selection_rows: std::cell::OnceCell::from(0), // recursive edge
                            name: lname,
                            nested,
                            table,
                            source: CteSource::Query(anchor_plan),
                            recursive: None,
                            hint: cte.materialized,
                            refs: std::cell::Cell::new(0),
                            at_reference: false,
                            body_ast: None,
                            expanded: std::cell::Cell::new(false),
                            star_hidden: std::cell::Cell::new(added),
                        });
                        Ok((added, sc))
                    })?;
                    // Plan the recursive term with the self-binding now visible. Under SEARCH /
                    // CYCLE it carries the self-reference's added columns as hidden trailing
                    // outputs — the parent row's, from which the executor computes the child's.
                    let i = bindings.len() - 1;
                    let visible: Vec<&CteBinding> =
                        inherited.iter().copied().chain(bindings.iter()).collect();
                    let carried;
                    let recursive_term = match &sc {
                        Some(sc) => {
                            carried = with_carried_columns(recursive_term, &cte.name, &sc.names);
                            &carried
                        }
                        None => recursive_term,
                    };
                    let rhs_plan = self.plan_query(recursive_term, parent, &visible, ptypes)?;
                    bindings[i].star_hidden.set(0);
                    let CteSource::Query(anchor_ref) = &bindings[i].source else {
                        unreachable!("the anchor binding was just pushed as a query source")
                    };
                    let convert = self.check_recursive_column_types(
                        anchor,
                        recursive_term,
                        anchor_ref,
                        &rhs_plan,
                        &bindings[i].name,
                        union_all,
                        added,
                        parent,
                        ptypes,
                    )?;
                    bindings[i].recursive = Some(RecursiveTerm {
                        plan: rhs_plan,
                        union_all,
                        search_cycle: sc,
                        convert,
                    });
                    bindings[i].selection_rows.take(); // subsequent consumers see the seed
                    Ok(())
                })?,
                CteShape::NonRecursive => match &cte.body {
                    CteBody::Query(q) => outline(|| -> Result<()> {
                        let visible: Vec<&CteBinding> =
                            inherited.iter().copied().chain(bindings.iter()).collect();
                        // Named exactly once and not MATERIALIZED: a candidate
                        // to be inlined at its reference (planner.md §3.4). Its definition then
                        // expands no reference of its own; an uncorrelated candidate keeps that
                        // definition, a correlated one is planned again with expansion on (it
                        // stays an ordinary CTE).
                        let candidate = candidates[ci];
                        let mut plan = if candidate {
                            self.without_cte_expansion(|| {
                                self.plan_query(q, parent, &visible, ptypes)
                            })?
                        } else {
                            self.plan_query(q, parent, &visible, ptypes)?
                        };
                        let pull = !ptypes.metadata_only
                            && !recursive
                            && ctes.len() == 1
                            && cte.materialized == Some(true)
                            && pipeline::single_reader_limit(primary, &lname, &plan);
                        let at_reference =
                            (candidate || pull) && !query_plan_references_outer(&plan, 0);
                        if candidate && !at_reference {
                            plan = self.plan_again(&visible, || {
                                self.plan_query(q, parent, &visible, ptypes)
                            })?;
                        }
                        drop(visible);
                        // The binding is built in its own frame, off the recursion above.
                        outline(|| -> Result<()> {
                            let table = cte_synthetic_table(&lname, &plan, cte.columns.as_deref())?;
                            bindings.push(CteBinding {
                                selection_rows: std::cell::OnceCell::new(),
                                name: lname,
                                nested,
                                table,
                                source: CteSource::Query(plan),
                                recursive: None,
                                hint: cte.materialized,
                                refs: std::cell::Cell::new(0),
                                at_reference,
                                body_ast: at_reference.then(|| q.clone()),
                                expanded: std::cell::Cell::new(false),
                                star_hidden: std::cell::Cell::new(0),
                            });
                            Ok(())
                        })?;
                        Ok(())
                    })?,
                    dm_body => outline(|| -> Result<()> {
                        // A data-modifying CTE (writable-cte.md): resolve its RETURNING schema for the
                        // synthetic relation + capture the statement to run later.
                        let visible: Vec<&CteBinding> =
                            inherited.iter().copied().chain(bindings.iter()).collect();
                        // The write owns expansion. Its RETURNING schema is metadata only.
                        let (table, dm) = self.plan_again(&visible, || {
                            self.without_cte_expansion(|| {
                                self.plan_dm_cte(
                                    &lname,
                                    dm_body,
                                    &visible,
                                    cte.columns.as_deref(),
                                    ptypes,
                                )
                            })
                        })?;
                        bindings.push(CteBinding {
                            selection_rows: std::cell::OnceCell::new(),
                            name: lname,
                            nested,
                            table,
                            source: CteSource::Dml(dm),
                            recursive: None,
                            hint: cte.materialized,
                            refs: std::cell::Cell::new(0),
                            at_reference: false,
                            body_ast: None,
                            expanded: std::cell::Cell::new(false),
                            star_hidden: std::cell::Cell::new(0),
                        });
                        Ok(())
                    })?,
                },
            }
            // SEARCH / CYCLE on a CTE that does not reference itself (recursive-cte.md §9), reported
            // after its body is planned, as in PostgreSQL.
            if search_cycle && bindings.last().is_some_and(|b| b.recursive.is_none()) {
                let pos = cte.search.as_ref().map_or_else(
                    || cte.cycle.as_ref().map_or(SrcPos::NONE, |c| c.pos),
                    |s| s.pos,
                );
                return Err(
                    EngineError::new(SqlState::SyntaxError, "WITH query is not recursive")
                        .with_position(pos.0),
                );
            }
        }
        Ok(bindings)
    }

    /// Plan a data-modifying CTE body (spec/design/writable-cte.md): resolve its `RETURNING` schema
    /// (against the EARLIER bindings, so a `RETURNING` sublink may reference an earlier CTE) to build
    /// the synthetic relation, and capture the statement to execute later. A body with no `RETURNING`
    /// yields a zero-column relation flagged `no_returning` (a FROM reference to it is `0A000`, §5).
    /// The target must be a base table — a CTE name / missing table is `42P01` (§1).
    pub(crate) fn plan_dm_cte(
        &self,
        lname: &str,
        body: &CteBody,
        bindings: &[&CteBinding],
        rename: Option<&[String]>,
        ptypes: &mut ParamTypes,
    ) -> Result<(Box<Table>, DmCte)> {
        // A MERGE body (spec/design/merge.md §1): its relation is its RETURNING schema. It is planned
        // here only for that schema, so the CTE references the planning counts are restored — the
        // orchestrator static-counts a data-modifying part's references (§3).
        if let CteBody::Merge(m) = body {
            let stmt = DmStmt::Merge(m.clone());
            let mut m = (**m).clone();
            let mv = self.merge_target(&mut m)?;
            let m = &m;
            let tdef = self.merge_table(m);
            let Some(_) = &m.returning else {
                let table = cte_synthetic_table_cols(lname, &[], &[], None, None, rename)?;
                return Ok((
                    table,
                    DmCte {
                        stmt,
                        no_returning: true,
                    },
                ));
            };
            let (_, names, types, derivs, typmods) = self
                .plan_merge_detached(m, tdef, mv.as_ref(), bindings, ptypes)?
                .returning
                .expect("a MERGE with RETURNING resolves its projection");
            let table = cte_synthetic_table_cols(
                lname,
                &names,
                &types,
                Some(&derivs),
                Some(&typmods),
                rename,
            )?;
            return Ok((
                table,
                DmCte {
                    stmt,
                    no_returning: false,
                },
            ));
        }
        let (table_name, table_pos, alias, returning, base_is_old, stmt): (
            &str,
            SrcPos,
            Option<&str>,
            &Option<ReturningClause>,
            bool,
            DmStmt,
        ) = match body {
            CteBody::Insert(ins) => (
                &ins.table,
                ins.table_pos,
                ins.alias.as_deref(),
                &ins.returning,
                false,
                DmStmt::Insert(ins.clone()),
            ),
            CteBody::Update(upd) => (
                &upd.table,
                upd.table_pos,
                None,
                &upd.returning,
                false,
                DmStmt::Update(upd.clone()),
            ),
            CteBody::Delete(del) => (
                &del.table,
                del.table_pos,
                None,
                &del.returning,
                true,
                DmStmt::Delete(del.clone()),
            ),
            CteBody::Merge(_) => unreachable!("a MERGE body returned above"),
            CteBody::Query(_) => unreachable!("plan_dm_cte requires a data-modifying body"),
        };
        // A write through an updatable view targets its base table, and its RETURNING projects the
        // view's columns (views.md §15); a view that is not updatable is 55000. The CTE keeps the
        // written statement, which its execution retargets again.
        // The rewrite clears the database qualifier of a view target (views live in main); a base
        // target keeps its own, so a qualified attachment table resolves in its database.
        let (vw, target_db) = match body {
            CteBody::Insert(ins) => {
                let mut ins = (**ins).clone();
                (self.rewrite_insert_target(&mut ins)?, ins.db)
            }
            CteBody::Update(upd) => {
                let mut upd = (**upd).clone();
                (self.rewrite_update_target(&mut upd)?, upd.db)
            }
            CteBody::Delete(del) => {
                let mut del = (**del).clone();
                (self.rewrite_delete_target(&mut del)?, del.db)
            }
            CteBody::Merge(_) | CteBody::Query(_) => (None, None),
        };
        let target = vw.as_ref().map_or(table_name, |vw| vw.table.as_str());
        self.check_table_qualifier(target_db.as_deref(), target)
            .map_err(|e| e.at_target(table_pos.0))?;
        let tdef = self
            .table_scoped(target_db.as_deref(), target)
            .ok_or_else(|| {
                EngineError::new(
                    SqlState::UndefinedTable,
                    format!("table does not exist: {table_name}"),
                )
                .at_target(table_pos.0)
            })?;
        match returning {
            None => {
                let table = cte_synthetic_table_cols(lname, &[], &[], None, None, rename)?;
                Ok((
                    table,
                    DmCte {
                        stmt,
                        no_returning: true,
                    },
                ))
            }
            Some(returning) => {
                let mut scope =
                    Scope::returning(self, tdef, base_is_old, returning, vw.as_ref(), alias)?;
                scope.ctes = bindings;
                let (_, names, types, derivs, typmods) =
                    resolve_projections(&scope, &returning.items, &mut AggCtx::Forbidden, ptypes)?;
                let table = cte_synthetic_table_cols(
                    lname,
                    &names,
                    &types,
                    Some(&derivs),
                    Some(&typmods),
                    rename,
                )?;
                Ok((
                    table,
                    DmCte {
                        stmt,
                        no_returning: false,
                    },
                ))
            }
        }
    }

    /// Run a pure-query `WITH` (spec/design/cte.md) — the path for a `WITH` with no data-modifying
    /// part (a data-modifying `WITH` goes through [`execute_with_dml`]). (1) PLAN every CTE binding
    /// against the prefix; (2) plan the main body with all bindings visible; (3) decide each CTE's
    /// mode from its reference count + `[NOT] MATERIALIZED` hint; (4) MATERIALIZE each referenced
    /// materialized CTE once, in list order (a later body sees the earlier buffers); (5) fold +
    /// EXECUTE the main body with the CTE context. Cost composes like set operations — a sum of the
    /// parts.
    pub(crate) fn run_with(&self, wq: WithQuery, params: &[Value]) -> Result<SelectResult> {
        self.run_with_deferred(wq, params, None, None)
    }
    pub(crate) fn run_with_deferred(
        &self,
        wq: WithQuery,
        params: &[Value],
        fill: Option<WithFill>,
        capture: Option<&mut Option<std::rc::Rc<[crate::PlanNode]>>>,
    ) -> Result<SelectResult> {
        let body_q = wq.body.as_query().expect("run_with is the pure-query path");
        // The single direct reference owns physical planning of the producer.
        let direct = !wq.recursive
            && wq.ctes.len() == 1
            && matches!(body_q, QueryExpr::Select(sel)
                if sel.from.as_ref().is_some_and(|t|
                    t.db.is_none() && t.args.is_none() && t.name == wq.ctes[0].name))
            && cte_inline_candidates(&wq.ctes, &[0], CtePrimary::Body(&wq.body))[0];
        let plan_all = |ptypes: &mut ParamTypes| -> Result<(Vec<CteBinding>, QueryPlan)> {
            ptypes.metadata_only = direct;
            let bindings = self.plan_cte_bindings(
                &wq.ctes,
                wq.recursive,
                &[],
                None,
                ptypes,
                CtePrimary::Body(&wq.body),
            )?;
            ptypes.metadata_only = false;
            // (2) Plan the main body with all bindings visible (the pure-query path always has a
            //     query primary — a data-modifying primary routes to execute_with_dml).
            let visible: Vec<&CteBinding> = bindings.iter().collect();
            let plan = self.plan_query(body_q, None, &visible, ptypes)?;
            Ok((bindings, plan))
        };
        let mut planning = plan_params::begin();
        let mut ptypes = ParamTypes::default();
        let (mut bindings, mut plan) = plan_all(&mut ptypes)?;
        let reusable = !ptypes.uncacheable;
        let bound = bind_params(params, &ptypes.finalize()?, &self.input_zone())?;
        if planning.bind(&bound) {
            (bindings, plan) = plan_all(&mut ParamTypes::default())?;
        }
        self.fold_uncorrelated_in_bindings(&mut bindings, &bound)?;
        let mut modes = cte_modes(&mut bindings);
        if let Some(dest) = capture {
            let wp = WithPlan {
                bindings,
                modes,
                body: plan,
                inherited_len: 0,
            };
            *dest = self.capture_with(&wp);
            (bindings, modes, plan) = (wp.bindings, wp.modes, wp.body);
        }
        let (buffers, total_cost) =
            self.materialize_ctes(&bindings, &modes, &bound, CteCtx::empty(), &[])?;
        // (5) Fold + execute the main body against the full CTE context.
        let view = CteCtxView::extend(CteCtx::empty(), &modes, &bindings, &buffers);
        let ctx = view.ctx();
        let mut subquery_cost: i64 = 0;
        self.fold_uncorrelated_in_plan(&mut plan, &bound, ctx, &mut subquery_cost)?;
        let mut r = self.exec_query_plan(&plan, &[], &bound, ctx)?;
        release_cte_buffers(&self.session.query_account(), &buffers);
        r.cost += subquery_cost + total_cost;
        self.guard_with_cost(r.cost)?;
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            profile
                .record_parent("WITH".to_string(), r.cost)
                .scan(r.rows.len());
        }
        if let Some(fill) = fill
            && reusable
            && bindings.len() == 1
            && bindings[0].expanded.get()
            && let Some(sp) = expanded_input(&plan)
            && self.plan_cacheable(sp)
            && let Some(inputs) = self.estimator_inputs(sp)
        {
            *fill.slot.borrow_mut() = Some(std::rc::Rc::new(CachedWith {
                plan: WithPlan {
                    bindings,
                    modes,
                    body: plan,
                    inherited_len: 0,
                },
                inputs,
                core: fill.core,
            }));
        }
        Ok(r)
    }

    // Check combined WITH costs without charging the session a second time.
    fn guard_with_cost(&self, total: i64) -> Result<()> {
        let max_cost = self.session.max_cost();
        if max_cost > 0 && total >= max_cost {
            return Err(EngineError::new(
                SqlState::CostLimitExceeded,
                format!("query exceeded the cost limit of {max_cost} (accrued {max_cost})"),
            ));
        }
        Ok(())
    }

    /// Materialize each CTE once, in list order (spec/design/cte.md §3) — the shared loop for the
    /// pure-query and writable-CTE paths' query/recursive CTEs. A data-modifying CTE is NOT run here
    /// (the orchestrator runs it for its effect — [`execute_with_dml`]); its buffer slot is left
    /// empty for the orchestrator to fill. Returns the filled buffers + the accrued materialization
    /// cost (a later body sees the earlier buffers). `outer` is the declaring `WITH` node's
    /// outer-row environment (empty at top level), the frame every body runs in (cte.md §7).
    pub(crate) fn materialize_ctes(
        &self,
        bindings: &[CteBinding],
        modes: &[CteMode],
        bound: &[Value],
        inherited: CteCtx,
        outer: &[&[Value]],
    ) -> Result<(Vec<CteBuffer>, i64)> {
        let mut total_cost: i64 = 0;
        let mut buffers: Vec<CteBuffer> = Vec::with_capacity(bindings.len());
        for i in 0..bindings.len() {
            let before = total_cost;
            let body_visible = bindings[i].refs.get() > 0
                || bindings[i].recursive.is_some()
                || matches!(&bindings[i].source, CteSource::Dml(_))
                || modes[i] == CteMode::Materialize;
            if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
                profile.record(
                    format!("@cte-body {}", bindings[i].name),
                    i64::from(body_visible),
                );
            }
            let buf = if let Some(rt) = &bindings[i].recursive {
                CteBuffer::Rows(self.materialize_recursive(
                    i,
                    rt,
                    modes,
                    bindings,
                    &buffers,
                    bound,
                    inherited,
                    outer,
                    &mut total_cost,
                )?)
            } else {
                match &bindings[i].source {
                    // A data-modifying CTE's buffer is filled by the orchestrator, not here.
                    CteSource::Dml(_) => CteBuffer::Rows(Vec::new()),
                    CteSource::Query(plan) if modes[i] == CteMode::Materialize => {
                        let view = CteCtxView::extend_at(
                            inherited,
                            outer,
                            &modes[..i],
                            &bindings[..i],
                            &buffers,
                        );
                        let ctx = view.ctx();
                        if let Some((buf, cost)) =
                            outline(|| self.integer_cte(plan, outer, bound, ctx, true))?
                        {
                            total_cost += cost;
                            buf
                        } else {
                            let r = self.exec_query_plan(plan, outer, bound, ctx)?;
                            total_cost += r.cost;
                            CteBuffer::Rows(r.rows)
                        }
                    }
                    CteSource::Query(_) => CteBuffer::Rows(Vec::new()),
                }
            };
            self.guard_with_cost(total_cost)?;
            buffers.push(buf);
            if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
                let sample =
                    profile.record_parent(format!("CTE {}", bindings[i].name), total_cost - before);
                if modes[i] == CteMode::Materialize {
                    sample.emitted(buffers[i].len());
                }
            }
        }
        Ok((buffers, total_cost))
    }

    /// Materialize a RECURSIVE CTE by iterating to a fixpoint — the PostgreSQL working-table method
    /// (recursive-cte.md §4). `rt` is the recursive term (which references this CTE, index `ci`); the
    /// anchor is `bindings[ci].source`. `prior_buffers` are the earlier CTEs' materialized rows
    /// (visible to both terms). `total_cost` accrues every term evaluation's cost and gates the
    /// per-statement ceiling between iterations, so a non-terminating recursion of cheap iterations
    /// still aborts `54P01` at the identical accrued cost in every core (recursive-cte.md §5).
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn materialize_recursive(
        &self,
        ci: usize,
        rt: &RecursiveTerm,
        modes: &[CteMode],
        bindings: &[CteBinding],
        prior_buffers: &[CteBuffer],
        params: &[Value],
        inherited: CteCtx,
        outer: &[&[Value]],
        total_cost: &mut i64,
    ) -> Result<Vec<Row>> {
        let CteSource::Query(anchor_plan) = &bindings[ci].source else {
            unreachable!("a recursive CTE's anchor is a query plan")
        };
        let anchor_types = anchor_plan.column_types().to_vec();
        let rhs_types = rt.plan.column_types().to_vec();
        // Query-memory row accounting (memory.md §5): each term's result is charged by its own
        // execution; a kept row's result copy is admitted, a duplicate is released, and a consumed
        // working table is released when the next iteration replaces it.
        let acct = self.session.query_account();

        // Evaluate the anchor: its rows seed both the result and the first working table.
        let ar = {
            let view = CteCtxView::extend_at(
                inherited,
                outer,
                &modes[..ci],
                &bindings[..ci],
                prior_buffers,
            );
            let ctx = view.ctx();
            self.exec_query_plan(anchor_plan, outer, params, ctx)?
        };
        *total_cost += ar.cost;
        self.guard_with_cost(*total_cost)?;
        let mut anchor_rows = ar.rows;
        // SEARCH / CYCLE: each anchor row gets its added columns (recursive-cte.md §9).
        if let Some(sc) = &rt.search_cycle {
            let (rows, cost) =
                self.search_cycle_rows(sc, &sc.anchor, None, anchor_rows, params, outer)?;
            *total_cost += cost;
            self.guard_with_cost(*total_cost)?;
            anchor_rows = rows;
        }

        // For UNION (distinct) a `seen` index over `result` positions drops rows duplicating any
        // already-emitted row; a kept row is compared in place, never copied into it.
        let mut seen = RowIndex::default();
        // The UNION dedup set is operator state (memory.md §6.2): an entry per kept row, reserved
        // before its result copy, returned when the recursive CTE completes.
        let mut seen_charge = crate::cost::StateCharge::new(acct.clone());
        let mut result: Vec<Row> = Vec::new();
        let mut working: Vec<Row> = Vec::new();
        // A UNION row's columns charge hash_key before its duplicate check (cost.md §3 "sort_key /
        // hash_key"); UNION ALL builds no table. The charge lands on its own meter, which feeds the
        // session's lifetime total, and in `total_cost`, which the statement ceiling guards.
        let mut key_meter = self.session.new_meter();
        let mut charge_keys = |row: &Row, total_cost: &mut i64| -> Result<()> {
            if rt.union_all {
                return Ok(());
            }
            let units: i64 = row
                .iter()
                .map(|v| {
                    COSTS.hash_key
                        * crate::executor::key_meter::hash_work(crate::memsize::payload_bytes(v))
                })
                .sum();
            if units == 0 {
                return Ok(());
            }
            key_meter.charge(units);
            *total_cost += units;
            self.guard_with_cost(*total_cost)?;
            key_meter.guard()
        };
        for row in anchor_rows {
            charge_keys(&row, total_cost)?;
            if rt.union_all || union_keeps(&mut seen, &result, &row) {
                if !rt.union_all && seen_charge.active() {
                    seen_charge.reserve_direct(crate::memsize::entry_bytes(&row))?;
                }
                acct.admit_row(&row)?;
                result.push(row.clone());
                working.push(row);
            } else {
                acct.release_row(&row);
            }
        }

        // The recursive term scans the WORKING table through the CTE's own buffer slot (`ci`); the
        // earlier CTEs keep their full buffers. Build the buffer vec once and swap slot `ci` per
        // iteration. The copy of the earlier buffers is itself a row buffer.
        let mut rhs_buffers: Vec<CteBuffer> = prior_buffers.to_vec();
        for buf in prior_buffers {
            acct.reserve(buf.bytes(&acct))?;
        }
        rhs_buffers.push(CteBuffer::Rows(Vec::new())); // slot `ci`
        debug_assert_eq!(rhs_buffers.len(), ci + 1);

        let cancel_meter = self.session.new_meter();
        while !working.is_empty() {
            cancel_meter.poll()?;
            acct.release(rhs_buffers[ci].bytes(&acct));
            rhs_buffers[ci] = CteBuffer::Rows(std::mem::take(&mut working));
            let (mut new_rows, before) = {
                let view = CteCtxView::extend_at(
                    inherited,
                    outer,
                    &modes[..=ci],
                    &bindings[..=ci],
                    &rhs_buffers,
                );
                let ctx = view.ctx();
                let rr = self.exec_query_plan(&rt.plan, outer, params, ctx)?;
                *total_cost += rr.cost;
                self.guard_with_cost(*total_cost)?;
                let mut new_rows = rr.rows;
                let before = acct.measure_rows(&new_rows);
                // The recursive term's conversions to the anchor's types, as a set-operation arm's:
                // a host cast charges on a meter that starts from the statement's accrued cost, so
                // its guard sees the whole statement.
                if let Some(convert) = &rt.convert {
                    let registry = self.host_registry();
                    let stmt_rng = self.session.statement_rng();
                    let env = EvalEnv {
                        exec: self,
                        params,
                        outer,
                        rng: &stmt_rng,
                        ctes: ctx,
                        host_batch: None,
                    };
                    let mut meter = self.session.new_meter();
                    meter.accrued = *total_cost;
                    apply_setop_converts(registry, convert, &mut new_rows, &env, &mut meter)?;
                    *total_cost = meter.accrued;
                }
                (new_rows, before)
            };
            coerce_setop_rows(&mut new_rows, &rhs_types, &anchor_types)?;
            acct.reserve(acct.measure_rows(&new_rows) - before)?;
            // SEARCH / CYCLE: drop a row whose parent closed a cycle, then replace the carried parent
            // columns with the row's own (recursive-cte.md §9).
            if let Some(sc) = &rt.search_cycle {
                let (rows, cost) = self.search_cycle_rows(
                    sc,
                    &sc.recursive,
                    sc.filter.as_ref(),
                    new_rows,
                    params,
                    outer,
                )?;
                *total_cost += cost;
                self.guard_with_cost(*total_cost)?;
                new_rows = rows;
            }
            for row in new_rows {
                charge_keys(&row, total_cost)?;
                if rt.union_all || union_keeps(&mut seen, &result, &row) {
                    if !rt.union_all && seen_charge.active() {
                        seen_charge.reserve_direct(crate::memsize::entry_bytes(&row))?;
                    }
                    acct.admit_row(&row)?;
                    result.push(row.clone());
                    working.push(row);
                } else {
                    acct.release_row(&row);
                }
            }
        }
        for buf in &rhs_buffers {
            acct.release(buf.bytes(&acct));
        }
        seen_charge.release_all();
        Ok(result)
    }

    /// Run a data-modifying `WITH` statement (spec/design/writable-cte.md): a `WITH` containing a
    /// data-modifying CTE and/or a data-modifying primary. It **pins the pre-statement snapshot** for
    /// every sub-statement's reads (§2 — so the parts cannot see each other's table writes; data
    /// crosses only via a CTE's `RETURNING` buffer), runs the parts in lexical order, and returns the
    /// primary's result. The whole statement is one all-or-nothing transaction — the autocommit (or
    /// block) wrapper publishes the accumulated `working` only if this returns `Ok` (§6).
    pub(crate) fn execute_with_dml(&mut self, wq: WithQuery, params: &[Value]) -> Result<Outcome> {
        // Pin the pre-statement snapshot of every database domain (main, temp, each attachment). A
        // write statement runs with a transaction open (autocommit opened one), and nothing is
        // written yet, so each pin equals that domain's working state. Cleared on every exit path
        // so the next statement reads normally.
        let pin = self.capture_read_pin();
        self.session.read_pin = Some(pin);
        // Every foreign-key check waits for the end of the whole statement (§7), then runs against
        // the working state every sub-statement produced, in the order the checks were queued.
        self.session.fk_statement_defer = true;
        let result = self.run_with_dml(wq, params);
        self.session.read_pin = None;
        self.session.fk_statement_defer = false;
        self.session.fk_deferred_checks.borrow_mut().clear();
        result
    }

    /// The body of [`execute_with_dml`], run under the read pin. Plans every CTE binding + the query
    /// primary, runs the data-modifying CTEs / materialized query CTEs in list order, then the
    /// primary — every read against the pin, every write into the transaction's `working`.
    pub(crate) fn run_with_dml(&mut self, wq: WithQuery, params: &[Value]) -> Result<Outcome> {
        // Every part is planned before the values are bound; a probe that read one restarts the
        // statement with the values visible (estimator.md §6.1).
        let mut planning = plan_params::begin();
        let retry = planning.probing().then(|| wq.clone());
        let WithQuery {
            ctes,
            body,
            recursive,
        } = wq;
        let mut ptypes = ParamTypes::default();
        // (1) Plan every CTE binding (query plans + data-modifying RETURNING schemas).
        let mut bindings = self.plan_cte_bindings(
            &ctes,
            recursive,
            &[],
            None,
            &mut ptypes,
            CtePrimary::Body(&body),
        )?;
        // (2) Plan a query primary now (to bump refs + surface resolution errors, incl. a 0A000 FROM
        //     reference to a no-RETURNING data-modifying CTE). A data-modifying primary is resolved
        //     and run later (it sees the bindings via the threaded context); its references are
        //     static-counted in (2b).
        let mut primary_plan = match &body {
            CteBody::Query(q) => {
                let visible: Vec<&CteBinding> = bindings.iter().collect();
                Some(self.plan_query(q, None, &visible, &mut ptypes)?)
            }
            _ => None,
        };
        // (2b) Add the references each NON-planned data-modifying part (a data-modifying CTE body, or
        //      a data-modifying primary) contributes to each binding, so the inline-vs-materialize
        //      decision is correct for a query CTE referenced only by a data-modifying part (§3).
        //      Query bodies / a query primary were already plan-counted in (1)/(2).
        for cte in &ctes {
            if cte.body.is_data_modifying() {
                add_dml_cte_refs(&bindings, &cte.body);
            }
        }
        if body.is_data_modifying() {
            add_dml_cte_refs(&bindings, &body);
        }
        let modes = cte_modes(&mut bindings);
        // (2c) Type the parameters of every data-modifying part into the statement's collection:
        //      each part resolves as it will run and stops at its bind point (`plan_params`
        //      statement-wide state), so a `$N` is typed, and unifies, statement-wide (api.md §5)
        //      before anything executes.
        let ptypes = self.type_dml_parts(DmStmt::from_body(&body), &modes, &bindings, ptypes)?;
        let bound = bind_params(params, &ptypes.finalize()?, &self.input_zone())?;
        if planning.bind(&bound) {
            let retry = retry.expect("a probing boundary keeps its statement");
            drop(bindings);
            return plan_params::restart(&bound, || self.run_with_dml(retry, params));
        }
        // Every data-modifying part takes the statement's bound values.
        let _part_binding = plan_params::begin_part_binding(bound.clone());
        self.fold_uncorrelated_in_bindings(&mut bindings, &bound)?;

        // (3) Run each CTE in list order, filling its buffer. A data-modifying CTE executes for its
        //     effect + RETURNING buffer; the query/recursive CTEs use the shared materialize loop.
        let mut total_cost: i64 = 0;
        let mut buffers: Vec<CteBuffer> = Vec::with_capacity(bindings.len());
        for i in 0..bindings.len() {
            let before = total_cost;
            let body_visible = bindings[i].refs.get() > 0
                || bindings[i].recursive.is_some()
                || matches!(&bindings[i].source, CteSource::Dml(_))
                || modes[i] == CteMode::Materialize;
            if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
                profile.record(
                    format!("@cte-body {}", bindings[i].name),
                    i64::from(body_visible),
                );
            }
            let buf = if let Some(rt) = &bindings[i].recursive {
                self.materialize_recursive(
                    i,
                    rt,
                    &modes,
                    &bindings,
                    &buffers,
                    &bound,
                    CteCtx::empty(),
                    &[],
                    &mut total_cost,
                )?
            } else if matches!(bindings[i].source, CteSource::Dml(_)) {
                let view =
                    CteCtxView::extend(CteCtx::empty(), &modes[..i], &bindings[..i], &buffers);
                let ctx = view.ctx();
                let (rows, cost) = self.exec_dm_cte(i, &bindings, &bound, ctx)?;
                total_cost += cost;
                rows
            } else if modes[i] == CteMode::Materialize {
                let view =
                    CteCtxView::extend(CteCtx::empty(), &modes[..i], &bindings[..i], &buffers);
                let ctx = view.ctx();
                let CteSource::Query(plan) = &bindings[i].source else {
                    unreachable!("the data-modifying arm was handled above")
                };
                let r = self.exec_query_plan(plan, &[], &bound, ctx)?;
                total_cost += r.cost;
                r.rows
            } else {
                Vec::new()
            };
            self.guard_with_cost(total_cost)?;
            buffers.push(CteBuffer::Rows(buf));
            if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
                let sample =
                    profile.record_parent(format!("CTE {}", bindings[i].name), total_cost - before);
                if modes[i] == CteMode::Materialize {
                    sample.emitted(buffers[i].len());
                }
            }
        }

        // (4) Execute the primary against the full CTE context, adding the materialization cost.
        let primary_dml_node = match &body {
            CteBody::Insert(ins) => Some(format!("Insert {}", ins.table)),
            CteBody::Update(upd) => Some(format!("Update {}", upd.table)),
            CteBody::Delete(del) => Some(format!("Delete {}", del.table)),
            CteBody::Merge(m) => Some(self.merge_node(m)),
            CteBody::Query(_) => None,
        };
        let outcome = match body {
            CteBody::Query(_) => {
                let mut plan = primary_plan
                    .take()
                    .expect("a query primary was planned in (2)");
                let view = CteCtxView::extend(CteCtx::empty(), &modes, &bindings, &buffers);
                let ctx = view.ctx();
                let mut subquery_cost: i64 = 0;
                self.fold_uncorrelated_in_plan(&mut plan, &bound, ctx, &mut subquery_cost)?;
                let r = self.exec_query_plan(&plan, &[], &bound, ctx)?;
                Outcome::Query {
                    column_names: r.column_names,
                    column_types: type_names(&r.column_types),
                    rows: r.rows,
                    cost: r.cost + subquery_cost,
                }
            }
            CteBody::Insert(ins) => {
                let view = CteCtxView::extend(CteCtx::empty(), &modes, &bindings, &buffers);
                let ctx = view.ctx();
                self.execute_insert(*ins, params, ctx)?
            }
            CteBody::Update(upd) => {
                let view = CteCtxView::extend(CteCtx::empty(), &modes, &bindings, &buffers);
                let ctx = view.ctx();
                self.execute_update(*upd, params, ctx)?
            }
            CteBody::Delete(del) => {
                let view = CteCtxView::extend(CteCtx::empty(), &modes, &bindings, &buffers);
                let ctx = view.ctx();
                self.execute_delete(*del, params, ctx)?
            }
            CteBody::Merge(m) => {
                let view = CteCtxView::extend(CteCtx::empty(), &modes, &bindings, &buffers);
                let ctx = view.ctx();
                self.execute_merge(*m, params, ctx)?
            }
        };
        if let Some(node) = primary_dml_node
            && let Some(profile) = self.explain_actual.borrow_mut().as_mut()
        {
            profile.record(node, outcome.cost());
        }
        // (5) Settle every foreign-key check the parts queued, against the end state of the whole
        //     statement (§7). A parent-side reverse match is metered (constraints.md §6.11).
        self.guard_with_cost(total_cost + outcome.cost())?;
        let mut fk_meter = self.session.new_meter();
        self.flush_fk_deferred_checks(&mut fk_meter)?;
        release_cte_buffers(&self.session.query_account(), &buffers);
        let outcome = add_outcome_cost(outcome, total_cost + fk_meter.accrued);
        self.guard_with_cost(outcome.cost())?;
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            profile.record_parent("WITH".to_string(), outcome.cost());
        }
        Ok(outcome)
    }

    /// The typing pass of a statement's data-modifying parts (`plan_params` statement-wide state): each
    /// data-modifying CTE, then a data-modifying primary, resolved against the bindings before it,
    /// merges its parameter types into `ptypes` and stops at its bind point, before executing.
    pub(super) fn type_dml_parts(
        &mut self,
        primary: Option<DmStmt>,
        modes: &[CteMode],
        bindings: &[CteBinding],
        ptypes: ParamTypes,
    ) -> Result<ParamTypes> {
        let guard = plan_params::begin_part_typing(ptypes);
        let buffers: Vec<CteBuffer> = vec![CteBuffer::Rows(Vec::new()); bindings.len()];
        // Every part stops at its bind point; one that returned without reaching it would have run.
        let mut type_part = |stmt: DmStmt, ctx: CteCtx<'_>| -> Result<()> {
            let r = match stmt {
                DmStmt::Insert(ins) => self.execute_insert(*ins, &[], ctx),
                DmStmt::Update(upd) => self.execute_update(*upd, &[], ctx),
                DmStmt::Delete(del) => self.execute_delete(*del, &[], ctx),
                DmStmt::Merge(m) => self.execute_merge(*m, &[], ctx),
            };
            let reached = plan_params::take_part_reached();
            match r {
                Ok(_) => unreachable!("a data-modifying part ran during parameter typing"),
                Err(_) if reached => Ok(()),
                Err(e) => Err(e),
            }
        };
        for i in 0..bindings.len() {
            let CteSource::Dml(dm) = &bindings[i].source else {
                continue;
            };
            let view =
                CteCtxView::extend(CteCtx::empty(), &modes[..i], &bindings[..i], &buffers[..i]);
            type_part(dm.stmt.clone(), view.ctx())?;
        }
        if let Some(stmt) = primary {
            let view = CteCtxView::extend(CteCtx::empty(), modes, bindings, &buffers);
            type_part(stmt, view.ctx())?;
        }
        Ok(plan_params::end_part_typing(guard))
    }

    /// Execute a data-modifying CTE (spec/design/writable-cte.md §3): run the `INSERT`/`UPDATE`/
    /// `DELETE` at binding `i` for its effect, with the earlier bindings/buffers in scope (so its
    /// inner queries may reference an earlier CTE), and return its `RETURNING` rows (the buffer the
    /// later parts scan) + its cost. A body with no `RETURNING` runs for its effect and buffers no
    /// rows.
    pub(crate) fn exec_dm_cte(
        &mut self,
        i: usize,
        bindings: &[CteBinding],
        params: &[Value],
        ctx: CteCtx,
    ) -> Result<(Vec<Row>, i64)> {
        let stmt = match &bindings[i].source {
            CteSource::Dml(dm) => dm.stmt.clone(),
            CteSource::Query(_) => unreachable!("exec_dm_cte requires a data-modifying binding"),
        };
        let node = match &stmt {
            DmStmt::Insert(ins) => format!("Insert {}", ins.table),
            DmStmt::Update(upd) => format!("Update {}", upd.table),
            DmStmt::Delete(del) => format!("Delete {}", del.table),
            DmStmt::Merge(m) => self.merge_node(m),
        };
        let outcome = match stmt {
            DmStmt::Insert(ins) => self.execute_insert(*ins, params, ctx)?,
            DmStmt::Update(upd) => self.execute_update(*upd, params, ctx)?,
            DmStmt::Delete(del) => self.execute_delete(*del, params, ctx)?,
            DmStmt::Merge(m) => self.execute_merge(*m, params, ctx)?,
        };
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            profile.record(node, outcome.cost());
        }
        Ok(match outcome {
            Outcome::Query { rows, cost, .. } => (rows, cost),
            Outcome::Statement { cost, .. } => (Vec::new(), cost),
        })
    }

    /// Run a lone `SELECT` — the entry point `execute_select` and `INSERT ... SELECT` use.
    pub(crate) fn run_select(&self, sel: Select, params: &[Value]) -> Result<SelectResult> {
        self.run_query_expr(QueryExpr::Select(Box::new(sel)), params, None)
    }

    /// Run a set operation as a top-level statement.
    pub(crate) fn run_set_op(&self, so: SetOp, params: &[Value]) -> Result<SelectResult> {
        self.run_query_expr(QueryExpr::SetOp(Box::new(so)), params, None)
    }

    /// Resolve a query expression into an owned `QueryPlan` against the scope chain (`parent` =
    /// the enclosing query's scope, `None` at top level). A subquery is planned here, once
    /// (spec/design/grammar.md §26).
    pub(crate) fn plan_query<'a>(
        &'a self,
        qe: &QueryExpr,
        parent: Option<&Scope<'a>>,
        ctes: &'a [&'a CteBinding],
        ptypes: &mut ParamTypes,
    ) -> Result<QueryPlan> {
        // Each arm plans in its own frame: this dispatch is on every query-nesting recursion
        // (spec/design/cost.md §7.1).
        match qe {
            QueryExpr::Select(sel) => Ok(QueryPlan::Select(
                self.plan_select(sel, parent, ctes, ptypes)?,
            )),
            QueryExpr::SetOp(so) => outline(|| {
                Ok(QueryPlan::SetOp(Box::new(
                    self.plan_set_op(so, parent, ctes, ptypes)?,
                )))
            }),
            QueryExpr::With(we) => outline(|| {
                Ok(QueryPlan::With(Box::new(
                    self.plan_with_expr(we, parent, ctes, ptypes)?,
                )))
            }),
        }
    }

    /// Plan a nested `WITH … query_expr` (spec/design/cte.md §7) into a `WithPlan`. Its CTEs inherit
    /// the enclosing bindings and shadow same-named bindings from their declaration onward. The
    /// inner main query and the CTE bodies are both planned against the enclosing `parent` (so a
    /// `LATERAL` derived-table body still correlates to its left siblings, and a CTE body may read
    /// an enclosing query level — PostgreSQL; it never sees the owning query's FROM). A
    /// data-modifying CTE here is rejected `0A000` — PostgreSQL
    /// restricts a DML-`WITH` to the statement top level.
    pub(crate) fn plan_with_expr<'a>(
        &'a self,
        we: &WithExpr,
        parent: Option<&Scope<'a>>,
        ctes: &'a [&'a CteBinding],
        ptypes: &mut ParamTypes,
    ) -> Result<WithPlan> {
        if let Some(c) = we.ctes.iter().find(|c| c.body.is_data_modifying()) {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!(
                    "WITH clause containing a data-modifying statement ({}) is only supported at the top level",
                    c.name
                ),
            ));
        }
        let mut bindings = self.plan_cte_bindings(
            &we.ctes,
            we.recursive,
            ctes,
            parent,
            ptypes,
            CtePrimary::Query(&we.body),
        )?;
        let visible: Vec<&CteBinding> = ctes.iter().copied().chain(bindings.iter()).collect();
        let body = self.plan_query(&we.body, parent, &visible, ptypes)?;
        let modes = cte_modes(&mut bindings);
        Ok(WithPlan {
            bindings,
            modes,
            body,
            inherited_len: ctes.len(),
        })
    }

    /// Execute a resolved plan against an outer-row environment (`outer` = the enclosing rows,
    /// innermost last; empty at top level) and the bound parameters.
    pub(crate) fn exec_query_plan(
        &self,
        plan: &QueryPlan,
        outer: &[&[Value]],
        params: &[Value],
        ctes: CteCtx,
    ) -> Result<SelectResult> {
        // The EXPLAIN ANALYZE bookkeeping and each arm run in their own frames: this dispatch is
        // on every query-nesting recursion (spec/design/cost.md §7.1).
        outline(|| {
            if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
                profile.begin_frame();
            }
        });
        let result = match plan {
            QueryPlan::Select(sp) => outline(|| self.exec_select_plan(sp, outer, params, ctes)),
            QueryPlan::SetOp(sop) => outline(|| self.exec_set_op_plan(sop, outer, params, ctes)),
            QueryPlan::Values(vp) => outline(|| self.exec_values_plan(vp, outer, params, ctes)),
            QueryPlan::With(wp) => outline(|| self.exec_with_plan(wp, outer, params, ctes)),
        };
        outline(|| {
            if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
                profile.end_frame();
            }
        });
        result
    }

    /// Execute an expression subquery whose operators are not rendered as separate EXPLAIN rows.
    /// Its returned cost still accrues into the containing visible operator checkpoint.
    pub(crate) fn exec_hidden_query_plan(
        &self,
        plan: &QueryPlan,
        outer: &[&[Value]],
        params: &[Value],
        ctes: CteCtx,
    ) -> Result<SelectResult> {
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            profile.begin_frame();
        }
        let result = self.exec_query_plan(plan, outer, params, ctes);
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            profile.discard_frame();
        }
        result
    }

    /// Execute a nested `WITH` plan (spec/design/cte.md §7): retain the exact inherited prefix
    /// visible at plan time, materialize the local bindings once, layer them over that prefix, and
    /// run the inner body. The body still sees the `outer` row environment (so a
    /// `LATERAL` nested-WITH derived-table body correlates to its left siblings). The materialization
    /// cost folds into the body's cost — the same shape as the top-level `run_with` (cte.md §3).
    pub(crate) fn exec_with_plan(
        &self,
        wp: &WithPlan,
        outer: &[&[Value]],
        params: &[Value],
        ctes: CteCtx,
    ) -> Result<SelectResult> {
        let inherited = ctes.prefix(wp.inherited_len);
        let (buffers, total_cost) =
            outline(|| self.materialize_ctes(&wp.bindings, &wp.modes, params, inherited, outer))?;
        let view = CteCtxView::extend_at(inherited, outer, &wp.modes, &wp.bindings, &buffers);
        let ctx = view.ctx();
        let mut r = self.exec_query_plan(&wp.body, outer, params, ctx)?;
        release_cte_buffers(&self.session.query_account(), &buffers);
        r.cost += total_cost;
        self.guard_with_cost(r.cost)?;
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            profile
                .record_parent("WITH".to_string(), r.cost)
                .scan(r.rows.len());
        }
        Ok(r)
    }

    /// Plan a set operation (spec/design/grammar.md §25): plan both operands with the same
    /// parent scope, check arity + unify column types up front (so the 42601/42804 fire even
    /// over empty operands), and resolve the trailing ORDER BY by output column name.
    pub(crate) fn plan_set_op<'a>(
        &'a self,
        so: &SetOp,
        parent: Option<&Scope<'a>>,
        ctes: &'a [&'a CteBinding],
        ptypes: &mut ParamTypes,
    ) -> Result<SetOpPlan> {
        let lhs = self.plan_query(&so.lhs, parent, ctes, ptypes)?;
        let rhs = self.plan_query(&so.rhs, parent, ctes, ptypes)?;

        // Arity: both operands must produce the same number of columns. PostgreSQL uses 42601.
        if lhs.column_types().len() != rhs.column_types().len() {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                format!(
                    "each {} query must have the same number of columns",
                    setop_name(so.op)
                ),
            ));
        }

        // Per-column type unification (42804 on an incompatible pair). Output column NAMES are
        // the LEFT operand's (PostgreSQL).
        // A mismatch is located at the right operand's column (PostgreSQL's select_common_type).
        let width = lhs.column_types().len();
        let mut convert: Option<SetopConverts> = None;
        let mut column_types: Vec<ResolvedType> = Vec::with_capacity(width);
        for (i, (l, r)) in lhs
            .column_types()
            .iter()
            .zip(rhs.column_types().iter())
            .enumerate()
        {
            let (t, lc, rc) =
                self.unify_setop_arms(so.op, &so.lhs, &so.rhs, i, l, r, parent, ptypes)?;
            if !matches!(lc, SetopConvert::None) || !matches!(rc, SetopConvert::None) {
                let c = convert.get_or_insert_with(|| SetopConverts {
                    lhs: (0..width).map(|_| SetopConvert::None).collect(),
                    rhs: (0..width).map(|_| SetopConvert::None).collect(),
                });
                c.lhs[i] = lc;
                c.rhs[i] = rc;
            }
            column_types.push(t);
        }
        // Every form but UNION ALL matches rows, so each column needs an equality operator (42883
        // for json / jsonpath, as PostgreSQL).
        if !(so.op == SetOpKind::Union && so.all) {
            // PostgreSQL reports a missing equality operator at the left operand's column.
            for (i, t) in column_types.iter().enumerate() {
                require_setop_equality(t)
                    .map_err(|e| e.with_position(output_column_location(&so.lhs, i).0))?;
            }
        }
        let column_names = lhs.column_names().to_vec();
        // Each text column's common collation (spec/design/collation.md §1 "Set operations",
        // PostgreSQL): an implicit conflict is 42P21 except under UNION ALL, whose column then has
        // none (42P22 only when consumed).
        let none_ok = so.op == SetOpKind::Union && so.all;
        let column_derivs: Vec<Deriv> = column_types
            .iter()
            .enumerate()
            .map(|(i, t)| {
                if !t.collatable() {
                    return Ok(Deriv::None);
                }
                let inputs = [
                    lhs.column_derivs()[i].clone(),
                    rhs.column_derivs()[i].clone(),
                ];
                common_collation(&inputs, none_ok)
            })
            .collect::<Result<_>>()?;
        // Each column keeps the operands' typmod when they agree (PostgreSQL's
        // select_common_typmod, create-table-as.md §2).
        let column_decls: Vec<OutputDecl> = (0..column_types.len())
            .map(|i| {
                common_output_decl(&[lhs.column_decls()[i].clone(), rhs.column_decls()[i].clone()])
            })
            .collect();

        // Trailing ORDER BY resolves keys by OUTPUT column name (no relation scope after a set
        // operation): a qualified key is 42P01, an unknown name is 42703.
        let mut order: Vec<SortKey> = Vec::with_capacity(so.order_by.len());
        for key in &so.order_by {
            let slot = resolve_setop_order_key(key, &column_names)?;
            // An explicit `COLLATE` on a set-operation ORDER BY key (spec/design/collation.md §1):
            // the output column must be text (42804); the name resolves ("C", else loaded or 42704).
            // Absent one, a text key sorts by the column's common collation.
            let coll = match &key.collation {
                None if column_types[slot].collatable() => {
                    resolve_deriv(self, column_derivs[slot].clone())?
                }
                None => None,
                Some(name) => {
                    if !column_types[slot].collatable() {
                        return Err(type_error(
                            "collations are not supported by this column's type".to_string(),
                        ));
                    }
                    resolve_collation_name(self, name)?
                }
            };
            order.push(SortKey {
                col: slot,
                descending: key.descending,
                nulls_first: key.nulls_first,
                collation: coll,
            });
        }

        Ok(SetOpPlan {
            op: so.op,
            all: so.all,
            lhs,
            rhs,
            column_names,
            column_types,
            column_derivs,
            column_decls,
            order,
            limit: resolve_row_count(self, so.limit, true, ptypes)?,
            offset: resolve_row_count(self, so.offset, false, ptypes)?,
            convert,
        })
    }

    /// Unify output column `i` of a set operation's arms — `lhs` and `rhs`, planned to the column
    /// types `l` and `r` — into the column's type, with each arm's conversion to it: host-types.md
    /// §5.3 when a host-registered type or a bare string literal column takes part
    /// ([`Self::unify_host_setop_column`]), else the built-in rule (grammar.md §25), a mismatch
    /// located at the right arm's column (PostgreSQL's select_common_type). A recursive CTE unifies
    /// its two terms by it too (recursive-cte.md §2).
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn unify_setop_arms<'a>(
        &'a self,
        op: SetOpKind,
        lhs: &QueryExpr,
        rhs: &QueryExpr,
        i: usize,
        l: &ResolvedType,
        r: &ResolvedType,
        parent: Option<&Scope<'a>>,
        ptypes: &mut ParamTypes,
    ) -> Result<(ResolvedType, SetopConvert, SetopConvert)> {
        // A host-registered type among the two columns unifies by select_common_type, each arm's
        // values converted to it at execution (host-types.md §5.3).
        if let Some(u) = self.unify_host_setop_column(op, lhs, rhs, i, l, r, parent, ptypes)? {
            return Ok(u);
        }
        // A string-literal column facing a bpchar one adapts to bpchar (an unknown literal is
        // skipped by select_common_type — bpchar.md §5).
        if *l == ResolvedType::Text
            && *r == ResolvedType::Bpchar
            && output_column_is_string_literal(lhs, i)
        {
            return Ok((r.clone(), SetopConvert::None, SetopConvert::None));
        }
        let t = unify_setop_column(l, r, op)
            .map_err(|e| e.with_position(output_column_location(rhs, i).0))?;
        Ok((t, SetopConvert::None, SetopConvert::None))
    }

    /// host-types.md §5.3 for output column `i` of a set operation whose arms' column types are `l`
    /// and `r`: `None` when it does not apply (no host-registered type among them, and no bare
    /// string literal column read as the other arm's built-in type). Otherwise the common type and
    /// each arm's conversion to it. A bare string literal column is unknown-typed and read by the
    /// common type's input; a failure is located at the arm's column.
    #[allow(clippy::too_many_arguments)]
    fn unify_host_setop_column<'a>(
        &'a self,
        op: SetOpKind,
        lhs: &QueryExpr,
        rhs: &QueryExpr,
        i: usize,
        l: &ResolvedType,
        r: &ResolvedType,
        parent: Option<&Scope<'a>>,
        ptypes: &mut ParamTypes,
    ) -> Result<Option<(ResolvedType, SetopConvert, SetopConvert)>> {
        let types = [l.clone(), r.clone()];
        let literal = [
            *l == ResolvedType::Text && output_column_is_string_literal(lhs, i),
            *r == ResolvedType::Text && output_column_is_string_literal(rhs, i),
        ];
        let arms = [lhs, rhs];
        if !select_common_applies(&types, Some(&literal)) {
            // With no host-registered type, a literal column beside a string-native, enum, array
            // or range column is read as that type (types.md §5): resolved here, its error located
            // at the literal, and the value replacing each of the arm's rows' text when they arrive.
            let Some(common) = builtin_literal_common(&types, Some(&literal), common_type) else {
                return Ok(None);
            };
            let mut conv = [SetopConvert::None, SetopConvert::None];
            for k in 0..types.len() {
                if !literal[k] {
                    continue;
                }
                let mut scope = Scope::empty(self);
                scope.parent = parent;
                scope.allow_subquery = true;
                let item = output_column_unknown_item(arms[k], i)
                    .expect("a literal column is a select item");
                let mut agg = AggCtx::Forbidden;
                let (node, _) =
                    adapt_literal_to_common(&scope, &item.expr, &common, &mut agg, ptypes)
                        .map_err(|e| e.with_position(item.expr.location().0))?;
                conv[k] = SetopConvert::Literal(Box::new(node));
            }
            let [lc, rc] = conv;
            return Ok(Some((common, lc, rc)));
        }
        let registry = self.host_registry();
        let common = select_host_common_type(
            registry,
            &types,
            Some(&literal),
            &with_array_rule(common_type),
        )
        .map_err(|f| {
            let mismatch = |a: &ResolvedType, b: &ResolvedType| {
                EngineError::new(
                    SqlState::DatatypeMismatch,
                    format!(
                        "{} types {} and {} cannot be matched",
                        setop_name(op),
                        a.type_name(),
                        b.type_name()
                    ),
                )
            };
            f.err(setop_name(op), &mismatch)
                .with_position(output_column_location(arms[f.at], i).0)
        })?;
        let mut conv = [SetopConvert::None, SetopConvert::None];
        for (k, t) in types.iter().enumerate() {
            if literal[k] {
                if matches!(common, ResolvedType::Array(_)) {
                    // A literal column beside an array of a host type is read by the array's
                    // input, as beside a built-in array (types.md §5). Outlined: the scope is a
                    // large local on the set operation's recursive path.
                    let node = outline(|| -> Result<RExpr> {
                        let mut scope = Scope::empty(self);
                        scope.parent = parent;
                        scope.allow_subquery = true;
                        let item = output_column_unknown_item(arms[k], i)
                            .expect("a literal column is a select item");
                        let mut agg = AggCtx::Forbidden;
                        adapt_literal_to_common(&scope, &item.expr, &common, &mut agg, ptypes)
                            .map(|(node, _)| node)
                            .map_err(|e| e.with_position(item.expr.location().0))
                    })?;
                    conv[k] = SetopConvert::Literal(Box::new(node));
                } else if let ResolvedType::Host(h) = &common {
                    // The literal is read at execution; a malformed one is reported here, at the
                    // literal.
                    if let Some(item) = output_column_unknown_item(arms[k], i) {
                        host_literal_const(&Scope::empty(self), h, &item.expr, Some(ptypes))?;
                    }
                    conv[k] = SetopConvert::Input(h.clone());
                }
                continue;
            }
            if *t == common || *t == ResolvedType::Null {
                continue;
            }
            if is_host_array(t) || is_host_array(&common) {
                // An array converts element-wise through the cast (§5.3 "Arrays of host types").
                if let Some(Some(c)) = host_array_elem_cast(registry, t, &common) {
                    conv[k] = SetopConvert::ArrayCast(c.func);
                    note_host_call(ptypes, registry, c.func);
                }
                continue;
            }
            if (is_host_registered(t) || is_host_registered(&common))
                && let Some(c) = host_implicit_cast(registry, t, &common)
            {
                conv[k] = SetopConvert::Cast(c.func);
                note_host_call(ptypes, registry, c.func);
            }
        }
        let [lc, rc] = conv;
        Ok(Some((common, lc, rc)))
    }

    /// Resolve a VALUES-body relation into a `ValuesPlan` (spec/design/grammar.md §42) — the body
    /// of a `FROM (VALUES …)` derived table. Each value resolves against an EMPTY scope whose parent
    /// is the enclosing query's scope: a non-`LATERAL` body sees no FROM sibling (42703/42P01) but
    /// correlates to an enclosing query level, and an aggregate is 42803; it still sees the
    /// statement's CTE bindings (an uncorrelated subquery inside a value resolves like anywhere). Every row must have the same
    /// arity (42601); the columns' types unify across rows like a set operation (42804 on a
    /// mismatch). A bind parameter is then noted at its column's unified type (so `VALUES (1),($1)`
    /// types `$1` as `int`); a column with no concrete type — all NULL/param — leaves its `$N`
    /// untyped, surfacing 42P18 at `finalize` (jed's no-cross-context inference posture, §26).
    pub(crate) fn plan_values<'a>(
        &'a self,
        rows: &[Vec<Expr>],
        parent: Option<&Scope<'a>>,
        ctes: &'a [&'a CteBinding],
        ptypes: &mut ParamTypes,
    ) -> Result<ValuesPlan> {
        // The parser guarantees at least one row, each with at least one value.
        let arity = rows[0].len();
        // No local relations. A column reference correlates through `parent` — the enclosing
        // query's scope (§42), or for a `LATERAL` VALUES body (§44) the earlier FROM relations
        // first — else is unresolved.
        // CTE bindings stay visible and subqueries are allowed (an uncorrelated one folds early).
        let scope = Scope {
            rels: Vec::new(),
            parent,
            catalog: self,
            allow_subquery: true,
            ctes,
            merges: Vec::new(),
            hidden: Vec::new(),
            sub_rels: Vec::new(),
            star: None,
            storage_collation: false,
            subquery_derivs: Default::default(),
            bindings: None,
            host_probes: Default::default(),
            lateral_view: None,
            lateral_hit: Default::default(),
            grouped_keys: Default::default(),
            lateral_refused: false,
            shares_parent_level: false,
            merge_action: None,
            hints: Default::default(),
        };
        let mut resolved_rows: Vec<Vec<RExpr>> = Vec::with_capacity(rows.len());
        let mut col_types: Vec<ResolvedType> = Vec::with_capacity(arity);
        // Per column: the 0-based bind-parameter slots appearing in it, typed in a second pass from
        // the unified column type (a $N takes its column's type, like a set-operation operand).
        let mut col_params: Vec<Vec<usize>> = vec![Vec::new(); arity];
        // Per column: each row's collation derivation, combined after the loop (collation.md §1).
        let mut col_derivs: Vec<Vec<Deriv>> = vec![Vec::with_capacity(rows.len()); arity];
        // Per column: each row's typmod, combined after the loop (create-table-as.md §2).
        let mut col_typmods: Vec<Vec<OutputDecl>> = vec![Vec::with_capacity(rows.len()); arity];
        // Every value resolves first, then each column's types unify in row order (PostgreSQL's
        // transformValuesClause).
        let mut cell_types: Vec<Vec<ResolvedType>> = Vec::with_capacity(rows.len());
        for row in rows {
            if row.len() != arity {
                return Err(EngineError::new(
                    SqlState::SyntaxError,
                    "VALUES lists must all be the same length",
                ));
            }
            let mut resolved_row = Vec::with_capacity(arity);
            let mut row_types = Vec::with_capacity(arity);
            for (ci, val) in row.iter().enumerate() {
                // Aggregates are not allowed in a VALUES list (a stray one is 42803).
                let mut agg = AggCtx::Forbidden;
                let (node, ty) = resolve(&scope, val, None, &mut agg, ptypes)?;
                if let RExpr::Param(idx0) = &node {
                    col_params[ci].push(*idx0);
                }
                col_derivs[ci].push(derive_collation(&scope, val)?);
                col_typmods[ci].push(derive_output_decl(&scope, val));
                resolved_row.push(node);
                row_types.push(ty);
            }
            resolved_rows.push(resolved_row);
            cell_types.push(row_types);
        }
        for ci in 0..arity {
            // A host-registered type among the column's values unifies by select_common_type, each
            // other value converted to it (host-types.md §5.3).
            let exprs: Vec<&Expr> = rows.iter().map(|r| &r[ci]).collect();
            let mut types: Vec<ResolvedType> = cell_types.iter().map(|r| r[ci].clone()).collect();
            let mismatch = |a: &ResolvedType, b: &ResolvedType| {
                EngineError::new(
                    SqlState::DatatypeMismatch,
                    format!(
                        "VALUES types {} and {} cannot be matched",
                        a.type_name(),
                        b.type_name()
                    ),
                )
            };
            let mut agg = AggCtx::Forbidden;
            let host_unified = unify_host_inputs(
                &scope,
                &exprs,
                &mut resolved_rows
                    .iter_mut()
                    .map(|r| &mut r[ci])
                    .collect::<Vec<_>>(),
                &mut types,
                common_type,
                "VALUES",
                &mismatch,
                &mut agg,
                ptypes,
            )?;
            if let Some(u) = host_unified {
                col_types.push(u);
                continue;
            }
            // A bare string literal read as the column's string-native, enum, array or range type
            // (types.md §5) was converted in place.
            for (ri, t) in types.into_iter().enumerate() {
                cell_types[ri][ci] = t;
            }
            for (ri, row) in rows.iter().enumerate() {
                let val = &row[ci];
                let ty = cell_types[ri][ci].clone();
                if ri == 0 {
                    col_types.push(ty);
                } else if ty == ResolvedType::Bpchar
                    && col_types[ci] == ResolvedType::Text
                    && rows[..ri].iter().all(|r| {
                        matches!(r[ci], Expr::Literal(Literal::Text(_) | Literal::Null, _))
                    })
                {
                    // Bare string literals before the first bpchar row are unknown-typed, so the
                    // column is bpchar (select_common_type skips them — bpchar.md §5).
                    col_types[ci] = ResolvedType::Bpchar;
                } else {
                    col_types[ci] = unify_values_column(&col_types[ci], &ty)
                        .map_err(|e| e.with_position(val.location().0))?;
                }
            }
        }
        // Second pass: note each column's bind parameters at the unified column type. A column with
        // no scalar type (all NULL/param) passes `None` — the parameter stays untyped (42P18).
        for (ci, params_here) in col_params.iter().enumerate() {
            let hint = values_param_type(&col_types[ci]);
            for &idx0 in params_here {
                ptypes.note_col(idx0, hint.clone())?;
            }
        }
        // PostgreSQL names a VALUES relation's columns column1, column2, … ; the derived table's
        // optional column-rename list overrides them at the synthetic relation (cte_synthetic_table).
        let column_names = (1..=arity).map(|i| format!("column{i}")).collect();
        // Each text column's common collation across the rows — PostgreSQL treats a VALUES column
        // like a UNION ALL one (an implicit conflict leaves it with none, never an error).
        let column_derivs = col_types
            .iter()
            .zip(&col_derivs)
            .map(|(t, ds)| {
                if t.collatable() {
                    common_collation(ds, true)
                } else {
                    Ok(Deriv::None)
                }
            })
            .collect::<Result<_>>()?;
        let column_decls = col_typmods.iter().map(|t| common_output_decl(t)).collect();
        Ok(ValuesPlan {
            rows: resolved_rows,
            column_types: col_types,
            column_names,
            column_derivs,
            column_decls,
        })
    }

    /// Execute a resolved VALUES-body relation (spec/design/grammar.md §42): evaluate each row's
    /// values as constants over an EMPTY environment (no local row, no outer row — non-`LATERAL`),
    /// coerce each to the unified column type (the only runtime changes are int → decimal and
    /// f32 → f64, the set-operation rule), and emit the rows. Charges `row_produced` per row plus each value's
    /// `operator_eval` (the evaluator) — the derived table's intrinsic cost (cost.md §3), folded
    /// into the caller's meter via `exec_query_plan`.
    pub(crate) fn exec_values_plan(
        &self,
        plan: &ValuesPlan,
        outer: &[&[Value]],
        params: &[Value],
        ctes: CteCtx,
    ) -> Result<SelectResult> {
        let stmt_rng = self.session.statement_rng();
        let env = EvalEnv {
            exec: self,
            params,
            outer,
            rng: &stmt_rng,
            ctes,
            host_batch: None,
        };
        let mut meter = self.session.new_meter();
        let mut rows: Vec<Vec<Value>> = Vec::with_capacity(plan.rows.len());
        for row in &plan.rows {
            meter.checkpoint()?; // enforce the cost ceiling per produced row (CLAUDE.md §13)
            meter.charge(COSTS.row_produced);
            let mut out = Vec::with_capacity(plan.column_types.len());
            for (ci, e) in row.iter().enumerate() {
                let v = e.eval(&[], &env, &mut meter)?;
                // Widen to the column's unified type (the set-operation rule): int → decimal,
                // f32 → f64, int or decimal → float; every other unified type is a value no-op.
                let v = widen_to_unified(v, &plan.column_types[ci])?;
                out.push(v);
            }
            meter.admit_row(&out)?; // a materialized relation row (memory.md §5.1)
            rows.push(out);
        }
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            profile
                .record_parent("Values".to_string(), meter.accrued)
                .emitted(rows.len());
        }
        Ok(SelectResult {
            column_names: plan.column_names.clone(),
            column_types: plan.column_types.clone(),
            rows,
            cost: meter.accrued,
        })
    }

    /// Execute a resolved set operation: run both operands against the outer environment,
    /// coerce to the unified types, combine per the operator + ALL flag, then sort + window.
    /// Cost is `lhs.cost + rhs.cost` plus the combine's and the sort's per-row keys (cost.md §3
    /// "sort_key / hash_key"); the combine's probes, the sort's comparisons, and the window are
    /// unmetered.
    pub(crate) fn exec_set_op_plan(
        &self,
        plan: &SetOpPlan,
        outer: &[&[Value]],
        params: &[Value],
        ctes: CteCtx,
    ) -> Result<SelectResult> {
        if plan.all
            && matches!(plan.op, SetOpKind::Union)
            && let Some(result) = outline(|| self.union_positions(plan, outer, params, ctes))?
        {
            return Ok(result);
        }
        let left = self.exec_query_plan(&plan.lhs, outer, params, ctes)?;
        let right = self.exec_query_plan(&plan.rhs, outer, params, ctes)?;

        // Convert each operand's values to the unified column types BEFORE matching — the only
        // runtime conversion is integer -> decimal (so an int value and a decimal value compare
        // equal). Integer width promotion needs none (every integer is i64).
        let mut left_rows = left.rows;
        let mut right_rows = right.rows;
        // Both arms arrive charged (memory.md §5.2). Coercion growth is reserved; rows the combine
        // or the LIMIT/OFFSET window drops are released (§5.3).
        let acct = self.session.query_account();
        let before = acct.measure_rows(&left_rows) + acct.measure_rows(&right_rows);
        // The combine and the sort charge their per-row keys on a meter that starts from both arms'
        // cost, so its guard sees the whole statement: every left row, then every right row, unless
        // UNION ALL. A host conversion to the common type charges its casts first, left arm then
        // right.
        let mut meter = self.session.new_meter();
        meter.accrued = left.cost + right.cost;
        if let Some(convert) = &plan.convert {
            let registry = self.host_registry();
            let stmt_rng = self.session.statement_rng();
            let env = EvalEnv {
                exec: self,
                params,
                outer,
                rng: &stmt_rng,
                ctes,
                host_batch: None,
            };
            apply_setop_converts(registry, &convert.lhs, &mut left_rows, &env, &mut meter)?;
            apply_setop_converts(registry, &convert.rhs, &mut right_rows, &env, &mut meter)?;
        }
        coerce_setop_rows(&mut left_rows, &left.column_types, &plan.column_types)?;
        coerce_setop_rows(&mut right_rows, &right.column_types, &plan.column_types)?;
        let coerced = acct.measure_rows(&left_rows) + acct.measure_rows(&right_rows);
        acct.reserve(coerced - before)?;

        if !(matches!(plan.op, SetOpKind::Union) && plan.all) {
            for row in left_rows.iter().chain(right_rows.iter()) {
                charge_hash_keys(&mut meter, row)?;
            }
        }
        let mut rows = combine_setop(plan.op, plan.all, left_rows, right_rows, &acct)?;
        acct.release(coerced - acct.measure_rows(&rows));
        let mut cost = meter.accrued;
        let root_node = if plan.limit.is_some() || plan.offset.is_some() {
            "Limit"
        } else if !plan.order.is_empty() {
            "Sort"
        } else {
            set_op_node_name(plan.op)
        };
        if root_node != set_op_node_name(plan.op)
            && let Some(profile) = self.explain_actual.borrow_mut().as_mut()
        {
            profile
                .record_parent(set_op_node_name(plan.op).to_string(), cost)
                .emitted(rows.len());
        }

        if !plan.order.is_empty() {
            sort_rows(&mut rows, &plan.order, &acct, &mut meter)?;
            cost = meter.accrued;
            if root_node != "Sort"
                && let Some(profile) = self.explain_actual.borrow_mut().as_mut()
            {
                profile
                    .record_parent("Sort".to_string(), cost)
                    .emitted(rows.len());
            }
        }

        // LIMIT / OFFSET window — clamp in the integer domain (counts are non-negative, parser),
        // applied AFTER the sort; unmetered, like every window.
        let len = rows.len();
        let start = plan.offset.unwrap_or(0).min(len as i64) as usize;
        let end = match plan.limit {
            Some(lim) if lim < (len - start) as i64 => start + lim as usize,
            _ => len,
        };
        acct.release(acct.measure_rows(&rows[..start]) + acct.measure_rows(&rows[end..]));
        // The window moves out of the combined rows in place (no copy beside them).
        let mut rows = rows;
        rows.truncate(end);
        rows.drain(..start);
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            profile
                .record_parent(root_node.to_string(), cost)
                .emitted(rows.len());
        }

        Ok(SelectResult {
            column_names: plan.column_names.clone(),
            column_types: plan.column_types.clone(),
            rows,
            cost,
        })
    }
}

/// Convert an arm's rows in place by its columns' conversions (host-types.md §5.3), in row order:
/// each non-NULL value of a cast column is charged the cast function's declared cost before its
/// call, as an element of an array cast is, and of an array column each non-NULL element of each
/// array; a literal column's text is read by the host type's input, or replaced by the literal
/// resolved as the built-in type, evaluated for each row as the arm's item would be had it been
/// written of that type (free for a constant; types.md §5). Every cast column's run prefetches in
/// chunks (extensibility.md §4.2.1).
fn apply_setop_converts(
    registry: &crate::extension::ExtensionRegistry,
    conv: &[SetopConvert],
    rows: &mut [Vec<Value>],
    env: &EvalEnv,
    m: &mut Meter,
) -> Result<()> {
    for (pos, c) in conv.iter().enumerate() {
        match c {
            SetopConvert::None => {}
            SetopConvert::Literal(node) => {
                for row in rows.iter_mut() {
                    if !matches!(row[pos], Value::Text(_)) {
                        continue;
                    }
                    row[pos] = node.eval(&[], env, m)?;
                }
            }
            SetopConvert::Cast(id) => {
                let hf = registry.function(*id);
                let mut run = HostValueRun::new(env.exec, *id);
                for k in 0..rows.len() {
                    if matches!(rows[k][pos], Value::Null) {
                        continue;
                    }
                    m.charge(hf.cost);
                    m.checkpoint()?;
                    hf.charge_size(m, &rows[k][pos..pos + 1])?;
                    let v = std::mem::replace(&mut rows[k][pos], Value::Null);
                    let out = run.call(k, rows.len(), v, |j| rows[j][pos].clone(), m, true)?;
                    rows[k][pos] = out;
                }
            }
            SetopConvert::ArrayCast(id) => {
                // Each element of each array value, as the element-wise array cast converts it
                // (§5.2): every non-NULL element is charged before its call; dimensions and bounds
                // are kept.
                for row in rows.iter_mut() {
                    let Value::Array(a) = std::mem::replace(&mut row[pos], Value::Null) else {
                        continue;
                    };
                    row[pos] = host_call_elements(env.exec, *id, a, m)?;
                }
            }
            SetopConvert::Input(e) => {
                let iz = env.exec.input_zone();
                for row in rows.iter_mut() {
                    if let Value::Text(s) = &row[pos] {
                        row[pos] = crate::host_type::parse_host_in(e, s, Some(&iz))?;
                    }
                }
            }
        }
    }
    Ok(())
}

/// Whether output column `i` of an `INSERT ... SELECT` source is a bare string literal that
/// PostgreSQL leaves `unknown` for the target column to type (see [`output_column_unknown_item`];
/// spec/design/grammar.md §24).
pub(crate) fn output_column_is_string_literal(q: &QueryExpr, i: usize) -> bool {
    output_column_unknown_item(q, i)
        .is_some_and(|item| matches!(item.expr, Expr::Literal(Literal::Text(_), _)))
}

/// The text and location of output column `i` of an `INSERT ... SELECT` source when it is a bare
/// string literal that the target column types (spec/design/grammar.md §24).
pub(crate) fn output_column_string_literal(q: &QueryExpr, i: usize) -> Option<(&str, u32)> {
    match &output_column_unknown_item(q, i)?.expr {
        Expr::Literal(Literal::Text(s), loc) => Some((s.as_str(), loc.0)),
        _ => None,
    }
}

/// The bare parameter (its 1-based number) of output column `i` of an `INSERT ... SELECT` source
/// that the target column types (spec/design/api.md §5) — the same positions where a string literal
/// adapts ([`output_column_unknown_item`]).
pub(crate) fn output_column_param(q: &QueryExpr, i: usize) -> Option<u32> {
    match output_column_unknown_item(q, i)?.expr {
        Expr::Param(n, _) => Some(n),
        _ => None,
    }
}

/// The select item of output column `i` of an `INSERT ... SELECT` source where PostgreSQL leaves an
/// untyped item (a string literal or a bare parameter) `unknown` for the target column to type: an
/// item of a plain SELECT's list (also under a nested WITH) that no ORDER BY or GROUP BY key names by
/// ordinal or alias. A set operation, a `VALUES` query, `SELECT DISTINCT`, or a sort/grouping key on
/// the item resolves it to text first (spec/design/grammar.md §24).
fn output_column_unknown_item(q: &QueryExpr, i: usize) -> Option<&crate::ast::SelectItem> {
    match q {
        QueryExpr::Select(s) if !s.distinct => {
            let SelectItems::Items(items) = &s.items else {
                return None;
            };
            let item = items.get(i)?;
            let ordinal = i as i64 + 1;
            let names_item = |e: &Expr| match e {
                Expr::Literal(Literal::Int(n), _) => *n == ordinal,
                Expr::Column(c, _) => item.alias.as_deref() == Some(c.as_str()),
                _ => false,
            };
            let sorted = s.order_by.iter().any(|k| {
                k.ordinal == Some(ordinal)
                    || (k.ordinal.is_none()
                        && k.expr.is_none()
                        && k.qualifier.is_none()
                        && item.alias.as_deref() == Some(k.column.as_str()))
            });
            let mut grouped = false;
            for g in &s.group_by {
                g.for_each_expr(&mut |e| grouped |= names_item(e));
            }
            (!sorted && !grouped).then_some(item)
        }
        QueryExpr::With(w) => output_column_unknown_item(&w.body, i),
        QueryExpr::Select(_) | QueryExpr::SetOp(_) => None,
    }
}

/// The location of a query's output column `i` — a set-operation operand, an `INSERT … SELECT`
/// source (spec/design/error-fields.md §10.2):
/// the select-list expression of a plain `SELECT`; unknown for a `*` list or any other operand.
pub(crate) fn output_column_location(q: &QueryExpr, i: usize) -> SrcPos {
    match q {
        QueryExpr::Select(s) => match &s.items {
            SelectItems::Items(items) => items.get(i).map_or(SrcPos::NONE, |it| it.expr.location()),
            SelectItems::All(_) => SrcPos::NONE,
        },
        QueryExpr::SetOp(_) | QueryExpr::With(_) => SrcPos::NONE,
    }
}

/// Whether a recursive UNION keeps `row` — no row of `result` equals it — indexing the position it
/// will take in `result` when it is kept (its caller pushes it next).
fn union_keeps(seen: &mut RowIndex, result: &[Row], row: &Row) -> bool {
    let hash = seen.hash(row.iter());
    if seen.find(hash, |at| result[at] == *row).is_some() {
        return false;
    }
    seen.insert(hash, result.len());
    true
}
