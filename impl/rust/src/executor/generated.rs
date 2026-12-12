//! Stored generated columns (spec/design/generated-columns.md): admitting a generation expression
//! at CREATE TABLE / ADD COLUMN (§2), resolving the table's generation expressions for a write
//! statement, and computing them over a built row (§3.1 step 2).

use super::*;
use crate::executor::ddl::{collect_generated_host_deps, stale_host_call, stale_host_dep};

/// The catalog form of a parsed generation clause (its expression and persisted text).
pub(crate) fn generated_expr_of(def: &crate::ast::GeneratedDef) -> DefaultExpr {
    DefaultExpr {
        expr_text: def.text.clone(),
        expr: def.expr.clone(),
        unparsed: false,
        host_deps: Vec::new(),
    }
}

/// The structural rejections for a generation expression (generated-columns.md §2 step 1), one
/// depth-first pre-walk before resolution, as for a `CHECK`: a subquery or set-returning function
/// is `0A000`, an aggregate `42803`, a window call `42P20`, a bind parameter `42P02`.
pub(crate) fn reject_generated_structure(
    e: &Expr,
    hosts: &crate::extension::ExtensionRegistry,
) -> Result<()> {
    if index_expr_has_subquery_shallow(e) {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            "cannot use subquery in column generation expression",
        ));
    }
    if let Expr::Param(n, _) = e {
        return Err(EngineError::new(
            SqlState::UndefinedParameter,
            format!("there is no parameter ${n}"),
        ));
    }
    if let Expr::FuncCall {
        name,
        over,
        over_name,
        ..
    } = e
    {
        if over.is_some() || over_name.is_some() {
            return Err(EngineError::new(
                SqlState::WindowingError,
                "window functions are not allowed in column generation expressions",
            ));
        }
        if is_aggregate_expr(e, hosts) {
            return Err(EngineError::new(
                SqlState::GroupingError,
                "aggregate functions are not allowed in column generation expressions",
            ));
        }
        if hosts.reserved_tier().is_set_returning_name(name) {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                "set-returning functions are not allowed in column generation expressions",
            ));
        }
    }
    expr_children(e)
        .into_iter()
        .try_for_each(|c| reject_generated_structure(c, hosts))
}

/// The direct sub-expressions of `e` a row-level walk descends into (a subquery's body is not
/// one: it is rejected before its children matter).
fn expr_children(e: &Expr) -> Vec<&Expr> {
    match e {
        Expr::Column(..)
        | Expr::QualifiedColumn { .. }
        | Expr::Literal(..)
        | Expr::QualifiedStar { .. }
        | Expr::TypedLiteral { .. }
        | Expr::Param(..)
        | Expr::ScalarSubquery(..)
        | Expr::ArraySubquery(..)
        | Expr::Exists(..) => Vec::new(),
        Expr::Row(items, _) | Expr::Array(items, _) | Expr::Coalesce(items, _) => {
            items.iter().collect()
        }
        Expr::GreatestLeast { args, .. } | Expr::NullIf { args, .. } => args.iter().collect(),
        Expr::FieldAccess { base, .. } | Expr::FieldStar { base } => vec![base],
        Expr::Subscript { base, subscripts } => {
            let mut v: Vec<&Expr> = vec![base];
            v.extend(subscripts.iter().flat_map(subscript_spec_exprs));
            v
        }
        Expr::Cast { inner, .. } | Expr::Collate { inner, .. } => vec![inner],
        Expr::Extract { source, .. } => vec![source],
        Expr::Unary { operand, .. }
        | Expr::IsNull { operand, .. }
        | Expr::IsJson { operand, .. }
        | Expr::JsonCtor { operand, .. } => vec![operand],
        Expr::JsonExists {
            ctx, path, passing, ..
        }
        | Expr::JsonValue {
            ctx, path, passing, ..
        }
        | Expr::JsonQuery {
            ctx, path, passing, ..
        } => {
            let mut v: Vec<&Expr> = vec![ctx, path];
            v.extend(passing.iter().map(|p| &p.expr));
            v
        }
        Expr::Binary { lhs, rhs, .. }
        | Expr::IsDistinctFrom { lhs, rhs, .. }
        | Expr::Like { lhs, rhs, .. }
        | Expr::Regex { lhs, rhs, .. } => vec![lhs, rhs],
        Expr::Operator { lhs, rhs, .. } => lhs.iter().map(|l| &**l).chain([&**rhs]).collect(),
        Expr::In { lhs, list, .. } => {
            let mut v: Vec<&Expr> = vec![lhs];
            v.extend(list.iter());
            v
        }
        Expr::Between { lhs, lo, hi, .. } => vec![lhs, lo, hi],
        Expr::Case {
            operand,
            whens,
            els,
            ..
        } => {
            let mut v: Vec<&Expr> = Vec::new();
            if let Some(o) = operand {
                v.push(o);
            }
            for (c, r) in whens {
                v.push(c);
                v.push(r);
            }
            if let Some(e) = els {
                v.push(e);
            }
            v
        }
        Expr::FuncCall { args, filter, .. } => {
            let mut v: Vec<&Expr> = args.iter().collect();
            if let Some(f) = filter {
                v.push(f);
            }
            v
        }
        Expr::InSubquery { lhs, .. } | Expr::QuantifiedSubquery { lhs, .. } => vec![lhs],
        Expr::Quantified { lhs, array, .. } => vec![lhs, array],
    }
}

