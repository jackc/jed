//! Set-returning functions in FROM — planning and row production (mirrors impl/go srf.go): resolve_srf
//! and the per-family resolvers (generate_series, unnest, the JSON each/record/populate functions,
//! JSON_TABLE, and the jed_* catalog relations) plus their row producers — as Engine methods.

use super::*;

impl Engine {
    /// The error of a table function called `name(*)` (PostgreSQL's call of name() with no
    /// arguments, aggregates.md §5): a set-returning name resolved with no arguments is 42883 when
    /// that fails ("function name() does not exist") and 42809 when it resolves; any other name is
    /// the expression call's error (42809 for a scalar function of no arguments, 42803 for an
    /// aggregate).
    pub(crate) fn star_table_function<'a>(
        &'a self,
        name: &str,
        parent: Option<&Scope<'a>>,
        ctes: &'a [&'a CteBinding],
        ptypes: &mut ParamTypes,
    ) -> EngineError {
        let reg = self.host_registry();
        if reg.reserved_tier().is_set_returning_name(name) || reg.has_set_function(name) {
            return match self.resolve_srf(
                name,
                SrcPos::NONE,
                &[],
                None,
                None,
                None,
                parent,
                ctes,
                ptypes,
            ) {
                Ok(_) => star_on_non_aggregate(name),
                Err(e) if is_undefined_function(&e) => no_zero_arg_function(name),
                Err(e) => e,
            };
        }
        let call = bare_call(name, true);
        match resolve(
            &Scope::empty(self),
            &call,
            None,
            &mut AggCtx::Forbidden,
            ptypes,
        ) {
            Ok(_) => star_on_non_aggregate(name),
            Err(e) => e,
        }
    }

    /// Resolve a table function to a synthetic relation and its generator (functions.md §10).
    /// Its arguments see earlier FROM items through the implicit lateral parent. A single
    /// output column's name follows PostgreSQL's single-column
    /// function-alias rule (`srf_column_name`): a named OUT parameter, else the table alias when one
    /// is given (`unnest(xs) AS g` ⇒ column `g`), else the function name. Returns `(synthetic table, resolved args, kind)`.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn resolve_srf<'a>(
        &'a self,
        name: &str,
        name_pos: SrcPos,
        args: &[Expr],
        arg_names: Option<&[Option<String>]>,
        alias: Option<&str>,
        column_defs: Option<&[TypeFieldDef]>,
        parent: Option<&Scope<'a>>,
        ctes: &'a [&'a CteBinding],
        ptypes: &mut ParamTypes,
    ) -> Result<HostSrfResolved> {
        // CTE bindings are inherited so an arg subquery can reference a CTE (cte.md §2).
        let arg_scope = || Scope {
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
            view_body: false,
            subquery_derivs: Default::default(),
            bindings: None,
            host_probes: Default::default(),
            lateral_view: None,
            lateral_hit: Default::default(),
            grouped_keys: Default::default(),
            lateral_refused: false,
            shares_parent_level: false,
            merge_action: None,
            // Arguments are resolved with PostgreSQL's `p_lateral_active` set, so a hint never
            // suggests LATERAL from here (error-fields.md §11.8).
            hints: ScopeHints {
                lateral_active: true,
                ..Default::default()
            },
        };
        // A set-returning host function or definition (host_srf.rs): its own name, or, once the
        // built-in resolver declines a call with 42883, a built-in set-returning name it overloads.
        let reg = self.host_registry();
        let host_set = |ptypes: &mut ParamTypes| {
            self.resolve_host_srf(
                name,
                args,
                arg_names,
                alias,
                column_defs,
                &arg_scope(),
                ptypes,
            )
        };
        if reg.has_set_function(name) && !reg.reserved_tier().is_set_returning_name(name) {
            return host_set(ptypes);
        }
        // A built-in set-returning name no resolver hook types registers its rows as set-returning
        // functions naming their set kernels (builtin-registration.md §7 step 6c item 4): its calls
        // are matched with the host set-returning functions of the name, as a scalar call is.
        let tier = reg.reserved_tier();
        if tier.set_hook(name).is_none() && tier.has_set_registrations(name) {
            return host_set(ptypes);
        }
        let arg_scope = arg_scope();
        if tier.set_hook(name).is_none() && !tier.is_set_returning_name(name) {
            // Resolve the call itself, including named arguments, host hooks and aggregate errors.
            let mut call = bare_call(name, false);
            if let Expr::FuncCall {
                args: values,
                arg_names: names,
                pos,
                ..
            } = &mut call
            {
                *values = args.to_vec();
                *names = arg_names.map(|n| Box::new(n.to_vec()));
                *pos = name_pos;
            }
            let (node, ty) = resolve(&arg_scope, &call, None, &mut AggCtx::Forbidden, ptypes)?;
            no_column_definitions(name, column_defs)?;
            let mut table = self.srf_table(name, alias, type_from_resolved(&ty)?);
            if ty.collatable() {
                set_synthetic_collation(
                    &mut table.columns[0],
                    &derive_collation(&arg_scope, &call)?,
                );
            }
            return Ok((table, vec![node], SrfKind::Scalar, None));
        }
        // A host argument converts by a retry once the resolution as written declines it, into the
        // family of the function's [[set_returning]] rows (host-types.md §5.2 "A resolver-routed
        // function's argument"). The arguments' scope is fresh per call, so is its memo.
        let operands: Vec<&Expr> = args.iter().collect();
        let out = std::cell::RefCell::new(None);
        let stepped = host_operand_step(
            &arg_scope,
            OperandStepForm::Call(name.to_string()),
            &operands,
            &set_returning_families(reg.reserved_tier(), name),
            &|ops, _, params| {
                let r = self.resolve_srf_as_written(
                    name,
                    ops.unwrap_or(args),
                    arg_names,
                    alias,
                    column_defs,
                    &arg_scope,
                    params,
                )?;
                *out.borrow_mut() = Some(r);
                Ok((RExpr::ConstNull, ResolvedType::Null))
            },
            &mut AggCtx::Forbidden,
            ptypes,
        );
        if let Err(e) = stepped {
            if is_undefined_function(&e) && reg.has_set_function(name) {
                return host_set(ptypes);
            }
            return Err(e);
        }
        let (table, rargs, kind) = out.into_inner().expect("a resolved set-returning function");
        Ok((table, rargs, kind, None))
    }

    /// [`Engine::resolve_srf`] over the arguments as given, resolved in `arg_scope`.
    #[allow(clippy::too_many_arguments)]
    fn resolve_srf_as_written<'a>(
        &'a self,
        name: &str,
        args: &[Expr],
        arg_names: Option<&[Option<String>]>,
        alias: Option<&str>,
        column_defs: Option<&[TypeFieldDef]>,
        arg_scope: &Scope<'a>,
        ptypes: &mut ParamTypes,
    ) -> Result<(Box<Table>, Vec<RExpr>, SrfKind)> {
        // A name a resolver hook is registered with (builtin-registration.md §7 step 6b) is typed by
        // the hook; the registry answers which hook owns the call.
        if let Some(hook) = self.host_registry().reserved_tier().set_hook(name) {
            return self.run_set_hook(
                hook,
                name,
                args,
                arg_names,
                alias,
                column_defs,
                arg_scope,
                ptypes,
            );
        }
        no_named_no_column_definitions(name, arg_names, column_defs)?;
        Err(EngineError::new(
            SqlState::UndefinedFunction,
            format!("function does not exist: {name}"),
        )
        .hinted(error_hint::FUNCTION_NO_MATCH))
    }

    /// A domain record column exposes the erased type for expression resolution but keeps
    /// its declaration for assignment, view dependencies, and projected output columns.
    fn domain_record_column(
        &self,
        name: &str,
        type_name: &str,
        tm: &Option<TypeMod>,
        scalar_only: bool,
    ) -> Result<Option<Column>> {
        let Some(er) = self.read_snap().erase_decl(type_name, tm)? else {
            return Ok(None);
        };
        self.trace_type(&er.domain.name);
        let d = self
            .read_snap()
            .domain(&er.domain.name)
            .expect("erased a domain");
        let ty = if er.domain.element {
            Type::Array(Box::new(d.ty.clone()))
        } else {
            d.ty.clone()
        };
        if scalar_only
            && ty.as_scalar().is_none()
            && !matches!(&ty,Type::Host(h) if h.entry.as_ref().is_some_and(|e| e.scalarless_builtin()))
        {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                "a non-scalar JSON record column is not supported yet",
            ));
        }
        let mut col = jt_column(name, ty, d.decimal);
        col.varchar_len = d.varchar_len;
        col.temporal = d.temporal;
        col.collation = d.collation.clone();
        col.domain = Some(er.domain);
        Ok(Some(col))
    }

    pub(crate) fn resolve_record_column(&self, d: &TypeFieldDef) -> Result<Column> {
        if let Some(col) = self.domain_record_column(&d.name, &d.type_name, &d.type_mod, false)? {
            return Ok(col);
        }
        Ok(jt_column(&d.name, self.resolve_coldef_type(d)?, None))
    }

    fn jt_scalar_column(&self, name: &str, type_name: &str, array: bool) -> Result<Column> {
        if array {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                "an array JSON_TABLE column is not supported yet",
            ));
        }
        if let Some(col) = self.domain_record_column(name, type_name, &None, true)? {
            return Ok(col);
        }
        Ok(jt_column(name, jt_scalar_type(self, type_name)?, None))
    }

    /// Typed sources (unnest, host, JSON_TABLE) apply a domain's base modifier before checks.
    pub(crate) fn assign_record_column(
        &self,
        col: &Column,
        v: Value,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Value> {
        let v = if col.domain.is_some() {
            let ct = self.read_snap().resolve_col_type(&col.ty);
            self.metered_store(meter, |iz| {
                coerce_for_store(v, &ct, Typmod::of_column(col), false, &col.name, iz)
            })?
        } else {
            v
        };
        self.enforce_column_domain(col, &v, env.rng, meter)?;
        Ok(v)
    }

    /// Resolve a json/jsonb RECORD-returning SRF (R1 — `json[b]_to_record` / `json[b]_to_recordset`,
    /// json-table.md §2): the one argument is a json/jsonb document; the output columns come from the
    /// C0 col-def list `AS t(col type, …)` (required — else 42601). The synthetic table's columns are
    /// the declared types (a composite/array column type is a deferred `0A000`).
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn resolve_json_record(
        &self,
        name: &str,
        jsonb: bool,
        set: bool,
        args: &[Expr],
        alias: Option<&str>,
        column_defs: Option<&[TypeFieldDef]>,
        arg_scope: &Scope,
        ptypes: &mut ParamTypes,
    ) -> Result<(Box<Table>, Vec<RExpr>, SrfKind)> {
        if args.len() != 1 {
            return Err(no_func_overload(name));
        }
        // json and jsonb are their entries (builtin-registration.md §3.6 item 5): adopted on the
        // host path.
        let (rarg, t) = resolve_adopting_entry(
            arg_scope,
            &args[0],
            if jsonb {
                crate::host_type::jsonb_entry()
            } else {
                crate::host_type::json_entry()
            },
            &mut AggCtx::Forbidden,
            ptypes,
        )?;
        let ok = t == ResolvedType::Null || (jsonb && t.is_jsonb()) || (!jsonb && t.is_json());
        if !ok {
            return Err(no_func_overload(name));
        }
        let defs = column_defs.ok_or_else(|| {
            EngineError::new(
                SqlState::SyntaxError,
                format!("a column definition list is required for function {name}"),
            )
        })?;
        check_coldef_names(defs)?;
        let mut columns = Vec::with_capacity(defs.len());
        for d in defs {
            if let Some(col) =
                self.domain_record_column(&d.name, &d.type_name, &d.type_mod, true)?
            {
                columns.push(col);
                continue;
            }
            // A composite/array column type in the col-def list is a deferred 0A000 follow-on.
            if d.type_name.ends_with("[]")
                || self.composite_type(&d.type_name).is_some()
                || self.enum_type(&d.type_name).is_some()
            {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "a composite/array column in a record column-definition list is not supported yet",
                ));
            }
            // A built-in with no scalar member (uuid, bytea, json, jsonb, jsonpath:
            // builtin-registration.md §3.6 item 5) is its entry.
            let (ty, tm) = match crate::host_type::scalarless_builtin_named(&d.type_name) {
                Some(_) => resolve_builtin_decl(&d.type_name, &d.type_mod)?,
                None => {
                    let (st, tm) = resolve_type_and_typmod(&d.type_name, &d.type_mod)?;
                    (Type::Scalar(st), tm)
                }
            };
            columns.push(Column {
                name: d.name.clone(),
                ty,
                decimal: tm.decimal,
                varchar_len: tm.varchar_len,
                temporal: tm.temporal,
                primary_key: false,
                not_null: false,
                default: None,
                default_expr: None,
                identity: None,
                collation: None,
                no_collation: false,
                collation_conflict: false,
                domain: None,
                generated: None,
                generated_virtual: false,
            });
        }
        let table = Box::new(Table {
            name: alias.unwrap_or(name).to_string(),
            columns,
            pk: Vec::new(),
            checks: Vec::new(),
            indexes: Vec::new(),
            foreign_keys: Vec::new(),
            exclusions: Vec::new(),
            on_commit: crate::catalog::OnCommit::PreserveRows,
            scalar_func: false,
        });
        Ok((table, vec![rarg], SrfKind::JsonRecord { jsonb, set }))
    }

    /// Resolve a json/jsonb POPULATE-RECORD SRF (R2 — `json[b]_populate_record(set)`, json-table.md
    /// §2): the FIRST argument is a (typically NULL) value whose COMPOSITE TYPE supplies the output
    /// column shape; the SECOND is the json/jsonb document. Reuses the R1 row machinery
    /// (`SrfKind::JsonRecord`) — only the column source differs (a composite type vs a col-def list).
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn resolve_json_populate(
        &self,
        name: &str,
        jsonb: bool,
        set: bool,
        args: &[Expr],
        alias: Option<&str>,
        arg_scope: &Scope,
        ptypes: &mut ParamTypes,
    ) -> Result<(Box<Table>, Vec<RExpr>, SrfKind)> {
        if args.len() != 2 {
            return Err(no_func_overload(name));
        }
        // The base argument's COMPOSITE type fixes the columns, and its VALUE is the row the JSON
        // members overwrite (json-table.md §2): a member missing from the document keeps the base
        // field (NULL when the base is NULL, the usual `NULL::type` call).
        let (base, bt) = resolve(arg_scope, &args[0], None, &mut AggCtx::Forbidden, ptypes)?;
        let ctype = match &bt {
            ResolvedType::Composite(r) => {
                // A named composite supplies the columns; an anonymous `record` base is `0A000`.
                let tname = r.name.as_deref().ok_or_else(|| {
                    EngineError::new(
                        SqlState::FeatureNotSupported,
                        "an anonymous record base is not supported yet",
                    )
                })?;
                self.composite_type(tname).ok_or_else(|| {
                    EngineError::new(SqlState::UndefinedObject, "composite type no longer exists")
                })?
            }
            _ => {
                return Err(EngineError::new(
                    SqlState::DatatypeMismatch,
                    format!("the first argument of {name} must be a composite type"),
                ));
            }
        };
        let columns: Vec<Column> = ctype
            .fields
            .iter()
            .map(|f| Column {
                name: f.name.clone(),
                ty: f.ty.clone(),
                decimal: f.decimal,
                varchar_len: f.varchar_len,
                temporal: f.temporal,
                primary_key: false,
                not_null: false,
                default: None,
                default_expr: None,
                identity: None,
                collation: f
                    .domain
                    .as_ref()
                    .and_then(|du| self.read_snap().domain(&du.name)?.collation.clone()),
                no_collation: false,
                collation_conflict: false,
                domain: f.domain.clone(),
                generated: None,
                generated_virtual: false,
            })
            .collect();
        // json and jsonb are their entries (builtin-registration.md §3.6 item 5): adopted on the
        // host path.
        let (doc, dt) = resolve_adopting_entry(
            arg_scope,
            &args[1],
            if jsonb {
                crate::host_type::jsonb_entry()
            } else {
                crate::host_type::json_entry()
            },
            &mut AggCtx::Forbidden,
            ptypes,
        )?;
        if !(dt == ResolvedType::Null || (jsonb && dt.is_jsonb()) || (!jsonb && dt.is_json())) {
            return Err(no_func_overload(name));
        }
        let table = Box::new(Table {
            name: alias.unwrap_or(name).to_string(),
            columns,
            pk: Vec::new(),
            checks: Vec::new(),
            indexes: Vec::new(),
            foreign_keys: Vec::new(),
            exclusions: Vec::new(),
            on_commit: crate::catalog::OnCommit::PreserveRows,
            scalar_func: false,
        });
        // The SRF args are the json DOCUMENT then the BASE row (the R1 `_to_record` forms have only
        // the document); the R1 row generator fills the base row's fields from the document.
        Ok((table, vec![doc, base], SrfKind::JsonRecord { jsonb, set }))
    }

    /// Resolve a `JSON_TABLE(ctx, path COLUMNS (…))` source (T1, json-table.md §3) → its synthetic
    /// relation (the flattened columns), the `[ctx]` arg, and the resolved [`JtPlan`].
    pub(crate) fn resolve_json_table<'a>(
        &'a self,
        jt: &JsonTable,
        alias: Option<&str>,
        parent: Option<&Scope<'a>>,
        ctes: &'a [&'a CteBinding],
        ptypes: &mut ParamTypes,
    ) -> Result<(Box<Table>, Vec<RExpr>, JtPlan)> {
        // The ctx / root path see only params + the lateral prefix (never sibling columns of THIS
        // relation) — an empty-local-rels scope chained to `parent`, exactly like an SRF (§44).
        let arg_scope = Scope {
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
            view_body: false,
            subquery_derivs: Default::default(),
            bindings: None,
            host_probes: Default::default(),
            lateral_view: None,
            lateral_hit: Default::default(),
            grouped_keys: Default::default(),
            lateral_refused: false,
            shares_parent_level: false,
            merge_action: None,
            // Arguments are resolved with PostgreSQL's `p_lateral_active` set, so a hint never
            // suggests LATERAL from here (error-fields.md §11.8).
            hints: ScopeHints {
                lateral_active: true,
                ..Default::default()
            },
        };
        // The context item (json / jsonb / text, coerced to a jsonb document at eval).
        let (rctx, ctx_ty) = resolve_under(
            &arg_scope,
            &jt.ctx,
            &ResolvedType::jsonb(),
            &mut AggCtx::Forbidden,
            ptypes,
        )?;
        if !matches!(ctx_ty, ResolvedType::Text | ResolvedType::Null)
            && !ctx_ty.is_json()
            && !ctx_ty.is_jsonb()
        {
            return Err(EngineError::new(
                SqlState::DatatypeMismatch,
                format!(
                    "the context item of JSON_TABLE must be json/jsonb/text, not {}",
                    ctx_ty.type_name()
                ),
            ));
        }
        // The root path — a constant jsonpath (a string literal compiles).
        let (rpath, pt) = resolve_under(
            &arg_scope,
            &jt.path,
            &ResolvedType::jsonpath(),
            &mut AggCtx::Forbidden,
            ptypes,
        )?;
        if !pt.is_jsonpath() {
            return Err(EngineError::new(
                SqlState::DatatypeMismatch,
                "the path of JSON_TABLE must be a constant jsonpath",
            ));
        }
        let root_path = match &rpath {
            RExpr::ConstJsonPath(s) => s.clone(),
            _ => {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "a non-constant JSON_TABLE path is not supported",
                ));
            }
        };
        // The PASSING values (json-sql-functions.md §5.4) follow the context in the SRF's args.
        let (passing, passing_names) =
            resolve_json_passing(&arg_scope, &jt.passing, &mut AggCtx::Forbidden, ptypes)?;
        // Every column name across the whole COLUMNS tree is unique (42712, PostgreSQL's
        // CheckDuplicateColumnOrPathNames, checked before the columns themselves resolve).
        check_jt_duplicate_names(&jt.columns, &mut std::collections::HashSet::new())?;
        let mut out_columns: Vec<Column> = Vec::new();
        let mut defaults: Vec<RExpr> = Vec::new();
        let columns = self.resolve_jt_columns(
            &jt.columns,
            &mut out_columns,
            &arg_scope,
            ptypes,
            &mut defaults,
        )?;
        let width = out_columns.len();
        let table = Box::new(Table {
            name: alias.unwrap_or("json_table").to_string(),
            columns: out_columns,
            pk: Vec::new(),
            checks: Vec::new(),
            indexes: Vec::new(),
            foreign_keys: Vec::new(),
            exclusions: Vec::new(),
            on_commit: crate::catalog::OnCommit::PreserveRows,
            scalar_func: false,
        });
        // The args: the context, the PASSING values, then the columns' DEFAULT expressions.
        let mut args = vec![rctx];
        args.extend(passing);
        args.extend(defaults);
        Ok((
            table,
            args,
            JtPlan {
                root_path,
                passing_names,
                width,
                columns,
            },
        ))
    }

    /// Recursively resolve a `JSON_TABLE` `COLUMNS` tree, flattening the leaf columns into
    /// `out_columns` (pre-order, declaration order) and assigning each its flat output index. A
    /// column's `ON EMPTY` / `ON ERROR` `DEFAULT expr` is appended to `defaults` (json-sql-functions.md
    /// §5.3), the column keeping its index.
    pub(crate) fn resolve_jt_columns(
        &self,
        cols: &[JtColumn],
        out_columns: &mut Vec<Column>,
        arg_scope: &Scope,
        ptypes: &mut ParamTypes,
        defaults: &mut Vec<RExpr>,
    ) -> Result<Vec<JtCol>> {
        let mut resolved = Vec::with_capacity(cols.len());
        let mut ordinality_found = false; // at most one FOR ORDINALITY column per COLUMNS level (PG)
        for col in cols {
            match col {
                JtColumn::Ordinality { name } => {
                    if ordinality_found {
                        return Err(EngineError::new(
                            SqlState::SyntaxError,
                            "only one FOR ORDINALITY column is allowed",
                        ));
                    }
                    ordinality_found = true;
                    let idx = out_columns.len();
                    out_columns.push(jt_column(name, Type::Scalar(ScalarType::Int32), None));
                    resolved.push(JtCol::Ordinality { idx });
                }
                JtColumn::Regular {
                    name,
                    type_name,
                    array,
                    path,
                    wrapper,
                    keep_quotes,
                    on_empty,
                    on_error,
                } => {
                    let column = self.jt_scalar_column(name, type_name, *array)?;
                    let st = &column.ty;
                    if !*keep_quotes {
                        return Err(EngineError::new(
                            SqlState::FeatureNotSupported,
                            "JSON_TABLE OMIT QUOTES is not supported yet",
                        ));
                    }
                    let query = st.is_json() || st.is_jsonb();
                    if !query && !matches!(wrapper, JsonWrapper::Without) {
                        return Err(EngineError::new(
                            SqlState::FeatureNotSupported,
                            "a WRAPPER on a scalar JSON_TABLE column is not supported yet",
                        ));
                    }
                    let compiled =
                        jt_compile_path(path.as_deref(), name, self.session.env.property())?;
                    let idx = out_columns.len();
                    out_columns.push(column.clone());
                    let mut behavior = |clause: &Option<JsonBehavior>| -> Result<_> {
                        let (b, default) = resolve_json_behavior(
                            arg_scope,
                            clause.as_ref(),
                            JsonOnBehavior::Null,
                            st,
                            ptypes,
                        )?;
                        let at = default.map(|d| {
                            defaults.push(d);
                            defaults.len() - 1
                        });
                        Ok((b, at))
                    };
                    let (on_empty, on_empty_default) = behavior(on_empty)?;
                    let (on_error, on_error_default) = behavior(on_error)?;
                    resolved.push(JtCol::Regular {
                        idx,
                        column: Box::new(column),
                        path: compiled,
                        query,
                        wrapper: *wrapper,
                        on_empty,
                        on_error,
                        on_empty_default,
                        on_error_default,
                    });
                }
                JtColumn::Exists {
                    name,
                    type_name,
                    array,
                    path,
                    on_error,
                } => {
                    let column = self.jt_scalar_column(name, type_name, *array)?;
                    let compiled =
                        jt_compile_path(path.as_deref(), name, self.session.env.property())?;
                    let idx = out_columns.len();
                    out_columns.push(column.clone());
                    resolved.push(JtCol::Exists {
                        idx,
                        column: Box::new(column),
                        path: compiled,
                        on_error: on_error.unwrap_or(JsonOnBehavior::False),
                    });
                }
                JtColumn::Nested { path, columns } => {
                    let compiled =
                        crate::jsonpath::JsonPath::compile(path, self.session.env.property())?
                            .render();
                    let nested =
                        self.resolve_jt_columns(columns, out_columns, arg_scope, ptypes, defaults)?;
                    resolved.push(JtCol::Nested {
                        path: compiled,
                        columns: nested,
                    });
                }
            }
        }
        Ok(resolved)
    }

    /// Generate the rows of a `JSON_TABLE` SRF (T1, json-table.md §3) — the default-plan recursive
    /// expansion (parent→child LEFT OUTER, sibling NESTED paths UNIONed).
    pub(crate) fn json_table_rows(
        &self,
        srf: &SrfPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Vec<Row>> {
        let plan = srf
            .json_table
            .as_ref()
            .expect("a JsonTable SRF carries its plan");
        // The PASSING values are evaluated first, as PostgreSQL's JSON_TABLE does (even for a NULL
        // context).
        let npass = plan.passing_names.len();
        let bindings = passing_bindings(
            &srf.args[1..1 + npass],
            &plan.passing_names,
            &[],
            env,
            meter,
        )?;
        let defaults = &srf.args[1 + npass..];
        let vars = crate::jsonpath::Vars::Passing {
            vars: &bindings,
            count: plan.passing_names.len() as i64,
        };
        let ctx = srf.args[0].eval(&[], env, meter)?;
        if matches!(ctx, Value::Null) {
            return Ok(Vec::new());
        }
        // A `json` context is converted to `jsonb`, as PostgreSQL casts it (jsonpath.md §5); a
        // `text` context is parsed the same way (malformed → 22P02, outside ON ERROR — json.md §4.2).
        let node = match &ctx {
            Value::Json(s) | Value::Text(s) => json::jsonb_in(s)?,
            other => json_arg_node(other)?,
        };
        // The root path → the sequence of row items (a structural error here yields no rows).
        let casing = env.exec.session.env.property();
        let root = crate::jsonpath::compile_metered(&plan.root_path, casing, meter)?;
        // A navigation error yields no rows; a cost abort or a missing variable propagates
        // (jsonpath.md §7).
        let items = match crate::jsonpath::eval(&root, &node, jt_eval(vars, casing), meter) {
            Ok(items) => items,
            Err(e) if e.code().starts_with("22") => Vec::new(),
            Err(e) => return Err(e),
        };
        // Expand the column tree over the root sequence → sparse rows, then materialize.
        let sparse = expand_jt_level(&plan.columns, &items, vars, defaults, env, meter)?;
        let mut out = Vec::with_capacity(sparse.len());
        for assignment in sparse {
            meter.checkpoint()?;
            meter.charge(COSTS.generated_row);
            let mut row = vec![Value::Null; plan.width];
            for (idx, v) in assignment {
                row[idx] = v;
            }
            out.push(row);
        }
        Ok(out)
    }

    /// Resolve `generate_series(start, stop[, step])` (spec/design/functions.md §10): 2 or 3
    /// integer or decimal args, or the timestamp forms
    /// ([`resolve_timestamp_series`](Self::resolve_timestamp_series)); a wrong arity/type is
    /// `42883`. The produced column is typed at the
    /// PROMOTED integer type of the args (PG), or `decimal` when any arg is a decimal (the numeric
    /// overload); a NULL-typed arg contributes no width (the call yields zero rows at exec).
    /// All-NULL defaults i64.
    pub(crate) fn resolve_generate_series(
        &self,
        args: &[Expr],
        alias: Option<&str>,
        arg_scope: &Scope,
        ptypes: &mut ParamTypes,
    ) -> Result<(Box<Table>, Vec<RExpr>, SrfKind)> {
        if !(2..=4).contains(&args.len()) {
            return Err(no_func_overload("generate_series"));
        }
        // With a step, a string literal or a parameter waits for the typed arguments, which select
        // the integer or the timestamp form; a parameter an earlier occurrence typed counts as one.
        let mut firsts: Vec<Option<(RExpr, ResolvedType)>> = Vec::with_capacity(args.len());
        firsts.resize_with(args.len(), || None);
        if args.len() > 2 {
            let mut timestamps = args.len() == 4;
            let mut tys = Vec::with_capacity(args.len());
            for (a, first) in args.iter().zip(&mut firsts) {
                let ty = match a {
                    Expr::Literal(Literal::Text(_), _) => ResolvedType::Null,
                    Expr::Param(n1, _) => match ptypes.types.get(*n1 as usize - 1) {
                        Some(Some(ct)) => resolved_of_param_type(ct),
                        _ => ResolvedType::Null,
                    },
                    _ => {
                        let (r, t) = resolve(arg_scope, a, None, &mut AggCtx::Forbidden, ptypes)?;
                        *first = Some((r, t.clone()));
                        t
                    }
                };
                timestamps |= ty.is_timestamp() || ty.is_timestamptz() || ty.is_interval();
                tys.push(ty);
            }
            if timestamps {
                return self.resolve_timestamp_series(args, firsts, &tys, alias, arg_scope, ptypes);
            }
        }
        let mut rargs = Vec::with_capacity(args.len());
        let mut result: Option<ScalarType> = None;
        let mut numeric = false;
        for (a, first) in args.iter().zip(firsts) {
            // An integer literal keeps its own type (types.md §6: generate_series(1, 3) is i32, as
            // in PostgreSQL); a parameter takes i64.
            let ctx = matches!(a, Expr::Param(..)).then_some(ScalarType::Int64);
            let (r, t) = match first {
                Some(r) => r,
                None => resolve(arg_scope, a, ctx, &mut AggCtx::Forbidden, ptypes)?,
            };
            match t {
                ResolvedType::Int(st) => {
                    result = Some(match result {
                        Some(prev) if prev.rank() >= st.rank() => prev,
                        _ => st,
                    });
                }
                // A decimal argument selects the numeric overload; integers promote to it.
                ResolvedType::Decimal => numeric = true,
                ResolvedType::Null => {}
                _ => return Err(no_func_overload("generate_series")),
            }
            rargs.push(r);
        }
        let result = if numeric {
            ScalarType::Decimal
        } else {
            result.unwrap_or(ScalarType::Int64)
        };
        let table = self.srf_table("generate_series", alias, Type::Scalar(result));
        Ok((table, rargs, SrfKind::GenerateSeries))
    }

    /// Resolve the timestamp forms of `generate_series` (functions.md §10): start and stop of one of
    /// timestamp / timestamptz, an interval step, and, for timestamptz only, a zone name. `firsts` and
    /// `tys` are the arguments already resolved and their types; a string literal or parameter is left
    /// unresolved, and is read here as its slot's type. With neither bound typed they are timestamptz,
    /// the preferred type of PostgreSQL's date/time category. Anything else, a date bound included, is
    /// `42883`.
    fn resolve_timestamp_series(
        &self,
        args: &[Expr],
        firsts: Vec<Option<(RExpr, ResolvedType)>>,
        tys: &[ResolvedType],
        alias: Option<&str>,
        arg_scope: &Scope,
        ptypes: &mut ParamTypes,
    ) -> Result<(Box<Table>, Vec<RExpr>, SrfKind)> {
        let zoneless = args.len() == 3 && tys[..2].iter().any(ResolvedType::is_timestamp);
        let bound = if zoneless {
            ResolvedType::timestamp()
        } else {
            ResolvedType::timestamptz()
        };
        let slots = [
            bound.clone(),
            bound.clone(),
            ResolvedType::interval(),
            ResolvedType::Text,
        ];
        let mut rargs = Vec::with_capacity(args.len());
        for ((a, first), slot) in args.iter().zip(firsts).zip(&slots) {
            let mut r = match first {
                Some(r) => r,
                None => resolve_arg_adopting(arg_scope, a, slot, &mut AggCtx::Forbidden, ptypes)?,
            };
            if *slot == ResolvedType::Text {
                r = text_operand(r);
            }
            let (node, ty) = r;
            if ty != ResolvedType::Null && ty != *slot {
                return Err(no_func_overload("generate_series"));
            }
            rargs.push(node);
        }
        let table = self.srf_table("generate_series", alias, type_from_resolved(&bound)?);
        Ok((table, rargs, SrfKind::GenerateTimestampSeries))
    }

    /// Resolve `unnest(anyarray)` (spec/design/array-functions.md §9, §13): the single argument must
    /// be an array (binding `ELEM` := its element type, the produced column's type), else `42883`
    /// (a non-array, e.g. `unnest(5)`). A bare untyped `NULL` argument leaves `ELEM` undeterminable
    /// → `42P18` (jed's polymorphic posture, exactly like `array_append(NULL, NULL)`); a *typed*
    /// NULL array (`NULL::i32[]`) resolves and yields zero rows at exec. `ELEM` may be a **scalar
    /// or a composite** (AF7 — `unnest(composite[])`): the synthetic column is typed at the bound
    /// element type directly (`type_from_resolved`), so a composite array produces composite rows.
    /// An anonymous-record element (`unnest(ARRAY[ROW(…)])`) makes `unnest` a function returning
    /// `record`, which in `FROM` needs a column-definition list (`AS u(a i32, b text)`) — without one
    /// `42601`, as in PostgreSQL (composite.md §13); with one the relation has the declared columns
    /// (`resolve_unnest_record`). A list on any other `unnest` is `42601`.
    pub(crate) fn resolve_unnest(
        &self,
        args: &[Expr],
        alias: Option<&str>,
        column_defs: Option<&[TypeFieldDef]>,
        arg_scope: &Scope,
        ptypes: &mut ParamTypes,
    ) -> Result<(Box<Table>, Vec<RExpr>, SrfKind)> {
        if column_defs.is_some() && args.len() > 1 {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "UNNEST() with multiple arguments cannot have a column definition list",
            ));
        }
        if args.len() != 1 {
            return Err(no_func_overload("unnest"));
        }
        let (rarg, t) = resolve(arg_scope, &args[0], None, &mut AggCtx::Forbidden, ptypes)?;
        let elem_ty = match &t {
            ResolvedType::Array(elem) if matches!(&**elem, ResolvedType::Composite(c) if c.name.is_none()) =>
            {
                let ResolvedType::Composite(rec) = &**elem else {
                    unreachable!("matched an anonymous composite element above")
                };
                let Some(defs) = column_defs else {
                    return Err(EngineError::new(
                        SqlState::SyntaxError,
                        "a column definition list is required for functions returning \"record\"",
                    ));
                };
                let table = self.resolve_unnest_record(rec, defs, alias)?;
                return Ok((table, vec![rarg], SrfKind::UnnestRecord));
            }
            ResolvedType::Array(elem) if column_defs.is_some() => {
                return Err(EngineError::new(
                    SqlState::SyntaxError,
                    if matches!(&**elem, ResolvedType::Composite(_)) {
                        "a column definition list is redundant for a function returning a named composite type"
                    } else {
                        "a column definition list is only allowed for functions returning \"record\""
                    },
                ));
            }
            ResolvedType::Array(elem) => type_from_resolved(elem)?,
            ResolvedType::Null => return Err(indeterminate_poly()),
            _ => return Err(no_func_overload("unnest")),
        };
        let mut table = self.srf_table("unnest", alias, elem_ty);
        // The column carries the array's collation as an implicit one, like a derived-table column
        // (spec/design/collation.md §1 "A text[] carries its elements' collation").
        if t.collatable() {
            let d = derive_collation(arg_scope, &args[0])?;
            set_synthetic_collation(&mut table.columns[0], &d);
        }
        Ok((table, vec![rarg], SrfKind::Unnest))
    }

    /// The relation of `unnest(record[]) AS u(c type, …)` (composite.md §13): one column per declared
    /// entry, typed as declared. The anonymous record's field list is static, so the declared shape is
    /// checked against it here, at plan time: a different field count, or a field whose type differs
    /// from its column's, is `42804` (PostgreSQL's "function return row and query-specified return row
    /// do not match", which it raises at the first non-NULL element). Integer widths are
    /// interchangeable — jed's unconstrained integer literal is `i64` where PostgreSQL's is `int4` — and
    /// a value outside a narrower declared integer type is `22003` at execution. A duplicate column
    /// name is `42701`; a type modifier is accepted and not enforced (PostgreSQL's binary-coercible
    /// match neither checks nor applies it).
    pub(crate) fn resolve_unnest_record(
        &self,
        rec: &CompositeRType,
        defs: &[TypeFieldDef],
        alias: Option<&str>,
    ) -> Result<Box<Table>> {
        check_coldef_names(defs)?;
        let mut columns = Vec::with_capacity(defs.len());
        for d in defs {
            columns.push(self.resolve_record_column(d)?);
        }
        let mismatch = "function return row and query-specified return row do not match";
        if rec.fields.len() != columns.len() {
            return Err(
                EngineError::new(SqlState::DatatypeMismatch, mismatch).with_detail(Some(format!(
                    "Returned row contains {} attribute{}, but query expects {}.",
                    rec.fields.len(),
                    if rec.fields.len() == 1 { "" } else { "s" },
                    columns.len()
                ))),
            );
        }
        for (i, ((_, fty), col)) in rec.fields.iter().zip(&columns).enumerate() {
            if !record_field_fits(&type_from_resolved(fty)?, &col.ty) {
                return Err(
                    EngineError::new(SqlState::DatatypeMismatch, mismatch).with_detail(Some(
                        format!(
                            "Returned type {} at ordinal position {}, but query expects {}.",
                            fty.type_name(),
                            i + 1,
                            resolved_type_of_col(&col.ty, self).type_name()
                        ),
                    )),
                );
            }
        }
        Ok(Box::new(Table {
            name: alias.unwrap_or("unnest").to_string(),
            columns,
            pk: Vec::new(),
            checks: Vec::new(),
            indexes: Vec::new(),
            foreign_keys: Vec::new(),
            exclusions: Vec::new(),
            on_commit: crate::catalog::OnCommit::PreserveRows,
            scalar_func: false,
        }))
    }

    /// The type of one column-definition-list entry of `unnest(record[])`: a scalar (its type
    /// modifier dropped), a range, a named composite, or an array of a scalar or composite. An unknown
    /// name is `42704`.
    pub(crate) fn resolve_coldef_type(&self, d: &TypeFieldDef) -> Result<Type> {
        let undefined = |n: &str| {
            EngineError::new(
                SqlState::UndefinedObject,
                format!("type does not exist: {n}"),
            )
        };
        let named = |n: &str| -> Result<Type> {
            if Type::builtin_named(n).is_some() {
                let (t, _) = resolve_builtin_decl(n, &None)?;
                return Ok(t);
            }
            if let Some(rdesc) = crate::range::range_by_name(n) {
                return Ok(Type::Range(Box::new(
                    crate::range::RangeElem::of(rdesc).ty().clone(),
                )));
            }
            match self.read_snap().user_type(n) {
                Some(ut) => Ok(ut),
                None => Err(undefined(n)),
            }
        };
        match d.type_name.strip_suffix("[]") {
            Some(base) => Ok(Type::Array(Box::new(named(base)?))),
            None => {
                if Type::builtin_named(&d.type_name).is_some() {
                    // Validate the modifier as a column's would be, then drop it.
                    resolve_builtin_decl(&d.type_name, &d.type_mod)?;
                }
                named(&d.type_name)
            }
        }
    }

    /// Generate the rows of `unnest(record[]) AS u(c type, …)` (composite.md §13): one row per array
    /// element, its fields spread over the declared columns; a NULL element is a row of NULLs (as in
    /// PostgreSQL); a NULL array yields no rows. A field value outside a narrower declared integer
    /// type is `22003`. Each row charges one `generated_row`, like `unnest`.
    pub(crate) fn unnest_record_rows(
        &self,
        srf: &SrfPlan,
        env: &EvalEnv,
        meter: &mut Meter,
        mask: &[bool],
    ) -> Result<Vec<Row>> {
        let arr = match srf.args[0].eval(&[], env, meter)? {
            Value::Null => return Ok(Vec::new()),
            Value::Array(a) => a,
            _ => unreachable!("the resolver restricts unnest's argument to an array"),
        };
        let width = srf.record_cols.len();
        let mut out: Vec<Row> = Vec::with_capacity(arr.elements.len());
        for e in arr.elements {
            meter.checkpoint()?;
            meter.charge(COSTS.generated_row);
            let row = match e {
                Value::Composite(fields) => fields
                    .into_iter()
                    .zip(&srf.record_cols)
                    .map(|(v, col)| {
                        check_record_field_value(&v, &col.ty)?;
                        self.assign_record_column(col, v, env, meter)
                    })
                    .collect::<Result<Row>>()?,
                _ => vec![Value::Null; width],
            };
            meter.admit_row_masked(&row, mask)?;
            out.push(row);
        }
        Ok(out)
    }

    /// Generate the rows of a `generate_series(start, stop[, step])` FROM-clause source
    /// (spec/design/functions.md §10), as a `Vec` of one-column rows. The args evaluate ONCE
    /// against the outer environment with an empty local row (non-LATERAL — they reference only
    /// params/outer). PostgreSQL semantics: any NULL arg → zero rows; a step of zero → `22023`;
    /// `start > stop` with a positive step (or the reverse) → zero rows; an i64 overflow while
    /// stepping STOPS the series cleanly (no trap). Each generated element charges one
    /// `generated_row` AT THE SOURCE, guarded so a `max_cost` ceiling aborts a runaway series
    /// (54P01) mid-generation before the whole thing materializes (CLAUDE.md §13).
    /// Generate the rows of the `jed_tables` catalog relation (introspection.md §5): one row per
    /// USER table of the scope's pinned catalog snapshot — the canonical (CREATE TABLE-spelled)
    /// name — in ascending name byte order (deterministic, no map-iteration leak; the
    /// multiset is the contract, order without ORDER BY stays unspecified — CLAUDE.md §8). Derived
    /// entirely from the resident catalog: zero `page_read` / `storage_row_read`; each produced row
    /// charges one `generated_row` AT THE SOURCE, guarded so a max_cost ceiling aborts
    /// deterministically (§13).
    pub(crate) fn jed_tables_rows(&self, srf: &SrfPlan, meter: &mut Meter) -> Result<Vec<Row>> {
        let Some(snap) = self.snap_for_scope(&srf.introspect_scope) else {
            // The attachment was valid at plan time but is gone at exec (a detached-then-reused plan).
            return Err(EngineError::new(
                SqlState::UndefinedTable,
                format!("database \"{}\" is not attached", srf.introspect_scope),
            ));
        };
        let mut out: Vec<Row> = Vec::new();
        for t in snap.tables_sorted() {
            // A materialized view is listed by jed_matviews, not here (introspection.md §5.5).
            if snap.matview(&t.name).is_some() {
                continue;
            }
            meter.checkpoint()?;
            meter.charge(COSTS.generated_row);
            out.push(vec![Value::Text(t.name.clone())]);
        }
        Ok(out)
    }

    /// Generate the rows of the `jed_columns` catalog relation (introspection.md §5): one row per
    /// column of every user table of the scope's snapshot, in (table name, ordinal)
    /// order. `ordinal` is 1-based CREATE TABLE order; `type` is the canonical type text
    /// (`catalog_type_text`); `not_null` covers a declared NOT NULL and PRIMARY KEY membership;
    /// `pk_ordinal` is the 1-based position in the PRIMARY KEY in KEY order (which may differ from
    /// declaration order — constraints.md §3), NULL for a non-member; `column_default` is the
    /// canonical DEFAULT text (`Column::default_text`); `identity_generation` is `ALWAYS` / `BY DEFAULT`
    /// for an identity column, else NULL; `generation_expression` is a generated column's
    /// canonical expression text, else NULL, and `generation_kind` its `STORED` / `VIRTUAL`. The main database's views follow, in
    /// (view name, ordinal) order (introspection.md §5): a view column's `type` is the type its
    /// planned body produces, and it is nullable, keyless, and has no default. Cost mirrors
    /// jed_tables_rows.
    pub(crate) fn jed_columns_rows(&self, srf: &SrfPlan, meter: &mut Meter) -> Result<Vec<Row>> {
        let Some(snap) = self.snap_for_scope(&srf.introspect_scope) else {
            return Err(EngineError::new(
                SqlState::UndefinedTable,
                format!("database \"{}\" is not attached", srf.introspect_scope),
            ));
        };
        let mut out: Vec<Row> = Vec::new();
        for t in snap.tables_sorted() {
            for (i, c) in t.columns.iter().enumerate() {
                meter.checkpoint()?;
                meter.charge(COSTS.generated_row);
                let pk_ordinal = match t.pk.iter().position(|&ord| ord == i) {
                    Some(k) => Value::Int(k as i64 + 1),
                    None => Value::Null,
                };
                out.push(vec![
                    Value::Text(t.name.clone()),
                    Value::Text(c.name.clone()),
                    Value::Int(i as i64 + 1),
                    Value::Text(c.type_text()),
                    Value::Bool(c.not_null || c.primary_key),
                    pk_ordinal,
                    c.default_text().map_or(Value::Null, Value::Text),
                    match c.identity {
                        Some(IdentityKind::Always) => Value::Text("ALWAYS".to_string()),
                        Some(IdentityKind::ByDefault) => Value::Text("BY DEFAULT".to_string()),
                        None => Value::Null,
                    },
                    c.generated
                        .as_ref()
                        .map_or(Value::Null, |g| Value::Text(g.expr_text.clone())),
                    match (&c.generated, c.generated_virtual) {
                        (Some(_), true) => Value::Text("VIRTUAL".to_string()),
                        (Some(_), false) => Value::Text("STORED".to_string()),
                        (None, _) => Value::Null,
                    },
                ]);
            }
        }
        // Views live in the main database and the session's temporary domain; an attached
        // database's views are not readable (views.md §10), so their columns are not listed.
        if matches!(srf.introspect_scope.as_str(), "main" | "temp") {
            // A materialized view's columns are its table half's, listed above.
            for v in snap.views_sorted().into_iter().filter(|v| !v.materialized) {
                let types = self.view_column_types(v)?;
                for (i, (name, ty)) in v.columns.iter().zip(types).enumerate() {
                    let default = v.defaults.get(i).cloned().flatten();
                    meter.checkpoint()?;
                    meter.charge(COSTS.generated_row);
                    out.push(vec![
                        Value::Text(v.name.clone()),
                        Value::Text(name.clone()),
                        Value::Int(i as i64 + 1),
                        Value::Text(ty),
                        Value::Bool(false),
                        Value::Null,
                        default.map_or(Value::Null, |d| Value::Text(d.expr_text)),
                        Value::Null,
                        Value::Null,
                        Value::Null,
                    ]);
                }
            }
        }
        Ok(out)
    }

    /// Generate the rows of the `jed_indexes` catalog relation (introspection.md §5.1): one row per
    /// secondary index of every user table of the scope's snapshot, in (table name, then
    /// the catalog's ascending index-name order) order. `columns` is the `text[]` of indexed column
    /// names in index-key order (duplicates included); `is_unique` the catalog flag; `method` the
    /// access-method name (`btree` / `gin` / `gist`). Cost mirrors jed_tables_rows (one
    /// `generated_row` per row at the source, guarded; zero page_read / storage_row_read).
    pub(crate) fn jed_indexes_rows(&self, srf: &SrfPlan, meter: &mut Meter) -> Result<Vec<Row>> {
        let Some(snap) = self.snap_for_scope(&srf.introspect_scope) else {
            return Err(EngineError::new(
                SqlState::UndefinedTable,
                format!("database \"{}\" is not attached", srf.introspect_scope),
            ));
        };
        let mut out: Vec<Row> = Vec::new();
        for t in snap.tables_sorted() {
            for idx in &t.indexes {
                meter.checkpoint()?;
                meter.charge(COSTS.generated_row);
                // A column key shows its column name; an expression key its canonical text
                // (introspection.md §5.1) — the same `columns text[]` cell.
                let cols: Vec<Value> = idx
                    .keys
                    .iter()
                    .map(|k| match k {
                        IndexKey::Column(ord) => Value::Text(t.columns[*ord].name.clone()),
                        IndexKey::Expr(e) => Value::Text(e.expr_text.clone()),
                    })
                    .collect();
                out.push(vec![
                    Value::Text(idx.name.clone()),
                    Value::Text(t.name.clone()),
                    Value::Array(ArrayVal::one_dim(cols)),
                    Value::Bool(idx.unique),
                    Value::Text(index_method_name(idx.kind).to_string()),
                    // A partial index's predicate canonical text; NULL for a non-partial index
                    // (indexes.md §9).
                    match &idx.predicate {
                        Some(p) => Value::Text(p.expr_text.clone()),
                        None => Value::Null,
                    },
                    // Each key element's order flags (indexes.md §11), parallel to `columns`.
                    Value::Array(ArrayVal::one_dim(
                        (0..idx.keys.len())
                            .map(|i| Value::Bool(idx.key_order(i).desc))
                            .collect(),
                    )),
                    Value::Array(ArrayVal::one_dim(
                        (0..idx.keys.len())
                            .map(|i| Value::Bool(idx.key_order(i).nulls_first))
                            .collect(),
                    )),
                ]);
            }
        }
        Ok(out)
    }

    /// Generate the rows of the `jed_views` catalog relation (introspection.md §5.4): one row per
    /// view of the scope's snapshot, in ascending name byte order — the stored definition text and
    /// the output column names. Cost mirrors jed_tables_rows.
    pub(crate) fn jed_views_rows(&self, srf: &SrfPlan, meter: &mut Meter) -> Result<Vec<Row>> {
        let Some(snap) = self.snap_for_scope(&srf.introspect_scope) else {
            return Err(EngineError::new(
                SqlState::UndefinedTable,
                format!("database \"{}\" is not attached", srf.introspect_scope),
            ));
        };
        let mut out: Vec<Row> = Vec::new();
        for v in snap.views_sorted().into_iter().filter(|v| !v.materialized) {
            meter.checkpoint()?;
            meter.charge(COSTS.generated_row);
            let cols: Vec<Value> = v.columns.iter().map(|c| Value::Text(c.clone())).collect();
            out.push(vec![
                Value::Text(v.name.clone()),
                Value::Text(v.definition.clone()),
                Value::Array(ArrayVal::one_dim(cols)),
                Value::Text(
                    match v.check_option {
                        None => "NONE",
                        Some(CheckOption::Local) => "LOCAL",
                        Some(CheckOption::Cascaded) => "CASCADED",
                    }
                    .to_string(),
                ),
                Value::Bool(v.security_barrier),
                Value::Bool(v.security_invoker),
            ]);
        }
        Ok(out)
    }

    /// Generate the rows of the `jed_matviews` catalog relation (introspection.md §5.5): one row
    /// per materialized view of the scope's snapshot, in ascending name byte order — the stored
    /// definition, the column names, and whether it is populated. Cost mirrors jed_tables_rows.
    pub(crate) fn jed_matviews_rows(&self, srf: &SrfPlan, meter: &mut Meter) -> Result<Vec<Row>> {
        let Some(snap) = self.snap_for_scope(&srf.introspect_scope) else {
            return Err(EngineError::new(
                SqlState::UndefinedTable,
                format!("database \"{}\" is not attached", srf.introspect_scope),
            ));
        };
        let mut out: Vec<Row> = Vec::new();
        for v in snap.views_sorted().into_iter().filter(|v| v.materialized) {
            meter.checkpoint()?;
            meter.charge(COSTS.generated_row);
            let cols: Vec<Value> = v.columns.iter().map(|c| Value::Text(c.clone())).collect();
            out.push(vec![
                Value::Text(v.name.clone()),
                Value::Text(v.definition.clone()),
                Value::Array(ArrayVal::one_dim(cols)),
                Value::Bool(v.populated),
            ]);
        }
        Ok(out)
    }

    /// Generate the rows of the `jed_sequences` catalog relation (introspection.md §5.3): one row per
    /// sequence of the scope's snapshot, in ascending name byte order. The definition fields
    /// render as stored; `last_value` is NULL until the sequence has been read (`!is_called` — PG's
    /// `pg_sequences` rule); `owned_by_table` / `owned_by_column` render the OWNED BY link of a
    /// serial / IDENTITY column (the owning table's canonical name, the column's current name), NULL
    /// for a standalone sequence. Cost mirrors jed_tables_rows.
    pub(crate) fn jed_sequences_rows(&self, srf: &SrfPlan, meter: &mut Meter) -> Result<Vec<Row>> {
        let Some(snap) = self.snap_for_scope(&srf.introspect_scope) else {
            return Err(EngineError::new(
                SqlState::UndefinedTable,
                format!("database \"{}\" is not attached", srf.introspect_scope),
            ));
        };
        let mut out: Vec<Row> = Vec::new();
        for seq in snap.sequences_sorted() {
            meter.checkpoint()?;
            meter.charge(COSTS.generated_row);
            let last_value = if seq.is_called {
                Value::Int(seq.last_value)
            } else {
                Value::Null
            };
            // The owner always exists: DROP TABLE auto-drops its owned sequences (sequences.md §12).
            let (owner_table, owner_column) = match &seq.owned_by {
                Some(owner) => match snap.table(&owner.table) {
                    Some(t) => (
                        Value::Text(t.name.clone()),
                        t.columns
                            .get(owner.column as usize)
                            .map_or(Value::Null, |c| Value::Text(c.name.clone())),
                    ),
                    None => (Value::Text(owner.table.clone()), Value::Null),
                },
                None => (Value::Null, Value::Null),
            };
            out.push(vec![
                Value::Text(seq.name.clone()),
                Value::Int(seq.start),
                Value::Int(seq.min_value),
                Value::Int(seq.max_value),
                Value::Int(seq.increment),
                Value::Bool(seq.cycle),
                Value::Int(seq.cache),
                last_value,
                owner_table,
                owner_column,
            ]);
        }
        Ok(out)
    }

    /// Generate the rows of the `jed_types` catalog relation (introspection.md §5.3): one row per
    /// user-defined type of the scope's snapshot, in ascending name byte order across kinds.
    pub(crate) fn jed_types_rows(&self, srf: &SrfPlan, meter: &mut Meter) -> Result<Vec<Row>> {
        let Some(snap) = self.snap_for_scope(&srf.introspect_scope) else {
            return Err(EngineError::new(
                SqlState::UndefinedTable,
                format!("database \"{}\" is not attached", srf.introspect_scope),
            ));
        };
        let mut types: Vec<_> = snap
            .types
            .keys()
            .map(|n| (n, "composite"))
            .chain(snap.domains.keys().map(|n| (n, "domain")))
            .chain(snap.enums.keys().map(|n| (n, "enum")))
            .collect();
        types.sort_unstable();
        let mut out = Vec::with_capacity(types.len());
        for (name, kind) in types {
            meter.checkpoint()?;
            meter.charge(COSTS.generated_row);
            out.push(vec![
                Value::Text(name.clone()),
                Value::Text(kind.to_string()),
            ]);
        }
        Ok(out)
    }

    /// Generate the rows of the `jed_type_fields` catalog relation (introspection.md §5.3): one row
    /// per field of every user-defined type of the scope's snapshot, in (type name,
    /// ordinal) order — jed_columns' shape, with the same canonical type text. Cost mirrors
    /// jed_tables_rows.
    pub(crate) fn jed_type_fields_rows(
        &self,
        srf: &SrfPlan,
        meter: &mut Meter,
    ) -> Result<Vec<Row>> {
        let Some(snap) = self.snap_for_scope(&srf.introspect_scope) else {
            return Err(EngineError::new(
                SqlState::UndefinedTable,
                format!("database \"{}\" is not attached", srf.introspect_scope),
            ));
        };
        let mut out: Vec<Row> = Vec::new();
        for ty in snap.composite_types_sorted() {
            for (i, f) in ty.fields.iter().enumerate() {
                meter.checkpoint()?;
                meter.charge(COSTS.generated_row);
                out.push(vec![
                    Value::Text(ty.name.clone()),
                    Value::Text(f.name.clone()),
                    Value::Int(i as i64 + 1),
                    Value::Text(match &f.domain {
                        Some(d) => d.type_text(),
                        None => {
                            catalog_type_text(&f.ty, f.decimal.as_ref(), f.varchar_len, f.temporal)
                        }
                    }),
                    Value::Bool(f.not_null),
                ]);
            }
        }
        Ok(out)
    }

    pub(crate) fn jed_statistics_rows(&self, srf: &SrfPlan, meter: &mut Meter) -> Result<Vec<Row>> {
        let Some(snap) = self.snap_for_scope(&srf.introspect_scope) else {
            return Err(EngineError::new(
                SqlState::UndefinedTable,
                format!("database \"{}\" is not attached", srf.introspect_scope),
            ));
        };
        let mut out = Vec::new();
        for (table_key, column, statistics) in snap.statistics_sorted() {
            let Some(table) = snap.table(table_key) else {
                continue;
            };
            let Some(declared) = table.columns.get(column) else {
                continue;
            };
            meter.checkpoint()?;
            meter.charge(COSTS.generated_row);
            let nonnull = statistics.analyzed_rows - statistics.null_count;
            let average_width = if nonnull == 0 {
                Value::Null
            } else {
                let quotient = statistics.width_sum / nonnull;
                let remainder = statistics.width_sum % nonnull;
                Value::Int(quotient + i64::from(remainder != 0))
            };
            out.push(vec![
                Value::Text(table.name.clone()),
                Value::Text(declared.name.clone()),
                Value::Int(statistics.analyzed_rows),
                Value::Bool(statistics.stale),
                Value::Int(statistics.null_count),
                statistics.distinct_count.map_or(Value::Null, Value::Int),
                Value::Int(statistics.sample_rows as i64),
                average_width,
                Value::Int(statistics.mcv.len() as i64),
                Value::Int(statistics.histogram.len() as i64),
                statistics
                    .terms
                    .as_ref()
                    .map_or(Value::Null, |terms| Value::Int(terms.entries.len() as i64)),
            ]);
        }
        Ok(out)
    }

    /// Generate the rows of the `jed_constraints` catalog relation (introspection.md §5.1): one row
    /// per CHECK / UNIQUE / FK / EXCLUDE constraint of every user table of the scope's snapshot, in
    /// (table name, then a fixed KIND order — check, unique, foreign_key, exclude — each
    /// already held in ascending name byte order). PRIMARY KEY / NOT NULL are deliberately
    /// absent (they own no named object and are described by jed_columns). A `UNIQUE` constraint IS
    /// its backing unique b-tree index (constraints.md §5), so `type = 'unique'` lists every unique
    /// index; `expression` is the persisted canonical CHECK text (constraints.md §4.5). Cost mirrors
    /// jed_tables_rows.
    pub(crate) fn jed_constraints_rows(
        &self,
        srf: &SrfPlan,
        meter: &mut Meter,
    ) -> Result<Vec<Row>> {
        let Some(snap) = self.snap_for_scope(&srf.introspect_scope) else {
            return Err(EngineError::new(
                SqlState::UndefinedTable,
                format!("database \"{}\" is not attached", srf.introspect_scope),
            ));
        };
        let text_arr = |names: Vec<String>| {
            Value::Array(ArrayVal::one_dim(
                names.into_iter().map(Value::Text).collect(),
            ))
        };
        let mut out: Vec<Row> = Vec::new();
        for t in snap.tables_sorted() {
            // CHECK: name / table / 'check' / NULL columns / expression text / NULL ref_*.
            for ck in &t.checks {
                meter.checkpoint()?;
                meter.charge(COSTS.generated_row);
                out.push(vec![
                    Value::Text(ck.name.clone()),
                    Value::Text(t.name.clone()),
                    Value::Text("check".to_string()),
                    Value::Null,
                    Value::Text(ck.expr_text.clone()),
                    Value::Null,
                    Value::Null,
                    Value::Null,
                    Value::Null,
                ]);
            }
            // UNIQUE: every unique b-tree index that backs a UNIQUE constraint (a bare CREATE
            // UNIQUE INDEX is an index, not a constraint).
            for idx in t.indexes.iter().filter(|i| i.is_unique_constraint()) {
                meter.checkpoint()?;
                meter.charge(COSTS.generated_row);
                let cols: Vec<String> = idx
                    .keys
                    .iter()
                    .map(|k| match k {
                        IndexKey::Column(ord) => t.columns[*ord].name.clone(),
                        IndexKey::Expr(e) => e.expr_text.clone(),
                    })
                    .collect();
                out.push(vec![
                    Value::Text(idx.name.clone()),
                    Value::Text(t.name.clone()),
                    Value::Text("unique".to_string()),
                    text_arr(cols),
                    Value::Null,
                    Value::Null,
                    Value::Null,
                    Value::Null,
                    Value::Null,
                ]);
            }
            // FOREIGN KEY: local columns / referenced (parent) table + columns (rendered from the
            // parent's canonical names — the parent always exists, it cannot be dropped while
            // referenced, constraints.md §6.10).
            for fk in &t.foreign_keys {
                meter.checkpoint()?;
                meter.charge(COSTS.generated_row);
                let local: Vec<String> = fk
                    .columns
                    .iter()
                    .map(|&ord| t.columns[ord].name.clone())
                    .collect();
                let parent = snap.table(&fk.ref_table);
                let ref_table = parent
                    .map(|p| p.name.clone())
                    .unwrap_or_else(|| fk.ref_table.clone());
                let ref_cols: Vec<String> = fk
                    .ref_columns
                    .iter()
                    .map(|&ord| {
                        parent
                            .and_then(|p| p.columns.get(ord))
                            .map(|c| c.name.clone())
                            .unwrap_or_default()
                    })
                    .collect();
                out.push(vec![
                    Value::Text(fk.name.clone()),
                    Value::Text(t.name.clone()),
                    Value::Text("foreign_key".to_string()),
                    text_arr(local),
                    Value::Null,
                    Value::Text(ref_table),
                    text_arr(ref_cols),
                    Value::Null,
                    // The match type (constraints.md §6.3): `full` or the default `simple`.
                    Value::Text(if fk.match_full { "full" } else { "simple" }.to_string()),
                ]);
            }
            // EXCLUDE: the excluded columns and their WITH operators, both in element order.
            for exc in &t.exclusions {
                meter.checkpoint()?;
                meter.charge(COSTS.generated_row);
                let cols: Vec<String> = exc
                    .elements
                    .iter()
                    .map(|el| t.columns[el.column].name.clone())
                    .collect();
                let ops: Vec<String> = exc
                    .elements
                    .iter()
                    // The `WITH` operator as written (introspection.md §5.1).
                    .map(|el| el.symbol().to_string())
                    .collect();
                out.push(vec![
                    Value::Text(exc.name.clone()),
                    Value::Text(t.name.clone()),
                    Value::Text("exclude".to_string()),
                    text_arr(cols),
                    // A partial exclusion's WHERE predicate text (gist.md §7.1); NULL otherwise.
                    t.indexes
                        .iter()
                        .find(|i| i.name == exc.index)
                        .and_then(|i| i.predicate.as_ref())
                        .map_or(Value::Null, |p| Value::Text(p.expr_text.clone())),
                    Value::Null,
                    Value::Null,
                    text_arr(ops),
                    Value::Null,
                ]);
            }
        }
        Ok(out)
    }

    pub(crate) fn generate_series_rows(
        &self,
        srf: &SrfPlan,
        env: &EvalEnv,
        meter: &mut Meter,
        mask: &[bool],
    ) -> Result<Vec<Row>> {
        let mut vals = Vec::with_capacity(3);
        for e in &srf.args {
            vals.push(e.eval(&[], env, meter)?);
        }
        // Any NULL argument yields zero rows (PG).
        if vals.iter().any(|v| matches!(v, Value::Null)) {
            return Ok(Vec::new());
        }
        // A decimal argument means the numeric overload (the resolver typed the column decimal).
        if vals.iter().any(|v| matches!(v, Value::Decimal(_))) {
            return Self::generate_numeric_series(&vals, meter, mask);
        }
        let int = |v: &Value| match v {
            Value::Int(n) => *n,
            _ => unreachable!("the resolver restricts generate_series args to integers/decimals"),
        };
        let (start, stop) = (int(&vals[0]), int(&vals[1]));
        let step = vals.get(2).map_or(1, int);
        if step == 0 {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                "step size cannot be equal to zero",
            ));
        }
        let mut out: Vec<Row> = Vec::new();
        let mut cur = start;
        loop {
            let in_range = if step > 0 { cur <= stop } else { cur >= stop };
            if !in_range {
                break;
            }
            meter.checkpoint()?;
            meter.charge(COSTS.generated_row);
            let row = vec![Value::Int(cur)];
            meter.admit_row_masked(&row, mask)?; // a materialized relation row (memory.md §5.1)
            out.push(row);
            // i64 overflow while stepping ends the series cleanly, matching PostgreSQL.
            match cur.checked_add(step) {
                Some(next) => cur = next,
                None => break,
            }
        }
        Ok(out)
    }

    /// Generate the rows of `generate_series` over timestamp or timestamptz (functions.md §10). A NULL
    /// argument yields no rows. Each element after the first is the previous plus the step by the
    /// operator `timestamp[tz] + interval` — a timestamptz on the calendar of the session zone, or of
    /// the zone argument — so its `22008` past the type's range ends the statement, and a timestamptz
    /// step charges the operator's `timezone` units. The step's sign, by interval comparison, is the
    /// direction; a zero step or an unknown zone is `22023`. Each element charges one `generated_row`,
    /// guarded, so a series that never passes `stop` (an infinite start, a step of no effect) ends at
    /// the cost ceiling.
    pub(crate) fn generate_timestamp_series_rows(
        &self,
        srf: &SrfPlan,
        env: &EvalEnv,
        meter: &mut Meter,
        mask: &[bool],
    ) -> Result<Vec<Row>> {
        let mut vals = Vec::with_capacity(srf.args.len());
        for e in &srf.args {
            vals.push(e.eval(&[], env, meter)?);
        }
        if vals.iter().any(|v| matches!(v, Value::Null)) {
            return Ok(Vec::new());
        }
        let (start, stop, step, zoned) = match (&vals[0], &vals[1], &vals[2]) {
            (Value::Timestamp(a), Value::Timestamp(b), Value::Interval(iv)) => (*a, *b, *iv, false),
            (Value::Timestamptz(a), Value::Timestamptz(b), Value::Interval(iv)) => {
                (*a, *b, *iv, true)
            }
            _ => unreachable!("the resolver restricts a timestamp series to timestamps"),
        };
        let zone = match vals.get(3) {
            None => env.exec.session.time_zone.clone(),
            Some(Value::Text(name)) => {
                env.exec.session.env.resolve_zone(name).ok_or_else(|| {
                    EngineError::new(
                        SqlState::InvalidParameterValue,
                        format!("time zone \"{name}\" not recognized"),
                    )
                })?
            }
            Some(_) => unreachable!("the resolver requires a text zone"),
        };
        let span = step.span();
        if span == 0 {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                "step size cannot equal zero",
            ));
        }
        let mut out: Vec<Row> = Vec::new();
        let mut cur = start;
        while if span > 0 { cur <= stop } else { cur >= stop } {
            meter.checkpoint()?;
            meter.charge(COSTS.generated_row);
            let row = vec![if zoned {
                Value::Timestamptz(cur)
            } else {
                Value::Timestamp(cur)
            }];
            meter.admit_row_masked(&row, mask)?; // a materialized relation row (memory.md §5.1)
            out.push(row);
            cur = if zoned {
                let n = crate::interval::ts_shift_zone_consults(cur, &step);
                if n != 0 {
                    meter.charge(n * COSTS.timezone);
                    meter.guard()?;
                }
                crate::interval::ts_shift_zoned(cur, &step, false, &zone)?
            } else {
                crate::interval::ts_shift(cur, &step, false)?
            };
        }
        Ok(out)
    }

    /// The numeric overload of `generate_series` (spec/design/functions.md §10): every argument
    /// promotes to decimal (the evaluated values are non-NULL). The first element is `start` at its
    /// own scale; each later one is the previous plus `step` (decimal add, scale `max(s1, s2)`), so
    /// `generate_series(3, 1, -0.75)` yields `3, 2.25, 1.50` as in PostgreSQL. A zero step is
    /// `22023`. Each element charges one `generated_row`; the bound compare and the step add each
    /// charge `decimal_work × (W − 1)` (cost.md §3), so a series of huge decimals stays bounded. An
    /// add over the decimal cap ends the series cleanly: the value would already lie past `stop`.
    fn generate_numeric_series(
        vals: &[Value],
        meter: &mut Meter,
        mask: &[bool],
    ) -> Result<Vec<Row>> {
        let dec = |v: &Value| match v {
            Value::Decimal(d) => d.clone(),
            Value::Int(n) => Decimal::from_i64(*n),
            _ => unreachable!("generate_series args are integers or decimals"),
        };
        let (start, stop) = (dec(&vals[0]), dec(&vals[1]));
        let step = vals.get(2).map_or_else(|| Decimal::from_i64(1), dec);
        if step.is_zero() {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                "step size cannot equal zero",
            ));
        }
        let up = !step.is_negative();
        let mut out: Vec<Row> = Vec::new();
        let mut cur = start;
        loop {
            meter.charge(COSTS.decimal_work * ((decimal::work_linear(&cur, &stop) - 1) as i64));
            meter.checkpoint()?;
            let ord = cur.cmp_value(&stop);
            let in_range = if up { ord.is_le() } else { ord.is_ge() };
            if !in_range {
                break;
            }
            meter.charge(COSTS.generated_row);
            let row = vec![Value::Decimal(cur.clone())];
            meter.admit_row_masked(&row, mask)?; // a materialized relation row (memory.md §5.1)
            out.push(row);
            meter.charge(COSTS.decimal_work * ((decimal::work_linear(&cur, &step) - 1) as i64));
            match cur.add(&step) {
                Ok(next) => cur = next,
                Err(_) => break,
            }
        }
        Ok(out)
    }

    /// Generate the rows of an `unnest(anyarray)` FROM-clause source (spec/design/array-functions.md
    /// §9), as a `Vec` of one-column rows. The single array argument evaluates ONCE against the
    /// outer environment with an empty local row (non-LATERAL). PostgreSQL semantics: a **NULL
    /// array** yields zero rows; the **empty array** `{}` yields zero rows; otherwise one row per
    /// element in **flattened row-major order** (a multidimensional array flattens; a NULL element
    /// is produced as a NULL row). Each produced element charges one `generated_row` AT THE SOURCE,
    /// guarded so a `max_cost` ceiling aborts a runaway unnest (54P01) mid-generation, exactly like
    /// `generate_series` (CLAUDE.md §13).
    /// Generate the rows of a json/jsonb single-column SRF (B2, json-sql-functions.md §3). A NULL
    /// argument yields zero rows (`empty_on_null`). `array_elements[_text]` over a non-array, or
    /// `object_keys` over a non-object, is `22023`. Each produced row charges one `generated_row`.
    pub(crate) fn json_srf_rows(
        &self,
        srf: &SrfPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Vec<Row>> {
        let arg = srf.args[0].eval(&[], env, meter)?;
        // json[b]_populate_record(set) (R2) carries its base row as the second arg: a NULL base is
        // an all-NULL row of the composite's shape. The `_to_record` forms have no base (None).
        let base: Option<Row> = match srf.kind {
            SrfKind::JsonRecord { .. } if srf.args.len() == 2 => {
                match srf.args[1].eval(&[], env, meter)? {
                    Value::Composite(fields) => Some(fields),
                    _ => None,
                }
            }
            _ => None,
        };
        if matches!(arg, Value::Null) {
            // A NULL document: populate_record returns the base row unchanged (PostgreSQL returns
            // the record argument as is — one row, all NULL for a NULL base); every other form
            // yields no rows.
            if matches!(srf.kind, SrfKind::JsonRecord { set: false, .. }) && srf.args.len() == 2 {
                meter.checkpoint()?;
                meter.charge(COSTS.generated_row);
                return Ok(vec![
                    base.unwrap_or_else(|| vec![Value::Null; srf.record_cols.len()]),
                ]);
            }
            return Ok(Vec::new());
        }
        // The json array_elements / each variants walk the verbatim text (json.md §4) instead of
        // a parsed node tree, returning each element / member value as its exact sub-text.
        if matches!(
            srf.kind,
            SrfKind::JsonArrayElements
                | SrfKind::JsonArrayElementsText
                | SrfKind::JsonEach
                | SrfKind::JsonEachText
        ) {
            let Value::Json(text) = &arg else {
                unreachable!("resolver restricts a json SRF argument to json");
            };
            return json_verbatim_srf_rows(srf.kind, text, meter);
        }
        // A `json` argument is de-escaped (PG lexes it with `need_escapes`), but PG raises a root
        // container's kind error at its opening bracket, before lexing inside it (json.md §4.2).
        let node = match (&arg, srf.kind) {
            (
                Value::Json(text),
                SrfKind::JsonObjectKeys | SrfKind::JsonRecord { set: false, .. },
            ) => json::parse_preserving_unless_root(text, b'[')?,
            (Value::Json(text), SrfKind::JsonRecord { set: true, .. }) => {
                if text
                    .trim_start_matches(json::is_json_ws_char)
                    .starts_with('[')
                {
                    return json_recordset_rows_verbatim(srf, text, base.as_ref(), env, meter);
                }
                json::parse_preserving_unless_root(text, b'{')?
            }
            _ => json_arg_node(&arg)?,
        };
        let mut out: Vec<Row> = Vec::new();
        match srf.kind {
            SrfKind::JsonbArrayElements | SrfKind::JsonbArrayElementsText => {
                let elems = match &node {
                    JsonNode::Array(e) => e,
                    _ => {
                        return Err(EngineError::new(
                            SqlState::InvalidParameterValue,
                            "cannot extract elements from a scalar",
                        ));
                    }
                };
                for e in elems {
                    meter.checkpoint()?;
                    meter.charge(COSTS.generated_row);
                    let v = if matches!(srf.kind, SrfKind::JsonbArrayElementsText) {
                        let v = json::node_to_text(e).map_or(Value::Null, Value::Text);
                        // A container element's render is a growth kernel (cost.md §8.1, S5).
                        if json::is_container(e) && !rexpr_is_constant(&srf.args[0]) {
                            charge_output(meter, &v)?;
                        }
                        v
                    } else {
                        Value::Jsonb(e.clone())
                    };
                    out.push(vec![v]);
                }
            }
            SrfKind::JsonbObjectKeys | SrfKind::JsonObjectKeys => {
                let members = match &node {
                    JsonNode::Object(m) => m,
                    _ => {
                        return Err(EngineError::new(
                            SqlState::InvalidParameterValue,
                            "cannot call jsonb_object_keys on a non-object",
                        ));
                    }
                };
                for (k, _) in members {
                    meter.checkpoint()?;
                    meter.charge(COSTS.generated_row);
                    out.push(vec![Value::Text(k.clone())]);
                }
            }
            SrfKind::JsonbEach | SrfKind::JsonbEachText => {
                let members = match &node {
                    JsonNode::Object(m) => m,
                    _ => {
                        return Err(EngineError::new(
                            SqlState::InvalidParameterValue,
                            format!("cannot call {} on a non-object", srf_kind_name(srf.kind)),
                        ));
                    }
                };
                for (k, v) in members {
                    meter.checkpoint()?;
                    meter.charge(COSTS.generated_row);
                    // (key text, value): jsonb_each keeps the value node; _text renders ->>-style
                    // (a string member's raw content, a JSON null → SQL NULL, else canonical).
                    let value = if matches!(srf.kind, SrfKind::JsonbEachText) {
                        let value = json::node_to_text(v).map_or(Value::Null, Value::Text);
                        // A container member's render is a growth kernel (cost.md §8.1, S5).
                        if json::is_container(v) && !rexpr_is_constant(&srf.args[0]) {
                            charge_output(meter, &value)?;
                        }
                        value
                    } else {
                        Value::Jsonb(v.clone())
                    };
                    out.push(vec![Value::Text(k.clone()), value]);
                }
            }
            // jsonb_path_query (P2): one jsonb row per path-evaluation-sequence item. The context node
            // is already parsed above (`node`). STRICT: a NULL path, vars, or silent → zero rows. The
            // vars object is checked before evaluation; silent mode returns the items found before a
            // SQL/JSON error (jsonpath.md §5).
            SrfKind::JsonbPathQuery => {
                let path = srf.args[1].eval(&[], env, meter)?;
                let vars = srf.args[2].eval(&[], env, meter)?;
                let silent = srf.args[3].eval(&[], env, meter)?;
                let (text, vars, silent) = match (&path, &vars, &silent) {
                    (Value::JsonPath(t), Value::Jsonb(v), Value::Bool(s)) => (t, v, *s),
                    _ => return Ok(out),
                };
                crate::jsonpath::check_vars_object(vars)?;
                let casing = env.exec.session.env.property();
                let compiled = crate::jsonpath::compile_metered(text, casing, meter)?;
                let opts = crate::jsonpath::EvalOpts {
                    exists: false,
                    vars: crate::jsonpath::Vars::Object(vars),
                    casing,
                };
                let items = if silent {
                    crate::jsonpath::eval_silent(&compiled, &node, opts, meter)?.0
                } else {
                    crate::jsonpath::eval(&compiled, &node, opts, meter)?
                };
                for item in items {
                    meter.checkpoint()?;
                    meter.charge(COSTS.generated_row);
                    out.push(vec![Value::Jsonb(item.into_owned())]);
                }
            }
            // json[b]_to_record / _recordset (R1): map members → the col-def columns by name.
            SrfKind::JsonRecord { set, .. } => {
                if set {
                    let elems = match &node {
                        JsonNode::Array(e) => e,
                        _ => {
                            return Err(EngineError::new(
                                SqlState::InvalidParameterValue,
                                "cannot call json_to_recordset on a non-array",
                            ));
                        }
                    };
                    for e in elems {
                        meter.checkpoint()?;
                        meter.charge(COSTS.generated_row);
                        out.push(json_record_row(
                            e,
                            None,
                            &srf.record_cols,
                            base.as_ref(),
                            env,
                            meter,
                        )?);
                    }
                } else {
                    meter.checkpoint()?;
                    meter.charge(COSTS.generated_row);
                    // A `json` document's members convert from their source text (json-table.md §2).
                    let verbatim = match &arg {
                        Value::Json(text) => Some(text.as_str()),
                        _ => None,
                    };
                    out.push(json_record_row(
                        &node,
                        verbatim,
                        &srf.record_cols,
                        base.as_ref(),
                        env,
                        meter,
                    )?);
                }
            }
            _ => unreachable!("json_srf_rows only handles the json SRF kinds"),
        }
        Ok(out)
    }

    /// Generate the rows of `regexp_matches` / `regexp_split_to_table` (regex.md §8c). The single
    /// arg is the call node: a NULL argument makes it NULL → zero rows; otherwise it yields the
    /// per-row values (each match's `text[]`, or each split piece) and each charges one
    /// `generated_row`, guarded.
    pub(crate) fn regex_srf_rows(
        &self,
        srf: &SrfPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Vec<Row>> {
        let items = match srf.args[0].eval(&[], env, meter)? {
            Value::Null => return Ok(Vec::new()),
            Value::Array(a) => a.elements,
            _ => unreachable!("a regexp SRF call yields an array of its rows"),
        };
        let mut out: Vec<Row> = Vec::with_capacity(items.len());
        for v in items {
            meter.checkpoint()?;
            meter.charge(COSTS.generated_row);
            out.push(vec![v]);
        }
        Ok(out)
    }

    pub(crate) fn unnest_rows(
        &self,
        srf: &SrfPlan,
        env: &EvalEnv,
        meter: &mut Meter,
        mask: &[bool],
    ) -> Result<Vec<Row>> {
        let arr = match srf.args[0].eval(&[], env, meter)? {
            // A NULL array → zero rows (PG; the `empty_on_null` discipline).
            Value::Null => return Ok(Vec::new()),
            Value::Array(a) => a,
            _ => unreachable!("the resolver restricts unnest's argument to an array"),
        };
        let mut out: Vec<Row> = Vec::with_capacity(arr.elements.len());
        for e in arr.elements {
            meter.checkpoint()?;
            meter.charge(COSTS.generated_row);
            let row = vec![e];
            meter.admit_row_masked(&row, mask)?; // a materialized relation row (memory.md §5.1)
            out.push(row);
        }
        Ok(out)
    }
}

/// `json_to_recordset` / `json_populate_recordset` over a `json` ARRAY, element by element the way
/// PostgreSQL's streaming parse meets them (json.md §4.2): each element's escapes are checked (a
/// `\u0000` / unpaired surrogate raises) and its row built — so an earlier element's conversion
/// error precedes a later element's escape error — while a non-object element raises its kind error
/// at its opening bracket (an array, unlexed) or after its token (a scalar, lexed first).
/// Walk a `JSON_TABLE` COLUMNS tree (every nesting level shares one namespace, as in PostgreSQL)
/// and report the first column name seen twice as 42712 (json-table.md §3.1).
fn check_jt_duplicate_names(
    cols: &[JtColumn],
    seen: &mut std::collections::HashSet<String>,
) -> Result<()> {
    for col in cols {
        let name = match col {
            JtColumn::Ordinality { name } => name,
            JtColumn::Regular { name, .. } => name,
            JtColumn::Exists { name, .. } => name,
            JtColumn::Nested { columns, .. } => {
                check_jt_duplicate_names(columns, seen)?;
                continue;
            }
        };
        if !seen.insert(name.clone()) {
            return Err(EngineError::new(
                SqlState::DuplicateAlias,
                format!("duplicate JSON_TABLE column or path name: {name}"),
            ));
        }
    }
    Ok(())
}

fn json_recordset_rows_verbatim(
    srf: &SrfPlan,
    text: &str,
    base: Option<&Row>,
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<Vec<Row>> {
    let mut out: Vec<Row> = Vec::new();
    for sub in json::verbatim_array_elements(text, "json_to_recordset", false)? {
        let e = json::parse_preserving_unless_root(sub, b'[')?;
        meter.checkpoint()?;
        meter.charge(COSTS.generated_row);
        out.push(json_record_row(
            &e,
            Some(sub),
            &srf.record_cols,
            base,
            env,
            meter,
        )?);
    }
    Ok(out)
}

/// The rows of a verbatim-json SRF (json.md §4, json-sql-functions.md §3): `json_array_elements`
/// → one `json` row per array element's exact sub-text; `_text` → the `->>`-style render (a string
/// de-escaped, a JSON null → SQL NULL, else the sub-text); `json_each` → `(key, json sub-text)` per
/// top-level member in INPUT order with duplicates kept; `json_each_text` → `(key, ->>-style text)`.
/// Each produced row charges one `generated_row`, like the jsonb variants.
fn json_verbatim_srf_rows(kind: SrfKind, text: &str, meter: &mut Meter) -> Result<Vec<Row>> {
    let mut out: Vec<Row> = Vec::new();
    match kind {
        SrfKind::JsonArrayElements | SrfKind::JsonArrayElementsText => {
            let text_form = matches!(kind, SrfKind::JsonArrayElementsText);
            let func = if text_form {
                "json_array_elements_text"
            } else {
                "json_array_elements"
            };
            for sub in json::verbatim_array_elements(text, func, text_form)? {
                meter.checkpoint()?;
                meter.charge(COSTS.generated_row);
                let v = if text_form {
                    json::verbatim_to_text(sub)?.map_or(Value::Null, Value::Text)
                } else {
                    Value::Json(sub.to_string())
                };
                out.push(vec![v]);
            }
        }
        SrfKind::JsonEach | SrfKind::JsonEachText => {
            for (key, sub) in json::verbatim_object_members(text)? {
                meter.checkpoint()?;
                meter.charge(COSTS.generated_row);
                let v = if matches!(kind, SrfKind::JsonEachText) {
                    json::verbatim_to_text(sub)?.map_or(Value::Null, Value::Text)
                } else {
                    Value::Json(sub.to_string())
                };
                out.push(vec![Value::Text(key), v]);
            }
        }
        _ => unreachable!("json_verbatim_srf_rows only handles the json verbatim SRF kinds"),
    }
    Ok(out)
}

/// Reject a duplicate name in a FROM-clause column-definition list — `42701`, PostgreSQL's
/// "column name … specified more than once" (json-table.md §1, composite.md §13).
pub(crate) fn check_coldef_names(defs: &[TypeFieldDef]) -> Result<()> {
    for (i, d) in defs.iter().enumerate() {
        if defs[..i].iter().any(|p| p.name == d.name) {
            return Err(EngineError::new(
                SqlState::DuplicateColumn,
                format!("column name \"{}\" specified more than once", d.name),
            ));
        }
    }
    Ok(())
}

/// Whether an anonymous record's field of type `field` may fill a declared column of type `decl`
/// (composite.md §13): the same type, or integers of any widths — also as array elements.
fn record_field_fits(field: &Type, decl: &Type) -> bool {
    match (field, decl) {
        (Type::Scalar(a), Type::Scalar(b)) => a == b || (a.is_integer() && b.is_integer()),
        (Type::Array(a), Type::Array(b)) => record_field_fits(a, b),
        _ => field == decl,
    }
}

/// Range-check one record field value against its declared column type: an integer (also an
/// integer array's elements) outside a narrower declared width is `22003` (composite.md §13).
fn check_record_field_value(v: &Value, decl: &Type) -> Result<()> {
    match (v, decl) {
        (Value::Int(i), Type::Scalar(st)) if st.is_integer() && !st.in_range(*i) => {
            Err(overflow(*st))
        }
        (Value::Array(a), Type::Array(elem)) => {
            for e in &a.elements {
                check_record_field_value(e, elem)?;
            }
            Ok(())
        }
        _ => Ok(()),
    }
}