/// Whether expression `e` names the user-defined type `name` as a type: a cast target (`::name`,
/// `CAST(… AS name[])`, every array suffix stripped) or a typed literal (`name '…'`) — the positions
/// a view body's trace records (views.md §6.2) and the `DROP TYPE` / `DROP DOMAIN` dependency of a
/// stored expression (composite.md §7). A stored expression holds no subquery, so the row-level
/// walk reaches every position.
pub(crate) fn expr_names_type(e: &Expr, name: &str) -> bool {
    let named = match e {
        Expr::Cast { type_name, .. } | Expr::TypedLiteral { type_name, .. } => {
            let mut base = type_name.as_str();
            while let Some(b) = base.strip_suffix("[]") {
                base = b;
            }
            base == name
        }
        _ => false,
    };
    named
        || expr_children(e)
            .into_iter()
            .any(|c| expr_names_type(c, name))
}

/// Whether `e` itself (not a child) is a subquery form.
fn index_expr_has_subquery_shallow(e: &Expr) -> bool {
    matches!(
        e,
        Expr::ScalarSubquery(_, _)
            | Expr::ArraySubquery(_, _)
            | Expr::Exists(_, _)
            | Expr::InSubquery { .. }
            | Expr::QuantifiedSubquery { .. }
    )
}

impl Engine {
    /// Admit column `ci`'s generation expression against `table` (generated-columns.md §2), in
    /// PostgreSQL's order: the structural pre-walk; name and type resolution (`42703`, operator
    /// errors); a reference to a generated column (`42P17`); immutability (`42P17`); a virtual
    /// column's user-defined function or type (`0A000`); a stored column's host functions (`42P17`
    /// without a component identity); the timezone narrowing (`0A000`) and the assignment type
    /// (`42804`). `table` holds every column of the statement's end shape, so a later column is in
    /// scope. Records the host-function dependencies on the column's expression
    /// (builtin-registration.md §7 step 7a).
    pub(crate) fn admit_generated_expr(&self, table: &mut Table, ci: usize) -> Result<()> {
        let deps = self.admit_generated_deps(table, ci)?;
        table.columns[ci]
            .generated
            .as_mut()
            .expect("admit_generated_expr on a generated column")
            .host_deps = deps;
        Ok(())
    }

    /// [`admit_generated_expr`](Self::admit_generated_expr)'s checks, returning the dependencies.
    fn admit_generated_deps(&self, table: &Table, ci: usize) -> Result<Vec<HostFuncDep>> {
        let col = &table.columns[ci];
        let ge = col
            .generated
            .as_ref()
            .expect("admit_generated_expr on a generated column");
        reject_generated_structure(&ge.expr, self.host_registry())?;
        let raw = raw_generated_table(table);
        let scope = Scope::single(self, &raw);
        let mut pt = ParamTypes::for_index();
        let (node, rty) = match &col.ty {
            Type::Scalar(s) => {
                let (node, rty) =
                    resolve(&scope, &ge.expr, Some(*s), &mut AggCtx::Forbidden, &mut pt)?;
                // A host value would store through a registered assignment or implicit cast
                // (host-types.md §5.2) — a host function call, recorded below as a dependency.
                let (node, rty) = host_assign_to_scalar(&scope, node, rty, *s, None);
                (node, Some((rty, *s)))
            }
            ty => (
                resolve_container_default(
                    &scope,
                    ty,
                    &col.name,
                    &ge.expr,
                    &mut AggCtx::Forbidden,
                    &mut pt,
                )?,
                None,
            ),
        };
        for r in check_referenced_columns(&ge.expr, &table.columns) {
            if table.columns[r].generated.is_some() {
                return Err(EngineError::new(
                    SqlState::InvalidObjectDefinition,
                    format!(
                        "cannot use generated column {} in column generation expression",
                        table.columns[r].name
                    ),
                )
                .with_detail(Some(
                    "A generated column cannot reference another generated column.".to_string(),
                )));
            }
        }
        if pt.nonimmutable {
            return Err(EngineError::new(
                SqlState::InvalidObjectDefinition,
                "generation expression is not immutable",
            ));
        }
        // A virtual column may use no user-defined function or type (§2.3 step 5).
        if is_virtual(col) {
            if rexpr_calls_host(&node) || rexpr_calls_func_def(&node) {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "generation expression uses user-defined function",
                )
                .with_detail(Some(
                    "Virtual generated columns that make use of user-defined functions are not yet supported."
                        .to_string(),
                )));
            }
            if self.expr_uses_user_type(&ge.expr, &table.columns) {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "generation expression uses user-defined type",
                )
                .with_detail(Some(udt_detail())));
            }
        }
        // A stored column's host functions are recorded under the index rule
        // (builtin-registration.md §7 step 7a): immutable and with a component identity (each
        // 42P17), one dependency per signature.
        let deps = collect_generated_host_deps(&node, self.host_registry())?;
        if !pt.timezone_deps.is_empty() {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                "a time zone dependency in a column generation expression is not supported yet",
            ));
        }
        if let Some((rty, sty)) = rty
            && !rty.assignable_to(sty)
        {
            return Err(assignment_error(format!(
                "column {} is of type {} but default expression is of type {}",
                col.name,
                sty.canonical_name(),
                rty.type_name(),
            )));
        }
        Ok(deps)
    }

    /// Resolve the generation expressions a write statement computes, one slot per column
    /// (`None` for an ordinary column, or a generated one `need` leaves out). Each resolves
    /// against the table's own columns, as admitted. An unparsable stored expression is `XX003`
    /// (generated-columns.md §9) — only for a column the statement computes.
    pub(crate) fn resolve_generated_exprs(
        &self,
        table: &Table,
        need: Option<&[bool]>,
        params: &mut ParamTypes,
    ) -> Result<Vec<Option<RExpr>>> {
        let mut out = Vec::with_capacity(table.columns.len());
        let raw = raw_generated_table(table);
        for (i, col) in table.columns.iter().enumerate() {
            let Some(ge) = &col.generated else {
                out.push(None);
                continue;
            };
            // A write computes a virtual column only to check its NOT NULL (§3.1 step 3).
            if need.is_some_and(|n| !n[i]) || (is_virtual(col) && !col.not_null) {
                out.push(None);
                continue;
            }
            if ge.unparsed {
                return Err(unparsable_generated_error(&table.name, &col.name));
            }
            let bindings = self.host_registry().for_bindings(&ge.host_deps)?;
            let scope = Scope::single(self, &raw).with_bindings(&bindings);
            let node = match &col.ty {
                Type::Scalar(s) => {
                    resolve(&scope, &ge.expr, Some(*s), &mut AggCtx::Forbidden, params)?.0
                }
                ty => resolve_container_assign_ty(
                    &scope,
                    ty,
                    &col.name,
                    &ge.expr,
                    &mut AggCtx::Forbidden,
                    params,
                )?,
            };
            // Reopen soundness (builtin-registration.md §7 step 7a): every host call must match a
            // dependency recorded with the column, else XX002 before the write mutates anything.
            if let Some(call) = stale_host_call(&node, self.host_registry(), &ge.host_deps) {
                return Err(stale_generated_error(&table.name, &col.name, &call));
            }
            out.push(Some(node));
        }
        Ok(out)
    }

    /// Compute each stored generated column's resolved expression (`generated[i]`, read only where
    /// column `i` is generated — a caller may pass the INSERT default slots) over `row` in column
    /// order, coercing each result to its column's type and typmod (generated-columns.md §3.1 step
    /// 2). `row` holds the built base row; a stored generated slot is overwritten, a virtual one
    /// stays NULL. Then the generated columns' `NOT NULL` (§3.1 step 3), in column order, before the
    /// first base-column violation `null_col` already holds: a stored column's computed value, a
    /// virtual column's expression evaluated over the row (an error propagates). The first NULL
    /// joins `null_col`.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn compute_generated(
        &self,
        columns: &[Column],
        col_types: &[ColType],
        generated: &[Option<RExpr>],
        row: &mut Row,
        rng: &crate::seam::StmtRng,
        meter: &mut Meter,
        relation: &str,
        null_col: &mut Option<usize>,
    ) -> Result<()> {
        if !columns
            .iter()
            .zip(generated)
            .any(|(c, g)| c.generated.is_some() && g.is_some())
        {
            return Ok(());
        }
        meter.checkpoint()?;
        let env = EvalEnv {
            exec: self,
            params: &[],
            outer: &[],
            rng,
            ctes: CteCtx::empty(),
            host_batch: None,
        };
        for (i, g) in generated.iter().enumerate() {
            let col = &columns[i];
            let Some(rx) = g
                .as_ref()
                .filter(|_| col.generated.is_some() && !is_virtual(col))
            else {
                continue;
            };
            let v = rx.eval(row, &env, meter)?;
            row[i] = if matches!(v, Value::Null) {
                Value::Null
            } else {
                self.metered_store(meter, |iz| {
                    coerce_for_store(
                        v,
                        &col_types[i],
                        Typmod::of_column(col),
                        false,
                        &col.name,
                        iz,
                    )
                })
                .map_err(|e| assignment_hint(e.with_table(relation)))?
            };
            // A generated column of a domain type checks its computed value (domain.md §4).
            self.enforce_column_domain(col, &row[i], rng, meter)?;
        }
        for (i, g) in generated.iter().enumerate() {
            let col = &columns[i];
            if null_col.is_some_and(|c| c <= i) {
                break;
            }
            let Some(rx) = g
                .as_ref()
                .filter(|_| col.generated.is_some() && col.not_null)
            else {
                continue;
            };
            let is_null = if is_virtual(col) {
                match rx.eval(row, &env, meter)? {
                    Value::Null => true,
                    v => {
                        self.metered_store(meter, |iz| {
                            coerce_for_store(
                                v,
                                &col_types[i],
                                Typmod::of_column(col),
                                false,
                                &col.name,
                                iz,
                            )
                        })
                        .map_err(|e| assignment_hint(e.with_table(relation)))?;
                        false
                    }
                }
            } else {
                matches!(row[i], Value::Null)
            };
            if is_null {
                *null_col = Some(i);
                break;
            }
        }
        Ok(())
    }
}

/// Which generated columns an UPDATE recomputes (generated-columns.md §3.2): exactly the stored ones
/// whose expression references one of the assigned columns, plus every virtual `NOT NULL` column
/// (checked, never stored). `assigned[i]` marks column `i` a SET target.
/// Returns `None` when the table has no generated column the statement touches.
pub(crate) fn generated_recompute_set(table: &Table, assigned: &[bool]) -> Option<Vec<bool>> {
    let mut need = vec![false; table.columns.len()];
    let mut any = false;
    for (i, col) in table.columns.iter().enumerate() {
        let Some(ge) = &col.generated else { continue };
        // A virtual NOT NULL column is checked on every updated row (§3.2); a virtual column is
        // otherwise never computed by a write.
        if is_virtual(col) {
            if col.not_null {
                need[i] = true;
                any = true;
            }
            continue;
        }
        if check_referenced_columns(&ge.expr, &table.columns)
            .into_iter()
            .any(|r| assigned[r])
        {
            need[i] = true;
            any = true;
        }
    }
    any.then_some(need)
}

/// The `428C9` for an INSERT supplying a non-DEFAULT value to a generated column.
/// `XX002` for a stored generated column whose recorded host-function dependency no longer matches
/// the registry (builtin-registration.md §7 step 7a). Only a write computing the column resolves
/// its expression, so reads never reach it.
fn stale_generated_error(table: &str, column: &str, call: &str) -> EngineError {
    EngineError::new(
        SqlState::CollationVersionMismatch,
        format!(
            "generated column {column} of table {table} depends on host function {call} whose \
             registered component/version no longer matches the file; the column must be recomputed"
        ),
    )
}

pub(crate) fn generated_insert_error(column: &str) -> EngineError {
    EngineError::new(
        SqlState::GeneratedAlways,
        format!("cannot insert a non-DEFAULT value into column {column}"),
    )
    .with_detail(Some(format!("Column \"{column}\" is a generated column.")))
    .no_hint()
}

/// The `428C9` for an UPDATE assigning a non-DEFAULT value to a generated column.
pub(crate) fn generated_update_error(column: &str) -> EngineError {
    EngineError::new(
        SqlState::GeneratedAlways,
        format!("column {column} can only be updated to DEFAULT"),
    )
    .with_detail(Some(format!("Column \"{column}\" is a generated column.")))
    .no_hint()
}

/// A foreign key whose referencing columns include a generated column may not have an action
/// that writes them (generated-columns.md §2, "Foreign keys"): `ON UPDATE CASCADE / SET NULL /
/// SET DEFAULT` and `ON DELETE SET NULL / SET DEFAULT` are `42601`, PostgreSQL's rule.
pub(crate) fn check_fk_generated_actions(
    table: &Table,
    local: &[usize],
    on_delete: FkAction,
    on_update: FkAction,
) -> Result<()> {
    if !local.iter().any(|&i| table.columns[i].generated.is_some()) {
        return Ok(());
    }
    if matches!(
        on_update,
        FkAction::Cascade | FkAction::SetNull | FkAction::SetDefault
    ) {
        return Err(EngineError::new(
            SqlState::SyntaxError,
            "invalid ON UPDATE action for foreign key constraint containing generated column",
        ));
    }
    if matches!(on_delete, FkAction::SetNull | FkAction::SetDefault) {
        return Err(EngineError::new(
            SqlState::SyntaxError,
            "invalid ON DELETE action for foreign key constraint containing generated column",
        ));
    }
    Ok(())
}

/// The first generated column (in column order) whose expression references column `ci`.
pub(crate) fn generated_reader_of(table: &Table, ci: usize) -> Option<usize> {
    table.columns.iter().position(|c| {
        c.generated
            .as_ref()
            .is_some_and(|g| check_referenced_columns(&g.expr, &table.columns).contains(&ci))
    })
}

/// The `428C9` for an INSERT target column that only takes DEFAULT: a stored generated column
/// (generated-columns.md §3.1) or a GENERATED ALWAYS identity column (sequences.md §13.3).
pub(crate) fn insert_targeted_error(col: &Column) -> EngineError {
    if col.generated.is_some() {
        generated_insert_error(&col.name)
    } else {
        EngineError::generated_always_insert(&col.name)
    }
}

// ============================================================================
// Virtual generated columns (generated-columns.md §2, §5).
// ============================================================================

/// Whether `col` is a virtual generated column.
pub(crate) fn is_virtual(col: &Column) -> bool {
    col.generated.is_some() && col.generated_virtual
}

/// Whether flat column `idx` of `scope` is a virtual generated column — a reference to it resolves
/// to its expansion (generated-columns.md §5.1), never to its (always-NULL) slot.
pub(crate) fn is_virtual_at(scope: &Scope, idx: usize) -> bool {
    is_virtual(scope.column_at(idx))
}

/// `table` with every generated column marked stored: the scope a generation expression is admitted
/// and computed against resolves a reference to a generated column as the column itself, never as
/// an expansion (generated-columns.md §2.3 step 2), so a reference is caught by the `42P17` rule
/// instead of expanding (or recursing, for a self-reference).
pub(crate) fn raw_generated_table(table: &Table) -> std::borrow::Cow<'_, Table> {
    if !table.columns.iter().any(is_virtual) {
        return std::borrow::Cow::Borrowed(table);
    }
    let mut t = table.clone();
    for c in &mut t.columns {
        c.generated_virtual = false;
    }
    std::borrow::Cow::Owned(t)
}

/// Whether a generation expression is **null-propagating** (generated-columns.md §5.3): NULL
/// whenever every column it reads is NULL, by a conservative syntactic rule.
pub(crate) fn null_propagating(e: &Expr) -> bool {
    match e {
        Expr::Column(..) | Expr::QualifiedColumn { .. } => true,
        Expr::Cast { inner, .. } => null_propagating(inner),
        Expr::Unary {
            op: UnaryOp::Neg,
            operand,
            ..
        } => null_propagating(operand),
        Expr::Binary { op, lhs, rhs, .. } => {
            matches!(
                op,
                BinaryOp::Add
                    | BinaryOp::Sub
                    | BinaryOp::Mul
                    | BinaryOp::Div
                    | BinaryOp::Mod
                    | BinaryOp::Eq
                    | BinaryOp::Ne
                    | BinaryOp::Lt
                    | BinaryOp::Gt
                    | BinaryOp::Le
                    | BinaryOp::Ge
            ) && (null_propagating(lhs) || null_propagating(rhs))
        }
        _ => false,
    }
}

/// The `0A000` for a virtual column read on a NULL-extendable relation that the expansion cannot
/// guard (generated-columns.md §5.3).
fn virtual_null_extension_error(column: &str) -> EngineError {
    EngineError::new(
        SqlState::FeatureNotSupported,
        format!(
            "cannot read virtual generated column \"{column}\" of a relation an outer join may NULL-extend"
        ),
    )
    .hinted("Declare a NOT NULL column on the table, or read the column below the join.")
}

/// The relation of `scope` whose flat range holds `idx` (the first, as [`Scope::column_at`]).
pub(crate) fn rel_at<'s, 'a>(scope: &'s Scope<'a>, idx: usize) -> &'s ScopeRel<'a> {
    scope
        .rels
        .iter()
        .find(|r| idx >= r.offset && idx < r.offset + r.table.columns.len())
        .expect("a resolved flat column index is always in range")
}

/// The flat index a `GROUP BY` key's canonical AST names when it is a bare or qualified column of
/// this scope, else `None` — so `GROUP BY t.b` and a select-list `b` name one key (§5.4).
pub(crate) fn group_key_names(scope: &Scope, e: &Expr) -> Option<usize> {
    let r = match e {
        Expr::Column(name, _) => scope.resolve_bare(name).ok()?,
        Expr::QualifiedColumn {
            qualifier, name, ..
        } => scope.resolve_qualified(qualifier, name).ok()?,
        _ => return None,
    };
    match r {
        Resolved::Local(i) => Some(i),
        _ => None,
    }
}

/// Resolve a reference to the virtual generated column at flat `idx` of the scope `level` hops out
/// (generated-columns.md §5): its generation expression over the same relation instance, coerced to
/// the column's type and typmod (§5.2), guarded on a NULL-extendable relation (§5.3), under the
/// grouping rule (§5.4).
pub(crate) fn resolve_virtual_column(
    scope: &Scope,
    agg: &AggCtx,
    level: usize,
    idx: usize,
    name: &str,
) -> Result<(RExpr, ResolvedType)> {
    let anc = scope.ancestor(level);
    let rel = rel_at(anc, idx);
    let table = rel.catalog_table();
    let col = &table.columns[idx - rel.offset];
    let ge = col
        .generated
        .as_ref()
        .expect("resolve_virtual_column on a generated column");
    if ge.unparsed {
        return Err(unparsable_generated_error(&table.name, &col.name));
    }
    let col_rt = resolved_type_of_col(&col.ty, scope.catalog);
    // The grouping rule (§5.4): a GROUP BY key naming the column reads its slot; otherwise the
    // column is groupable only through its table's primary key.
    let mut sub = AggCtx::Forbidden;
    if level == 0
        && let AggCtx::Collect {
            group_keys,
            group_key_exprs,
            ..
        }
        | AggCtx::GroupedWindow {
            group_keys,
            group_key_exprs,
            ..
        } = agg
    {
        for (p, gk) in group_key_exprs.iter().enumerate() {
            if let Some((e, ty, _)) = gk
                && group_key_names(scope, e) == Some(idx)
            {
                return Ok((RExpr::Column(p), ty.clone()));
            }
        }
        let pk_grouped = !table.pk.is_empty()
            && rel.cte.is_none()
            && table
                .pk
                .iter()
                .all(|&o| group_keys.contains(&(rel.offset + o)));
        if !pk_grouped {
            return Err(grouping_error_column(name));
        }
        sub = AggCtx::Collect {
            group_keys: group_keys.clone(),
            group_key_exprs: group_key_exprs.clone(),
            specs: Vec::new(),
            grouping_specs: Vec::new(),
        };
    }
    // The body: the relation alone, at its own offset, under its catalog names.
    // Virtual expressions only admit built-ins. An overload added later must
    // not become callable when the column is expanded, even in a subquery.
    let bindings = scope.catalog.host_registry().for_bindings(&ge.host_deps)?;
    let mut body = Scope::empty(scope.catalog).with_bindings(&bindings);
    body.allow_subquery = true;
    body.parent = anc.parent;
    body.ctes = anc.ctes;
    body.grouped_keys = std::cell::RefCell::new(anc.grouped_keys.borrow().clone());
    body.rels.push(ScopeRel {
        label: table.name.clone(),
        table,
        offset: rel.offset,
        qualifier_only: false,
        view: None,
        base: false,
        cte: None,
        db: rel.db.clone(),
        layer: None,
        nullable: false,
        row_names: None,
        join_hidden: None,
    });
    let typmod = Typmod::of_column(col);
    let col_type = scope.catalog.read_snap().resolve_col_type(&col.ty);
    let resolve_one = |s: &Scope, e: &Expr, a: &mut AggCtx| -> Result<(RExpr, ResolvedType)> {
        let mut pt = ParamTypes::default();
        match &col.ty {
            Type::Scalar(sc) => resolve(s, e, Some(*sc), a, &mut pt),
            ty => Ok((
                resolve_container_assign_ty(s, ty, &col.name, e, a, &mut pt)?,
                col_rt.clone(),
            )),
        }
    };
    let guard = if rel.nullable && !null_propagating(&ge.expr) {
        match table.columns.iter().find(|c| c.not_null && !is_virtual(c)) {
            Some(c) => Some(Expr::Column(c.name.clone(), SrcPos::NONE)),
            None => return Err(virtual_null_extension_error(&col.name)),
        }
    } else {
        None
    };
    let (node, rty, test) = at_depth(&body, level, &mut |s: &Scope| {
        let (node, rty) = resolve_one(s, &ge.expr, &mut sub)?;
        let test = match &guard {
            Some(g) => {
                let mut pt = ParamTypes::default();
                Some(resolve(s, g, None, &mut sub, &mut pt)?.0)
            }
            None => None,
        };
        Ok((node, rty, test))
    })?;
    let node = if rty != col_rt || typmod != Typmod::NONE {
        RExpr::AssignCoerce {
            inner: Box::new(node),
            col_type: Box::new(col_type),
            typmod,
            column: col.name.clone(),
        }
    } else {
        node
    };
    let node = match test {
        Some(test) => RExpr::Case {
            arms: vec![(
                RExpr::IsNull {
                    operand: Box::new(test),
                    negated: false,
                    kreg: None,
                },
                RExpr::ConstNull,
            )],
            els: Box::new(node),
            coerce_decimal: false,
        },
        None => node,
    };
    Ok((node, col_rt))
}

/// Run `f` in `top` as seen from `level` scopes below it: each intermediate scope has no
/// relations, so a name binds in `top` as a correlated reference `level` hops out.
fn at_depth<T>(top: &Scope, level: usize, f: &mut dyn FnMut(&Scope) -> Result<T>) -> Result<T> {
    if level == 0 {
        return f(top);
    }
    let blank = Scope::blank_child(top);
    at_depth(&blank, level - 1, f)
}

/// A qualified reference to the column at flat `idx` (its relation's label and the column's name),
/// for a key a `*` ordinal names (generated-columns.md §5.4).
pub(crate) fn virtual_column_ast(scope: &Scope, idx: usize) -> Expr {
    let rel = rel_at(scope, idx);
    Expr::QualifiedColumn {
        qualifier: rel.label.clone(),
        name: rel.table.columns[idx - rel.offset].name.clone(),
        pos: SrcPos::NONE,
    }
}

/// PostgreSQL's detail for a virtual column's user-defined type (generated-columns.md §2.1).
fn udt_detail() -> String {
    "Virtual generated columns that make use of user-defined types are not yet supported."
        .to_string()
}

/// Whether a column type is or contains (as an array element) a user-defined type — a composite or
/// an enum. A domain is the column's `domain` use, checked by the caller.
fn type_has_user_type(ty: &Type) -> bool {
    match ty {
        Type::Composite(_) | Type::Enum(_) => true,
        Type::Array(e) => type_has_user_type(e),
        _ => false,
    }
}

impl Engine {
    /// A virtual generated column's type check (generated-columns.md §2.1, PostgreSQL's
    /// `CheckAttributeType` with its virtual flag): a domain is `0A000`; a composite recurses into
    /// its fields (by field name), an array into its element; then a composite or enum is `0A000`.
    pub(crate) fn check_virtual_column_type(
        &self,
        name: &str,
        ty: &Type,
        domain: Option<&crate::catalog::DomainUse>,
    ) -> Result<()> {
        if domain.is_some() {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!("virtual generated column \"{name}\" cannot have a domain type"),
            ));
        }
        match ty {
            Type::Composite(r) => {
                if let Some(ct) = self.composite_type(&r.name) {
                    for f in &ct.fields {
                        self.check_virtual_column_type(&f.name, &f.ty, f.domain.as_ref())?;
                    }
                }
            }
            Type::Array(e) => self.check_virtual_column_type(name, e, None)?,
            Type::Range(e) => self.check_virtual_column_type(name, e, None)?,
            _ => {}
        }
        if matches!(ty, Type::Composite(_) | Type::Enum(_)) {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!("virtual generated column \"{name}\" cannot have a user-defined type"),
            )
            .with_detail(Some(udt_detail())));
        }
        Ok(())
    }

    /// Whether a type name (`mood`, `mood[]`, a domain) names a user-defined type.
    fn type_name_is_user(&self, name: &str) -> bool {
        let base = name.trim_end_matches("[]");
        let snap = self.read_snap();
        // A host type is not a user-defined type here: it is the environment's, like a built-in
        // (host-types.md §4).
        snap.user_type(base).is_some_and(|ut| !ut.is_host()) || snap.domain(base).is_some()
    }

    /// Whether a virtual generation expression reaches a user-defined type (§2.3 step 5): a
    /// reference to a column of one (or of a domain), or a cast or typed literal to one.
    pub(crate) fn expr_uses_user_type(&self, e: &Expr, columns: &[Column]) -> bool {
        let hit = match e {
            Expr::Column(name, _) | Expr::QualifiedColumn { name, .. } => columns
                .iter()
                .find(|c| &c.name == name)
                .is_some_and(|c| c.domain.is_some() || type_has_user_type(&c.ty)),
            Expr::Cast { type_name, .. } | Expr::TypedLiteral { type_name, .. } => {
                self.type_name_is_user(type_name)
            }
            _ => false,
        };
        hit || expr_children(e)
            .into_iter()
            .any(|c| self.expr_uses_user_type(c, columns))
    }
}

/// The `0A000` for persisting a value derived from a virtual generated column
/// (generated-columns.md §2.2): `what` is `primary keys`, `unique constraints`, `indexes`, or
/// `foreign key constraints`.
pub(crate) fn virtual_use_error(what: &str) -> EngineError {
    EngineError::new(
        SqlState::FeatureNotSupported,
        format!("{what} on virtual generated columns are not supported"),
    )
}

/// Whether `e` reads a virtual generated column of `columns`.
pub(crate) fn reads_virtual(e: &Expr, columns: &[Column]) -> bool {
    check_referenced_columns(e, columns)
        .into_iter()
        .any(|i| is_virtual(&columns[i]))
}

/// A `0A000` refusing an `ALTER COLUMN` form on a virtual generated column, with PostgreSQL's detail
/// (generated-columns.md §6.2, §6.3).
pub(crate) fn virtual_alter_error(message: &str, column: &str, table: &str) -> EngineError {
    EngineError::new(SqlState::FeatureNotSupported, message.to_string()).with_detail(Some(format!(
        "Column \"{column}\" of relation \"{table}\" is a virtual generated column."
    )))
}

impl Engine {
    /// `ALTER COLUMN … TYPE` of a generated column (generated-columns.md §6.4): its expression must
    /// coerce to `target`'s type by the assignment rule, else `42804`, PostgreSQL's message.
    pub(crate) fn check_generated_retype(
        &self,
        table: &Table,
        ci: usize,
        target: &mut Column,
    ) -> Result<()> {
        let ge = target
            .generated
            .as_ref()
            .expect("check_generated_retype on a generated column");
        if ge.unparsed {
            return Err(unparsable_generated_error(&table.name, &target.name));
        }
        let mut t = raw_generated_table(table).into_owned();
        t.columns[ci] = target.clone();
        t.columns[ci].generated_virtual = false;
        let bindings = self.host_registry().for_bindings(&ge.host_deps)?;
        let scope = Scope::single(self, &t).with_bindings(&bindings);
        let mut pt = ParamTypes::for_index();
        let err = || {
            assignment_error(format!(
                "generation expression for column {} cannot be cast automatically to type {}",
                target.name,
                target.ty.canonical_name()
            ))
            .no_hint()
        };
        let node = match &target.ty {
            Type::Scalar(s) => {
                let (node, rty) =
                    resolve(&scope, &ge.expr, Some(*s), &mut AggCtx::Forbidden, &mut pt)?;
                if !rty.assignable_to(*s) {
                    return Err(err());
                }
                node
            }
            ty => resolve_container_assign_ty(
                &scope,
                ty,
                &target.name,
                &ge.expr,
                &mut AggCtx::Forbidden,
                &mut pt,
            )
            .map_err(|e| {
                if e.state == SqlState::DatatypeMismatch {
                    err()
                } else {
                    e
                }
            })?,
        };
        if ge.host_deps.is_empty() && !rexpr_calls_host(&node) {
            return Ok(());
        }
        // The stored values keep the implementations that computed them, so the recorded ones must
        // still be registered (XX002 otherwise). Re-collect after coercion to the new result type
        // (builtin-registration.md §7 step 7a).
        if let Some((f, _)) = stale_host_dep(self.host_registry(), &ge.host_deps) {
            return Err(stale_generated_error(&table.name, &target.name, f));
        }
        let deps = collect_generated_host_deps(&node, self.host_registry())?;
        target
            .generated
            .as_mut()
            .expect("check_generated_retype on a generated column")
            .host_deps = deps;
        Ok(())
    }
}

impl Engine {
    /// Add the functions called by the virtual generated columns of every table a statement reads
    /// or writes — directly, or inside a view body it reads (transitively) — to its privilege
    /// requirements (generated-columns.md §5.6): a reference evaluates the expression, so EXECUTE is
    /// the statement's, as for a view body. Every virtual column of such a table counts, referenced
    /// or not, which keeps the check static.
    pub(crate) fn collect_virtual_function_privs(&self, req: &mut PrivReq) {
        let mut relations = req.relations.clone();
        relations.extend(
            req.tables
                .iter()
                .filter(|(_, p)| {
                    matches!(p, Privilege::Insert | Privilege::Update | Privilege::Delete)
                })
                .map(|(name, _)| (None, name.clone())),
        );
        let mut through_views = Vec::new();
        self.walk_read_views(relations.clone(), |_, body| {
            through_views.extend(body.relations.iter().cloned());
            false
        });
        relations.extend(through_views);
        let locals = std::collections::HashSet::new();
        let mut seen = std::collections::HashSet::new();
        for (db, name) in relations {
            let Some(table) = self.table_scoped(db.as_deref(), &name) else {
                continue;
            };
            if !seen.insert(table.name.clone()) {
                continue;
            }
            for g in table
                .columns
                .iter()
                .filter(|c| is_virtual(c))
                .filter_map(|c| c.generated.as_ref())
            {
                if !g.unparsed {
                    collect_expr_privs(&g.expr, req, &locals);
                }
            }
        }
    }
}
