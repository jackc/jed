//! Statement dispatch and DDL execution (mirrors impl/go ddl.go): the post-privilege traffic cop
//! (dispatch_stmt/dispatch_stmt_body) and the DDL executors — CREATE/DROP TABLE (with CHECK/DEFAULT/
//! serial resolution), CREATE/DROP INDEX, CREATE/DROP TYPE, CREATE/DROP/ALTER SEQUENCE — as Engine methods.

use super::*;

/// An index a `DROP INDEX` resolved: the database that owns it (`main`, `temp` or an attachment),
/// its table's key and its definition.
struct DropIndexTarget {
    scope: String,
    table_key: String,
    def: IndexDef,
}

/// ALTER may change an expression's result type. Apply the CREATE INDEX gate on re-resolution too.
fn index_expr_key_type(rt: &ResolvedType, gist: bool) -> Result<Type> {
    // A host opclass can encode its own bound without a B-tree key.
    if gist
        && let ResolvedType::Host(h) = rt
        && h.gist.is_some()
    {
        return Ok(Type::of_entry(h));
    }
    resolved_to_key_type(rt).ok_or_else(|| {
        EngineError::new(
            SqlState::FeatureNotSupported,
            "an index on an expression of this result type is not supported yet".to_string(),
        )
    })
}

fn verify_gist_result(e: &IndexKeyExpr, ty: &Type, index: &str) -> Result<()> {
    let Some(stored) = e.gist_type.as_deref() else {
        return Ok(());
    };
    // A projection can be the only use of this host type in the table.
    // Its current registration must still implement the file's layout.
    if let Type::Host(h) = stored
        && let Some(entry) = &h.entry
        && entry.unavailable.is_some()
    {
        return Err(entry.unavailable_err());
    }
    if stored != ty {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            format!("the result type of GiST index {index} has changed, recreate the index"),
        ));
    }
    Ok(())
}

/// Walk a resolved index key / predicate expression and collect the **host-function dependencies**
/// it references (spec/design/extensibility.md §8.1, delivery step 4), enforcing the two admission
/// rules a host function must meet to back a **persisted** index:
///   * `IMMUTABLE` — PostgreSQL requires index-expression functions to be immutable; jed adds it
///     because a `volatile`/`stable` function would make the stored keys meaningless (`42P17`).
///   * a `component_id` — without a stable identity + version the file cannot record a dependency it
///     can re-check on reopen (`42P17`, §7). (This is what fixes the latent bug where any host
///     function — even a volatile one — silently leaked into an index expression.)
/// Deduplicated by `(name, arg_types)`; the caller sorts for a stable on-disk order.
fn collect_index_host_deps(
    node: &RExpr,
    reg: &crate::extension::ExtensionRegistry,
    out: &mut Vec<HostFuncDep>,
) -> Result<()> {
    collect_host_deps(node, reg, true, "an index expression", out)
}

/// Collect a resolved `CHECK` expression's host-function dependencies
/// (spec/design/extensibility.md §7.1.2), sorted for the on-disk order. Unlike an index, a check has
/// no volatility gate — the built-in rule admits `CHECK (ts < now())`, and nothing relies on a check
/// being immutable — but each host function must declare a component identity (`42P17`) so a swapped
/// implementation is detectable. Empty for a check that calls no host function.
pub(crate) fn collect_check_host_deps(
    node: &RExpr,
    reg: &crate::extension::ExtensionRegistry,
) -> Result<Vec<HostFuncDep>> {
    let mut deps = Vec::new();
    collect_host_deps(node, reg, false, "a check constraint", &mut deps)?;
    sort_host_deps(&mut deps);
    Ok(deps)
}

/// Collect a stored generated column's host-function dependencies under the index rule
/// (builtin-registration.md §7 step 7a): immutable and with a component identity (each `42P17`),
/// sorted for the on-disk order.
pub(crate) fn collect_generated_host_deps(
    node: &RExpr,
    reg: &crate::extension::ExtensionRegistry,
) -> Result<Vec<HostFuncDep>> {
    let mut deps = Vec::new();
    collect_host_deps(node, reg, true, "a column generation expression", &mut deps)?;
    sort_host_deps(&mut deps);
    Ok(deps)
}

/// A stable on-disk / cross-core order (CLAUDE.md §8): sort dependencies by name, then by the
/// argument types' names compared one by one (a list before every list it is a prefix of), so neither
/// registration order nor a file's type directory numbering leaks into the order (format.md *Version
/// scope*, v31 and v74).
fn sort_host_deps(deps: &mut [HostFuncDep]) {
    let dep_sort_key = |d: &HostFuncDep| {
        (
            d.name.clone(),
            (0..d.arg_types.len())
                .map(|i| dep_arg_name(d, i))
                .collect::<Vec<String>>(),
            d.file,
        )
    };
    deps.sort_by_cached_key(dep_sort_key);
}

/// Invoke `visit` on every registered or SQL-defined function reachable in a resolved expression, in
/// evaluation-tree order — the shared traversal the index and CHECK dependency rules, the stored
/// generated column's host-call narrowing and the streaming-scan gate drive
/// (spec/design/extensibility.md §8.1). A call is a host-function node ([`RExpr::HostFunc`]: a call,
/// a host operator or a registered scalar cast), with its function, or an element-wise array cast
/// through a registered cast's function ([`RExpr::ArrayCast`] with [`HostElemCast::Call`]), with that
/// function: the cast calls it on every element, so every rule that reads calls reads it
/// (host-types.md §5.2).
fn walk_host_calls(node: &RExpr, visit: &mut dyn FnMut(&RExpr, usize) -> Result<()>) -> Result<()> {
    if let Some(k) = node.kreg() {
        visit(node, k.func)?;
    }
    match node {
        RExpr::HostFunc { id, .. } => visit(node, *id)?,
        RExpr::ArrayCast {
            host: Some(HostElemCast::Call(func)),
            ..
        } => visit(node, *func)?,
        _ => {}
    }
    for child in estimator_expression_children(node) {
        walk_host_calls(child, visit)?;
    }
    Ok(())
}

/// Whether a resolved expression calls a host function anywhere, by [`walk_host_calls`].
pub(crate) fn rexpr_calls_host(node: &RExpr) -> bool {
    let mut found = false;
    let _ = walk_host_calls(node, &mut |n, _| {
        found |= !n.file_def_call();
        Ok(())
    });
    found
}

/// Whether a resolved expression calls a host function's callback anywhere: [`rexpr_calls_host`]
/// but for a function naming an engine kernel, whose call runs as the built-in does (no batched
/// kernel to feed; engine_kernel.rs).
pub(crate) fn rexpr_calls_host_callback(node: &RExpr) -> bool {
    let mut found = false;
    let _ = walk_host_calls(node, &mut |n, _| {
        found |= !n.file_def_call() && n.kreg().is_none();
        Ok(())
    });
    found
}

/// Names a host call [`walk_host_calls`] visited, for a message: the call's text (a function's name,
/// an operator's symbol), or the cast function's name for an element-wise cast.
fn host_call_text<'a>(node: &'a RExpr, hf: &'a crate::extension::HostFunction) -> &'a str {
    if let Some(k) = node.kreg() {
        return &k.label;
    }
    match node {
        RExpr::HostFunc { name, .. } => name,
        _ => &hf.name,
    }
}

/// Record every route by which a stored expression selects a function.
fn binding_role(node: &RExpr) -> &str {
    if let Some(k) = node.kreg() {
        return match k.role {
            HostCallRole::Named => "",
            HostCallRole::Cast => crate::catalog::CAST_ROLE,
            HostCallRole::Operator => &k.label,
        };
    }
    match node {
        RExpr::HostFunc { op: Some(o), .. } => &o.symbol,
        RExpr::HostFunc { cast: true, .. } | RExpr::ArrayCast { .. } => crate::catalog::CAST_ROLE,
        _ => "",
    }
}

/// The shared walk behind [`collect_index_host_deps`] / [`collect_check_host_deps`]: it admits each
/// host call (`require_immutable` only for an index) and appends one dependency per distinct
/// `(name, arg types)` signature to `out`.
fn collect_host_deps(
    node: &RExpr,
    reg: &crate::extension::ExtensionRegistry,
    require_immutable: bool,
    site: &str,
    out: &mut Vec<HostFuncDep>,
) -> Result<()> {
    walk_host_calls(node, &mut |n, id| {
        let hf = reg.function(id);
        let name = host_call_text(n, hf);
        if require_immutable && hf.volatility != crate::extension::Volatility::Immutable {
            return Err(EngineError::new(
                SqlState::InvalidObjectDefinition,
                format!("host function {name} in {site} must be IMMUTABLE"),
            ));
        }
        if hf.cast_kernel {
            // A cast computed directly by a kernel: the kernel is public API (kernels.toml), so the
            // expression records no dependency on it.
            return Ok(());
        }
        push_host_dep(reg, hf, name, binding_role(n), site, out)
    })
}

/// Add a role to a recorded binding or record it for the first time. A host function
/// without a component identity cannot be recorded (`42P17`, naming it `name` in `site`).
fn push_host_dep(
    reg: &crate::extension::ExtensionRegistry,
    hf: &crate::extension::HostFunction,
    name: &str,
    role: &str,
    site: &str,
    out: &mut Vec<HostFuncDep>,
) -> Result<()> {
    if let Some(dep) = out.iter_mut().find(|d| dep_sig_matches(d, hf)) {
        if let Err(i) = dep.roles.binary_search_by(|s| s.as_str().cmp(role)) {
            dep.roles.insert(i, role.to_string());
        }
        return Ok(());
    }
    let roles = vec![role.to_string()];
    if let Some(d) = &hf.def {
        // SQL definitions can have catalog types in their signatures. Use their
        // canonical spellings for all slots, including concrete scalars.
        out.push(HostFuncDep {
            file: true,
            roles,
            name: d.name.clone(),
            arg_types: vec![no_sig(); d.params.len()],
            arg_spellings: d.params.iter().map(|p| p.ty.clone()).collect(),
            result: no_sig(),
            result_spelling: d.result.clone(),
            component_id: d.kernel.clone(),
            semantic_version: d.version,
        });
        return Ok(());
    }
    let Some(component_id) = hf.component_id.clone() else {
        return Err(EngineError::new(
            SqlState::InvalidObjectDefinition,
            format!("host function {name} used in {site} must declare a component identity"),
        ));
    };
    let (arg_spellings, result_spelling) = match &hf.generic {
        Some(g) => g.dep_spellings(),
        None => (Vec::new(), String::new()),
    };
    out.push(HostFuncDep {
        file: false,
        roles,
        name: hf.name.clone(),
        arg_types: hf.arg_types.iter().map(|t| reg.persisted_sig(t)).collect(),
        arg_spellings,
        result: reg.persisted_sig(&hf.result),
        result_spelling,
        component_id,
        semantic_version: hf.semantic_version,
    });
    Ok(())
}

/// The text of the first host call in `node` whose current registration matches none of `deps`.
pub(crate) fn first_stale_host_call(
    node: &RExpr,
    reg: &crate::extension::ExtensionRegistry,
    deps: &[HostFuncDep],
) -> Option<String> {
    let mut stale = None;
    let _ = walk_host_calls(node, &mut |n, id| {
        let hf = reg.function(id);
        if stale.is_none() && !host_dep_matches(hf, deps) {
            stale = Some(host_call_text(n, hf).to_string());
        }
        Ok(())
    });
    stale
}

/// Verify a resolved index key / predicate expression's host-function references still match the
/// dependencies persisted with the index (spec/design/extensibility.md §8.1/§11, delivery step 4) —
/// the reopen soundness check. Called on every per-statement re-resolution: if the current registry
/// supplies a *different* `component_id` or a *bumped* `semantic_version` for a signature the index
/// depends on, the stored keys are stale, so this returns `XX002`, which the **read** path swallows
/// (`resolve_index(...).ok()?` → the planner skips the index, a correct heap scan) and a **write**
/// propagates (the table is read-only until a rebuild). A *missing* function is caught earlier by
/// resolution itself (`42883`). Plain column indexes without predicates need no expression walk.
fn verify_index_host_deps(
    node: &RExpr,
    reg: &crate::extension::ExtensionRegistry,
    deps: &[HostFuncDep],
) -> Result<()> {
    walk_host_calls(node, &mut |n, id| {
        let hf = reg.function(id);
        if host_dep_matches(hf, deps) {
            return Ok(());
        }
        let name = host_call_text(n, hf);
        Err(EngineError::new(
            // XX002 — the graded "a versioned dependency no longer matches" reopen verdict, shared
            // with the collation version-skew case (extensibility.md §11/§15).
            SqlState::CollationVersionMismatch,
            format!(
                "index depends on host function {name} whose registered component/version no \
                     longer matches the file; the index is unusable until it is rebuilt"
            ),
        ))
    })
}

/// Whether `node` reads a column of `table` whose collation `unavailable` reports (the integrity
/// check's `missing_loaded_data`, spec/design/integrity-check.md §3.5).
fn reads_unavailable_collation(
    node: &RExpr,
    table: &Table,
    unavailable: &dyn Fn(Option<&str>) -> bool,
) -> bool {
    if let RExpr::Column(i) = node
        && table
            .columns
            .get(*i)
            .is_some_and(|c| unavailable(c.collation.as_deref()))
    {
        return true;
    }
    estimator_expression_children(node)
        .into_iter()
        .any(|child| reads_unavailable_collation(child, table, unavailable))
}

/// Why the integrity check cannot derive an index's entries in this binary and environment
/// (spec/design/integrity-check.md §3.5), in skip precedence.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum IndexDeriveSkip {
    /// A key expression or the predicate did not parse (`XX003`).
    Unparsable,
    /// A host function is not registered at the component and version the index pinned.
    HostFunction,
    /// A time zone or collation is not loaded at the version the index pinned (`XX002`).
    LoadedData,
    /// A GiST index is over a host type whose operator class this environment does not provide.
    HostType,
}

/// [`verify_index_host_deps`] for a `CHECK` (spec/design/extensibility.md §7.1.2): every host call
/// the resolved check makes must match a dependency persisted with it, else `XX002`. Unlike an index
/// there is no read-side fallback to take — only a statement that evaluates the check resolves it. A
/// check that persisted no dependency but now resolves to a host function fails the same way.
fn verify_check_host_deps(
    check_name: &str,
    node: &RExpr,
    reg: &crate::extension::ExtensionRegistry,
    deps: &[HostFuncDep],
) -> Result<()> {
    match stale_host_call(node, reg, deps) {
        None => Ok(()),
        Some(name) => Err(EngineError::new(
            SqlState::CollationVersionMismatch,
            format!(
                "check constraint {check_name} depends on host function {name} whose registered \
                     component/version no longer matches the file; the constraint must be re-added"
            ),
        )),
    }
}

/// The shared walk of [`verify_check_host_deps`] and its kin (a domain check, a stored generated
/// column — builtin-registration.md §7 step 7a): the text of the first host call of `node` that no
/// dependency of `deps` matches, `None` when every one does (each caller's `XX002` names it).
pub(crate) fn stale_host_call(
    node: &RExpr,
    reg: &crate::extension::ExtensionRegistry,
    deps: &[HostFuncDep],
) -> Option<String> {
    let mut call = None;
    let _ = walk_host_calls(node, &mut |n, id| {
        let hf = reg.function(id);
        if host_dep_matches(hf, deps) {
            return Ok(());
        }
        call = Some(host_call_text(n, hf).to_string());
        // Ends the walk early; the error itself is discarded.
        Err(EngineError::new(SqlState::CollationVersionMismatch, ""))
    });
    call
}

/// A stale recorded dependency. A missing or changed function takes precedence over a stale
/// concrete type anywhere in the list (integrity-check.md §3.5). A statement that
/// keeps stored values computed under `deps` and re-records them (`ALTER COLUMN … TYPE` of a stored
/// generated column, builtin-registration.md §7 step 7a) checks it first, so re-recording never
/// stamps stale values as current.
pub(crate) fn stale_host_dep<'a>(
    reg: &crate::extension::ExtensionRegistry,
    deps: &'a [HostFuncDep],
) -> Option<(&'a str, IndexDeriveSkip)> {
    let mut stale_type = None;
    for dep in deps {
        let f = reg.resolve_dep(dep).map(|id| reg.function(id));
        let Some(f) = f.filter(|f| host_dep_matches(f, std::slice::from_ref(dep))) else {
            return Some((&dep.name, IndexDeriveSkip::HostFunction));
        };
        if stale_type.is_none() && !reg.binding_types_current(dep, f) {
            stale_type = Some((dep.name.as_str(), IndexDeriveSkip::HostType));
        }
    }
    stale_type
}

/// A GiST index's host opclass dependencies (builtin-registration.md §7 step 7c): one per key column
/// whose type keys its own opclass, in key order. Empty for any other index, or a GiST index of none.
fn gist_opclass_deps<'a>(
    columns: &[Column],
    def: &IndexDef,
    mut names: impl Iterator<Item = Option<&'a str>>,
) -> Vec<crate::catalog::HostOpclassDep> {
    if def.kind == IndexKind::Gin {
        return gin_opclass_deps(columns, def);
    }
    if def.kind != IndexKind::Gist {
        return Vec::new();
    }
    let mut deps = Vec::new();
    for k in &def.keys {
        let name = names.next().flatten();
        let Type::Host(h) = k.gist_type(columns) else {
            continue;
        };
        if h.gist_scalar() || h.preloaded() {
            continue;
        }
        let Some(e) = h.entry.as_ref() else {
            continue;
        };
        let Some(g) = e.gist_named(name).filter(|g| g.usable()) else {
            continue;
        };
        deps.push(crate::catalog::HostOpclassDep {
            ty: SigType::of_entry(e),
            opclass: g.name.clone(),
            component_id: g.component_id.clone(),
            version: g.version,
        });
    }
    deps
}

/// A GIN index's host opclass dependencies (builtin-registration.md §7 step 7e): one per key column
/// of a host type that is not an array and registers a GIN opclass, in key order.
fn gin_opclass_deps(columns: &[Column], def: &IndexDef) -> Vec<crate::catalog::HostOpclassDep> {
    let mut deps = Vec::new();
    for k in &def.keys {
        let Some(ci) = k.as_column() else {
            continue;
        };
        let Type::Host(h) = &columns[ci].ty else {
            continue;
        };
        let Some(e) = h.entry.as_ref().filter(|e| e.unavailable.is_none()) else {
            continue;
        };
        let Some(g) = e.gin.as_ref() else {
            continue;
        };
        deps.push(crate::catalog::HostOpclassDep {
            ty: SigType::of_entry(e),
            opclass: g.name.clone(),
            component_id: g.component_id.clone(),
            version: g.version,
        });
    }
    deps
}

/// The first of an index's recorded host opclasses that is no longer the one its key column's
/// type registers, if any.
fn stale_opclass_dep<'a>(
    columns: &[Column],
    def: &'a IndexDef,
) -> Option<&'a crate::catalog::HostOpclassDep> {
    if def.opclass_deps.is_empty() {
        return None;
    }
    let cur = gist_opclass_deps(columns, def, def.gist_key_names(columns));
    def.opclass_deps
        .iter()
        .enumerate()
        .find(|(i, dep)| cur.get(*i) != Some(dep))
        .map(|(_, dep)| dep)
}

/// Whether an index's recorded host opclasses are still the ones its key columns' types register
/// ([`verify_opclass_deps`] without the error).
pub(crate) fn opclass_deps_current(columns: &[Column], def: &IndexDef) -> bool {
    stale_opclass_dep(columns, def).is_none()
}

/// Check a GiST index's recorded host opclasses against the ones its key columns' types now register
/// (builtin-registration.md §7 step 7c): another name, component identity or version, or none, is
/// `XX002` — the read path skips the index, a write that maintains it is refused, and REINDEX
/// re-records them. A no-op for an index that records none.
pub(crate) fn verify_opclass_deps(table: &Table, def: &IndexDef) -> Result<()> {
    let Some(dep) = stale_opclass_dep(&table.columns, def) else {
        return Ok(());
    };
    Err(EngineError::new(
        SqlState::CollationVersionMismatch,
        format!(
            "index {} depends on {} operator class {} of type {} whose registered \
             component/version no longer matches the file; the index is unusable until it is \
             rebuilt",
            def.name,
            if def.kind == IndexKind::Gin {
                "GIN"
            } else {
                "GiST"
            },
            dep.opclass,
            dep.ty.canonical_name()
        ),
    ))
}

/// Whether a resolved host function's current registration matches one of `deps` by signature,
/// component identity, and semantic version.
fn host_dep_matches(hf: &crate::extension::HostFunction, deps: &[HostFuncDep]) -> bool {
    if hf.cast_kernel {
        return true; // a kernel cast records no dependency (collect_host_deps)
    }
    deps.iter().any(|d| {
        if !dep_sig_matches(d, hf) {
            return false;
        }
        if let Some(def) = &hf.def {
            return hf.unavailable.is_none()
                && def.result == d.result_spelling
                && def.kernel == d.component_id
                && def.version == d.semantic_version;
        }
        if hf.component_id.as_deref() != Some(d.component_id.as_str())
            || hf.semantic_version != d.semantic_version
        {
            return false;
        }
        if let Some(g) = &hf.generic
            && !matches!(&g.rule, GenResultRule::Fixed(s) if s.concrete_scalar())
        {
            return g.rule.spelling() == d.result_spelling;
        }
        d.result_spelling.is_empty() && d.result == hf.result
    })
}

/// A foreign key never crosses between the session-local temp domain and the main database
/// (spec/design/temp-tables.md §8): PostgreSQL's ATAddForeignKeyConstraint persistence rule, 42P16,
/// checked once the parent resolves.
fn check_fk_persistence(child_temp: bool, parent_temp: bool) -> Result<()> {
    if child_temp && !parent_temp {
        return Err(EngineError::new(
            SqlState::InvalidTableDefinition,
            "constraints on temporary tables may reference only temporary tables",
        ));
    }
    if !child_temp && parent_temp {
        return Err(EngineError::new(
            SqlState::InvalidTableDefinition,
            "constraints on permanent tables may reference only permanent tables",
        ));
    }
    Ok(())
}

/// Whether a REFERENCES database qualifier names the child's own domain — the condition under
/// which a parent spelled with the child's name is a self-reference (bare, or `temp.` for a temp
/// child, `main.` for a persistent one; an attachment never is).
fn fk_qualifier_in_scope(q: Option<&str>, child_temp: bool) -> bool {
    match q {
        None => true,
        Some(q) => q == if child_temp { "temp" } else { "main" },
    }
}

impl Engine {
    /// Resolve a FOREIGN KEY parent name (constraints.md §6.2 step 2). A bare name takes the
    /// temp-first resolution walk; a `main.` / `temp.` qualifier pins the implicit scope, so the
    /// name is looked up in that one scope alone (attached-databases.md §4 — a validation gate,
    /// since preclude-overlaps keeps a name in one scope); an attachment qualifier is a
    /// cross-database foreign key, which §8 forbids (0A000); any other qualifier is 42P01 "not
    /// attached". A found parent reports its domain for the caller's 42P16 persistence check; a
    /// missing one is `fk_parent_missing` against the queried scope (a view there is 42809).
    pub(crate) fn lkp_fk_parent(&self, q: Option<&str>, name: &str) -> Result<(&Table, bool)> {
        match q {
            None => {
                if let Some(t) = self.temp_read_snap().table(name) {
                    return Ok((t, true));
                }
                if let Some(t) = self.read_snap().table(name) {
                    reject_matview_parent(self.read_snap(), name)?;
                    return Ok((t, false));
                }
                Err(fk_parent_missing(self.read_snap(), name))
            }
            Some("temp") => match self.temp_read_snap().table(name) {
                Some(t) => Ok((t, true)),
                None => Err(fk_parent_missing(self.temp_read_snap(), name)),
            },
            Some("main") => match self.read_snap().table(name) {
                Some(t) => {
                    reject_matview_parent(self.read_snap(), name)?;
                    Ok((t, false))
                }
                None => Err(fk_parent_missing(self.read_snap(), name)),
            },
            Some(q) => {
                if self.attach_read_snap(q).is_none() {
                    return Err(EngineError::new(
                        SqlState::UndefinedTable,
                        format!("database \"{q}\" is not attached"),
                    ));
                }
                Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "a foreign key may not reference a table in another database",
                ))
            }
        }
    }
}

/// A materialized view's table half is not a FOREIGN KEY parent (materialized-views.md §6, 42809).
fn reject_matview_parent(snap: &Snapshot, name: &str) -> Result<()> {
    if snap.matview(name).is_some() {
        return Err(EngineError::new(
            SqlState::WrongObjectType,
            format!("referenced relation \"{name}\" is not a table"),
        ));
    }
    Ok(())
}

/// The error for a FOREIGN KEY parent that is not a table of the parent's database: a view is the
/// wrong object kind (42809, views.md §2); any other name is missing (42P01).
fn fk_parent_missing(snap: &Snapshot, name: &str) -> EngineError {
    if snap.view(name).is_some() {
        return EngineError::new(
            SqlState::WrongObjectType,
            format!("referenced relation \"{name}\" is not a table"),
        );
    }
    EngineError::new(
        SqlState::UndefinedTable,
        format!("table does not exist: {name}"),
    )
}

/// PostgreSQL's `ConstraintNameExists` for a derived name's collision walk (constraints.md §6.7):
/// whether a table of the database domain `snap` — the main database, the session's temp domain, or
/// one attachment, each its own schema — holds a constraint named `name`. `skip` is the table being
/// created or altered, whose in-progress definition the caller checks itself; every other table is
/// read as the statement found it.
fn schema_constraint_name_taken(snap: &Snapshot, skip: &str, name: &str) -> bool {
    snap.tables
        .iter()
        .any(|(key, t)| key != skip && constraint_name_taken(t, name))
}

fn constraint_name_taken(t: &Table, name: &str) -> bool {
    t.checks.iter().any(|c| c.name == name)
        || t.indexes
            .iter()
            .any(|i| i.is_unique_constraint() && i.name == name)
        || t.foreign_keys.iter().any(|f| f.name == name)
        || t.exclusions.iter().any(|e| e.name == name)
}

/// Resolve the access method of an EXCLUDE definition (spec/design/gist.md §7/§7.2): no `USING` or
/// `USING btree` is the ordered B-tree (PostgreSQL's default access method), `USING gist` the GiST
/// index. `gin` exists but cannot enforce an exclusion (`0A000`, PostgreSQL's "does not support
/// exclusion constraints"); any other method name does not exist (`42704`, as for CREATE INDEX).
fn exclusion_method(using: Option<&str>) -> Result<IndexKind> {
    match using {
        None | Some("btree") => Ok(IndexKind::Btree),
        Some("gist") => Ok(IndexKind::Gist),
        Some("gin") => Err(EngineError::new(
            SqlState::FeatureNotSupported,
            "access method gin does not support exclusion constraints".to_string(),
        )),
        Some(other) => Err(EngineError::new(
            SqlState::UndefinedObject,
            format!("access method does not exist: {other}"),
        )),
    }
}

impl Engine {
    /// Resolve the parts of an EXCLUDE definition that are independent of naming: the access
    /// method, the element columns, and their operators. CREATE TABLE and ALTER TABLE share this
    /// path so their operator/opclass and duplicate-column gates cannot drift (spec/design/gist.md
    /// §7). Under `btree` (§7.2) every column needs a key-encodable type (the CREATE INDEX gate) and
    /// every operator must be `=` — the only commutative btree operator (`42809` otherwise, as in
    /// PostgreSQL). Under `gist` the operators are `&&` (range) and `=` (fixed-width scalar).
    fn resolve_exclusion_definition(
        &self,
        table: &Table,
        using: Option<&str>,
        elements: &[crate::ast::ExcludeElementDef],
    ) -> Result<(IndexKind, Vec<usize>, Vec<ExclusionElement>)> {
        let method = exclusion_method(using)?;
        let mut columns = Vec::with_capacity(elements.len());
        let mut resolved = Vec::with_capacity(elements.len());
        for el in elements {
            let (column_name, operator) = (&el.column, &el.op);
            let column = table
                .columns
                .iter()
                .position(|c| c.name == *column_name)
                .ok_or_else(|| {
                    EngineError::new(
                        SqlState::UndefinedColumn,
                        format!("column {column_name} named in key does not exist"),
                    )
                })?;
            // A repeated column is harmless to a btree exclusion (its backing ordered index admits a
            // repeated key column, as CREATE INDEX does — PostgreSQL accepts it); the GiST tuple bound
            // keeps the GX3 narrowing (42701).
            if method == IndexKind::Gist && columns.contains(&column) {
                return Err(EngineError::new(
                    SqlState::DuplicateColumn,
                    format!("column {column_name} appears twice in exclusion constraint"),
                ));
            }
            let ty = &table.columns[column].ty;
            // PostgreSQL resolves the opclass before the operator (host-types.md §7.3).
            if let Some(opclass) = &el.opclass
                && !crate::host_type::opclass_known(method, Some(ty), opclass)
            {
                return Err(EngineError::new(
                    SqlState::UndefinedObject,
                    format!(
                        "operator class \"{opclass}\" does not exist for access method \"{}\"",
                        if method == IndexKind::Gist {
                            "gist"
                        } else {
                            "btree"
                        }
                    ),
                ));
            }
            let op = if method == IndexKind::Btree {
                // The opclass first (PostgreSQL's ComputeIndexAttrs order), then the operator.
                self.check_index_column_type(IndexKind::Btree, ty)?;
                if operator != "=" {
                    return Err(EngineError::new(
                        SqlState::WrongObjectType,
                        format!(
                            "operator {operator} is not a commutative member of the btree operator family of {}",
                            ty.canonical_name()
                        ),
                    ));
                }
                ExclusionOp::Equal
            } else if let Type::Host(h) = ty
                && h.layout.gist
            {
                // A type with a GiST opclass of its own: any operator the opclass lists that is
                // its own commutator (builtin-registration.md §7 step 7d).
                self.host_exclusion_op(ty, operator, el.opclass.as_deref())?
            } else {
                gist_exclusion_op(ty, operator)?
            };
            columns.push(column);
            resolved.push(ExclusionElement { column, op });
        }
        Ok((method, columns, resolved))
    }

    /// The WITH operator of an EXCLUDE element over a column whose host type has a GiST opclass of
    /// its own (builtin-registration.md §7 step 7d), in PostgreSQL's ComputeIndexAttrs order: the
    /// operator over (type, type) — a registered host operator, or the type's own `=` (D8) — else
    /// `42883`; it must be its own commutator, else `42809`; and the opclass must list it, else
    /// `42809`.
    fn host_exclusion_op(
        &self,
        ty: &Type,
        operator: &str,
        class_name: Option<&str>,
    ) -> Result<ExclusionOp> {
        let Type::Host(h) = ty else {
            unreachable!("a host exclusion element is over a host type")
        };
        let Some(e) = h.entry.as_ref() else {
            return Err(EngineError::new(
                SqlState::UndefinedObject,
                format!("type {} does not exist", ty.canonical_name()),
            ));
        };
        if e.unavailable.is_some() {
            return Err(e.unavailable_err());
        }
        let sig = SigType::of_entry(e);
        let name = ty.canonical_name();
        let not_found = || {
            EngineError::new(
                SqlState::UndefinedFunction,
                format!("operator does not exist: {name} {operator} {name}"),
            )
        };
        if operator == "=" {
            if !e.comparable() {
                return Err(not_found());
            }
        } else {
            let Some(o) = self.host_exclusion_operator(&sig, operator) else {
                return Err(not_found());
            };
            if o.commutator.as_deref() != Some(operator) {
                return Err(EngineError::new(
                    SqlState::WrongObjectType,
                    format!("operator {operator}({name},{name}) is not commutative"),
                )
                .with_detail(Some(
                    "Only commutative operators can be used in exclusion constraints.".to_string(),
                )));
            }
        }
        let g = e.gist_named(class_name);
        if !g.is_some_and(|g| g.accelerates(operator, &GenSlot::exact(sig.clone()))) {
            let family = g.map(|g| g.name.as_str()).unwrap_or("");
            return Err(EngineError::new(
                SqlState::WrongObjectType,
                format!(
                    "operator {operator}({name},{name}) is not a member of operator family \"{family}\""
                ),
            )
            .with_detail(Some(
                "The exclusion operator must be related to the index operator class for the constraint."
                    .to_string(),
            )));
        }
        Ok(ExclusionOp::Host {
            symbol: operator.to_string(),
            right: sig,
        })
    }

    /// Re-resolve, after `ALTER COLUMN … TYPE`, each GiST exclusion element over a retyped column
    /// (its operator under the new type: a host opclass's own, or a built-in strategy) and the
    /// host-operator dependencies its backing index records, and re-record the host opclasses of
    /// every GiST index keying a retyped column.
    fn retype_gist_definitions(
        &self,
        table: &mut Table,
        retyped: &[bool],
        had_host_gist: impl Fn(usize) -> bool,
    ) -> Result<()> {
        let is_retyped = |ci: usize| retyped.get(ci).copied().unwrap_or(false);
        for def in &mut table.indexes {
            if !matches!(def.kind, IndexKind::Gist | IndexKind::Gin)
                || !def
                    .keys
                    .iter()
                    .any(|k| k.as_column().is_some_and(is_retyped))
            {
                continue;
            }
            if def.kind == IndexKind::Gin {
                def.opclass_deps = gin_opclass_deps(&table.columns, def);
                continue;
            }
            // Walk the old list in host-key order. An exclusion can also have been
            // added in this same ALTER after a type change, so use the operators it
            // actually resolved. Other indexes existed on the original columns.
            let exclusion = table.exclusions.iter().find(|ex| ex.index == def.name);
            let mut deps = def.opclass_deps.iter();
            let mut names = Vec::with_capacity(def.keys.len());
            for (i, key) in def.keys.iter().enumerate() {
                let ty = key.gist_type(&table.columns);
                let mut name = None;
                let host = match (exclusion, key) {
                    (Some(ex), _) => matches!(ex.elements[i].op, ExclusionOp::Host { .. }),
                    (None, IndexKey::Column(ci)) => had_host_gist(*ci),
                    (None, IndexKey::Expr(_)) => matches!(ty, Type::Host(h) if h.layout.gist),
                };
                if host && let Some(dep) = deps.next() {
                    // A default follows the new type. An alternative keeps its name.
                    let source = self.host_registry().result_entry(&dep.ty);
                    let default = source.as_ref().and_then(|e| e.gist.as_ref());
                    if !key.as_column().is_some_and(is_retyped)
                        || default.is_none_or(|g| g.name != dep.opclass)
                    {
                        require_gist_name(ty, &dep.opclass)?;
                        name = Some(dep.opclass.as_str());
                    }
                }
                names.push(name);
            }
            def.opclass_deps = gist_opclass_deps(&table.columns, def, names.into_iter());
        }
        for xi in 0..table.exclusions.len() {
            let Some(pos) = table
                .indexes
                .iter()
                .position(|ix| ix.name == table.exclusions[xi].index)
            else {
                continue;
            };
            if table.indexes[pos].kind != IndexKind::Gist
                || !table.exclusions[xi]
                    .elements
                    .iter()
                    .any(|el| is_retyped(el.column))
            {
                continue;
            }
            // All the key classes are refreshed together. Even a host element whose
            // type did not change must still support its exclusion operator.
            for (j, name) in table.indexes[pos]
                .gist_key_names(&table.columns)
                .enumerate()
            {
                let el = &table.exclusions[xi].elements[j];
                let column = el.column;
                let ty = &table.columns[column].ty;
                let op = match ty {
                    Type::Host(h) if h.layout.gist => {
                        self.host_exclusion_op(ty, el.symbol(), name)?
                    }
                    _ => gist_exclusion_op(ty, el.symbol())?,
                };
                table.exclusions[xi].elements[j] = ExclusionElement { column, op };
            }
            // An exclusion's keys are plain columns, so its predicate's functions and its
            // operators' are the whole list.
            let mut host_deps = Vec::new();
            let mut timezone_deps = TimeZoneDeps::default();
            if let Some(p) = &table.indexes[pos].predicate {
                if p.unparsed {
                    return Err(crate::catalog::unparsable_index_error(
                        &table.name,
                        &table.indexes[pos].name,
                    ));
                }
                let expr = p.expr.clone();
                self.admit_index_expr(
                    table,
                    &expr,
                    None,
                    self.host_registry(),
                    &mut host_deps,
                    &mut timezone_deps,
                )?;
            }
            self.exclusion_host_deps(table, &table.exclusions[xi].elements, &mut host_deps)?;
            sort_host_deps(&mut host_deps);
            table.indexes[pos].host_deps = host_deps;
        }
        Ok(())
    }

    /// The registered binary host operator `symbol` over (`sig`, `sig`), if any.
    fn host_exclusion_operator<'a>(
        &'a self,
        sig: &SigType,
        symbol: &'a str,
    ) -> Option<&'a crate::host_type::HostOperatorEntry> {
        self.host_registry()
            .hosts
            .operators_for(symbol)
            .find(|o| o.left.sig == *sig && o.right.sig == *sig)
    }

    /// Collect the host-function dependencies of an exclusion's host operators
    /// (builtin-registration.md §7 step 7d), which its backing index records beside its
    /// predicate's (the v31 list): one per distinct function, under the CHECK rule — a component
    /// identity (`42P17`), no volatility gate. The type's own `=` records nothing.
    pub(crate) fn exclusion_host_deps(
        &self,
        table: &Table,
        elements: &[ExclusionElement],
        out: &mut Vec<HostFuncDep>,
    ) -> Result<()> {
        let reg = self.host_registry();
        for el in elements {
            let ExclusionOp::Host { symbol, right } = &el.op else {
                continue;
            };
            if symbol == "=" {
                continue;
            }
            let Some(o) = self.host_exclusion_operator(right, symbol) else {
                let name = table.columns[el.column].ty.canonical_name();
                return Err(EngineError::new(
                    SqlState::UndefinedFunction,
                    format!("operator does not exist: {name} {symbol} {name}"),
                ));
            };
            let hf = reg.function(o.func);
            push_host_dep(reg, hf, &hf.name, symbol, "an exclusion constraint", out)?;
        }
        Ok(())
    }
}

/// The error for a type modifier on a database or host type: 0A000, as for a built-in type that
/// takes none (layout-classes.md §13.1).
fn user_type_typmod_err(name: &str) -> EngineError {
    EngineError::new(
        SqlState::FeatureNotSupported,
        format!("a type modifier is not supported for type {name}"),
    )
}

/// Resolve a stored class name before rebuilding a GiST index.
fn require_gist_name(ty: &Type, name: &str) -> Result<()> {
    if !crate::host_type::opclass_known(IndexKind::Gist, Some(ty), name) {
        return Err(EngineError::new(
            SqlState::UndefinedObject,
            format!(
                "operator class \"{name}\" for type {} does not exist for access method gist",
                ty.canonical_name()
            ),
        ));
    }
    Ok(())
}

/// The GiST `WITH` operator of one EXCLUDE element over a column of type `ty` (gist.md §7): `&&`
/// needs a range column (`range_ops`), `=` a fixed-width keyable scalar (the in-core `btree_gist`).
fn gist_exclusion_op(ty: &Type, operator: &str) -> Result<ExclusionOp> {
    if let Type::Host(_) = ty
        && operator != "&&"
        && operator != "="
    {
        // A type with its own GiST opclass takes `host_exclusion_op`. Without one, = takes the
        // scalar = opclass of the class and && is a non-range's 42704, as over the built-in type of
        // the class (layout-classes.md §13.1); another operator is not supported.
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            format!(
                "an exclusion constraint over {} is not supported yet",
                ty.canonical_name()
            ),
        ));
    }
    match operator {
        "&&" => {
            if ty.range_element().is_none() {
                return Err(EngineError::new(
                    SqlState::UndefinedObject,
                    format!(
                        "data type {} has no default operator class for access method gist that accepts operator &&",
                        ty.canonical_name()
                    ),
                ));
            }
            Ok(ExclusionOp::Overlaps)
        }
        "=" => {
            if is_gist_scalar_type(ty) {
                Ok(ExclusionOp::Equal)
            } else if is_gist_deferred_scalar_type(ty) {
                Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    format!(
                        "an exclusion constraint with = over {} is not supported yet",
                        ty.canonical_name()
                    ),
                ))
            } else {
                Err(EngineError::new(
                    SqlState::UndefinedObject,
                    format!(
                        "data type {} has no default operator class for access method gist",
                        ty.canonical_name()
                    ),
                ))
            }
        }
        other => Err(EngineError::new(
            SqlState::FeatureNotSupported,
            format!("exclusion constraint operator {other} is not supported yet"),
        )),
    }
}

/// Where an identity column's owned sequence lives during an `ALTER TABLE` action list
/// (alter.md §2.8): pending (created by an earlier ADD COLUMN / ADD IDENTITY action of the same
/// statement) or already in the catalog under `key`.
enum IdentitySeqSlot {
    Pending(usize),
    Existing(String),
}

/// Locate identity column `ci`'s owned sequence. The column's synthesized `nextval('<seq>')`
/// default names it, which tells the identity sequence apart from a leftover `serial` sequence the
/// same column may still own after `DROP DEFAULT`. `old_ci` is the column's pre-statement ordinal
/// (`None` for a column added by this statement).
fn identity_sequence_slot(
    snap: &Snapshot,
    original_name: &str,
    table: &Table,
    ci: usize,
    old_ci: Option<usize>,
    pending: &[SequenceDef],
    dropped: &std::collections::HashSet<String>,
) -> IdentitySeqSlot {
    // The default is `nextval ( '<seq>' )`, possibly wrapped in the CAST an earlier
    // `ALTER COLUMN … TYPE` added; the quoted name inside the call identifies the sequence.
    let default_text = table.columns[ci]
        .default_expr
        .as_ref()
        .map_or("", |d| d.expr_text.as_str());
    let names_it = |name: &str| default_text.contains(nextval_default_text(name).as_str());
    let pending_owned = |seq: &SequenceDef| {
        seq.owned_by
            .as_ref()
            .is_some_and(|o| o.table == table.name && usize::from(o.column) == ci)
    };
    if let Some(si) = pending
        .iter()
        .position(|seq| pending_owned(seq) && names_it(&seq.name))
        .or_else(|| pending.iter().position(pending_owned))
    {
        return IdentitySeqSlot::Pending(si);
    }
    let old_ci = old_ci.expect("an added identity column has a pending sequence");
    let owned: Vec<String> = snap
        .sequences_owned_by(original_name)
        .into_iter()
        .filter(|key| {
            !dropped.contains(key)
                && snap.sequence(key).is_some_and(|seq| {
                    seq.owned_by
                        .as_ref()
                        .is_some_and(|o| usize::from(o.column) == old_ci)
                })
        })
        .collect();
    let key = owned
        .iter()
        .find(|key| names_it(key))
        .or(owned.first())
        .cloned()
        .expect("identity column has an owned sequence");
    IdentitySeqSlot::Existing(key)
}

/// 55000 for an identity alteration of a column that is not an identity column (PostgreSQL's
/// `ATExecSetIdentity` / `ATExecDropIdentity`).
fn not_identity_column(table: &Table, ci: usize) -> EngineError {
    EngineError::new(
        SqlState::ObjectNotInPrerequisiteState,
        format!(
            "column \"{}\" of relation \"{}\" is not an identity column",
            table.columns[ci].name, table.name
        ),
    )
}

/// Retype an IDENTITY-owned sequence with PostgreSQL's `ALTER SEQUENCE AS` rules: bounds equal to
/// the old type defaults become the new defaults, explicit bounds are preserved, and the start +
/// current value must fit the new type and resulting bounds.
fn retype_identity_sequence(
    existing: &SequenceDef,
    old_type: SeqDataType,
    new_type: SeqDataType,
) -> Result<SequenceDef> {
    let mut def = existing.clone();
    let (old_min, old_max) = old_type.default_bounds(def.increment);
    let (new_min, new_max) = new_type.default_bounds(def.increment);
    if def.min_value == old_min {
        def.min_value = new_min;
    }
    if def.max_value == old_max {
        def.max_value = new_max;
    }
    let (type_min, type_max) = new_type.range();
    if def.max_value > type_max {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            format!(
                "MAXVALUE ({}) is out of range for sequence data type {}",
                def.max_value,
                new_type.pg_name()
            ),
        ));
    }
    if def.min_value < type_min {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            format!(
                "MINVALUE ({}) is out of range for sequence data type {}",
                def.min_value,
                new_type.pg_name()
            ),
        ));
    }
    if def.min_value >= def.max_value {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            format!(
                "MINVALUE ({}) must be less than MAXVALUE ({})",
                def.min_value, def.max_value
            ),
        ));
    }
    seq_bound_check_start(def.start, def.min_value, def.max_value)?;
    seq_bound_check_last(def.last_value, def.min_value, def.max_value)?;
    Ok(def)
}

impl Engine {
    /// Whether a resolved column [`Type`] is **key-encodable** — usable as a `PRIMARY KEY` / ordered
    /// secondary index / `UNIQUE` member (spec/design/encoding.md §2). The keyable scalars
    /// ([`is_keyable_scalar`]), the `range` container, a scalar-element `array`
    /// ([`is_array_keyable`]), or a **composite** whose fields are ALL keyable (recursive, §2.15 —
    /// resolved against the current snapshot's type catalog; an `array`-of-composite field makes it
    /// unkeyable). The single gate every PK / UNIQUE / CREATE INDEX site calls.
    pub(crate) fn type_is_keyable(&self, ty: &Type) -> bool {
        is_keyable_scalar(ty)
            || ty.is_range()
            || ty.is_enum()
            // A host type keys as its body's bytea key (host-types.md §1) or its custom key; a
            // non-comparable one has none (§2.3), nor yet does the jsonb class.
            || host_type_keyable(ty)
            || is_array_keyable(ty)
            || (ty.is_composite() && self.read_snap().resolve_col_type(ty).keyable())
    }

    /// Validate a partial index's `WHERE predicate` (spec/design/indexes.md §9) — shared by
    /// `CREATE INDEX … WHERE` and the partial `EXCLUDE … WHERE (predicate)` (gist.md §7.1) so the
    /// two cannot drift: a subquery is `0A000` and a bind parameter `42P02` (structural pre-walk);
    /// an aggregate `42803`, a window `42P20`, a non-boolean `42804` (the Forbidden-context boolean
    /// resolve); a non-immutable dependency `42P17` (index-dependencies.md). Host-function and
    /// time-zone dependencies accumulate into `host_deps` / `timezone_deps`. Returns the stored form
    /// (the canonical text + the unresolved AST, re-resolved per statement).
    pub(crate) fn resolve_index_predicate(
        &self,
        table: &Table,
        pred: &crate::ast::IndexPredicate,
        host_deps: &mut Vec<HostFuncDep>,
        timezone_deps: &mut TimeZoneDeps,
    ) -> Result<IndexKeyExpr> {
        self.admit_index_expr(
            table,
            &pred.expr,
            None,
            self.host_registry(),
            host_deps,
            timezone_deps,
        )?;
        Ok(IndexKeyExpr {
            expr_text: pred.text.clone(),
            expr: pred.expr.clone(),
            gist_type: None,
            unparsed: false,
        })
    }

    /// The `CREATE INDEX` column-type gate for one index kind (indexes.md §1, gin.md §3, gist.md §6):
    /// an ordered index needs a key-encodable type (`0A000`), GIN and GiST an operator class for the
    /// type (`42704` for none, `0A000` for a deferred one). `ALTER COLUMN … TYPE` re-applies it to
    /// every surviving index on a retyped column (alter.md §3.3).
    pub(crate) fn check_index_column_type(&self, kind: IndexKind, ty: &Type) -> Result<()> {
        match kind {
            IndexKind::Btree => {
                if !self.type_is_keyable(ty) {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!(
                            "a {} index column is not supported yet",
                            ty.canonical_name()
                        ),
                    ));
                }
            }
            IndexKind::Gin => {
                // GIN needs an operator class for the column type (gin.md §3): `jsonb_ops` for a
                // jsonb column (§2.1); `array_ops` for an array whose element is admitted
                // (gin_element_admitted — every key scalar, an enum, a keyable
                // composite, jsonb), else 0A000; a `json[]` has no element comparison (42883). Any
                // other type has no GIN operator class (42704).
                if ty.is_jsonb() {
                    return Ok(());
                }
                if let Type::Host(h) = ty
                    && h.entry.as_ref().is_some_and(|e| e.carries_class())
                    && h.layout.class() == crate::layout_gen::LayoutClass::Jsonb
                {
                    // A jsonb-class host type: jsonb_ops is jsonb's, bound to jsonb's operators,
                    // which no host type shares (builtin-registration.md §7 step 6c item 6d) — not
                    // yet a GIN column.
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!(
                            "a gin index on {} is not supported yet",
                            ty.canonical_name()
                        ),
                    ));
                }
                match ty.array_element() {
                    None => {
                        // A host type's own GIN opclass (builtin-registration.md §7 step 7e).
                        if let Type::Host(h) = ty
                            && let Some(e) = h.entry.as_ref()
                        {
                            if e.unavailable.is_some() {
                                return Err(e.unavailable_err());
                            }
                            if e.gin.is_some() {
                                return Ok(());
                            }
                        }
                        return Err(EngineError::new(
                            SqlState::UndefinedObject,
                            format!(
                                "data type {} has no default operator class for access method gin",
                                ty.canonical_name()
                            ),
                        ));
                    }
                    Some(elem) if !elem.equatable() => {
                        return Err(EngineError::new(
                            SqlState::UndefinedFunction,
                            format!(
                                "could not identify a comparison function for type {}",
                                elem.canonical_name()
                            ),
                        ));
                    }
                    Some(elem)
                        if !gin_element_admitted(&self.read_snap().resolve_col_type(elem)) =>
                    {
                        return Err(EngineError::new(
                            SqlState::FeatureNotSupported,
                            format!(
                                "a gin index on {} is not supported yet",
                                ty.canonical_name()
                            ),
                        ));
                    }
                    Some(_) => {}
                }
            }
            IndexKind::Gist => {
                // GiST opclasses (spec/design/gist.md §5/§6): `range_ops` over a range column,
                // or the in-core `btree_gist`-equivalent scalar `=` opclass over a FIXED-WIDTH
                // keyable scalar (integers / boolean / uuid / date / timestamp / timestamptz —
                // its bound is `[min, max]` over that type's order-preserving key encoding, all
                // pure byte comparison). A keyable-but-deferred scalar (text / bytea / decimal /
                // interval) is 0A000 — we will support it (the GIN element-staging precedent,
                // §11); any other type (float / json / array / composite / jsonpath) has no GiST
                // opclass at all — 42704 (PG's wording, the GIN-no-opclass precedent).
                // bytea (preloaded) is a deferred scalar like text: 0A000 below, not the host 42704.
                if let Type::Host(h) = ty
                    && !ty.is_bytea()
                {
                    // A host type is indexable when it registers a GiST opclass (host-types.md §7).
                    match &h.entry {
                        Some(e) if e.unavailable.is_some() => return Err(e.unavailable_err()),
                        Some(e) if e.gist.is_some() => return Ok(()),
                        // Without one, a type whose class has a constant key width takes the
                        // scalar `=` opclass (host-types.md §4, gist.md §6).
                        _ if h.gist_scalar() => return Ok(()),
                        // A decimal-class type is deferred as decimal is (builtin-registration.md
                        // §7 step 6c item 6d).
                        _ if is_gist_deferred_scalar_type(ty) => {
                            return Err(EngineError::new(
                                SqlState::FeatureNotSupported,
                                format!(
                                    "a gist index on {} is not supported yet",
                                    ty.canonical_name()
                                ),
                            ));
                        }
                        _ => {
                            return Err(EngineError::new(
                                SqlState::UndefinedObject,
                                format!(
                                    "data type {} has no default operator class for access method gist",
                                    ty.canonical_name()
                                ),
                            ));
                        }
                    }
                }
                if !ty.is_range() {
                    if is_gist_scalar_type(ty) {
                        // supported scalar `=` opclass — ok
                    } else if is_gist_deferred_scalar_type(ty) {
                        return Err(EngineError::new(
                            SqlState::FeatureNotSupported,
                            format!(
                                "a gist index on {} is not supported yet",
                                ty.canonical_name()
                            ),
                        ));
                    } else {
                        return Err(EngineError::new(
                            SqlState::UndefinedObject,
                            format!(
                                "data type {} has no default operator class for access method gist",
                                ty.canonical_name()
                            ),
                        ));
                    }
                }
            }
        }
        Ok(())
    }

    /// Dispatch one parsed statement to its executor. The autocommit transaction handling
    /// (capture / durable commit / rollback-on-error) lives in `execute_stmt_params`.
    pub(crate) fn dispatch_stmt(&mut self, stmt: Statement, params: &[Value]) -> Result<Outcome> {
        self.domain_plans.borrow_mut().clear();
        self.dispatch_stmt_cached(stmt, params, None, false)
    }

    /// `dispatch_stmt` with the private prepared-INSERT slot. Admission stays before cache lookup,
    /// so a hit cannot bypass lifetime or privilege gates (spec/design/api.md §2.4).
    pub(crate) fn dispatch_stmt_cached(
        &mut self,
        stmt: Statement,
        params: &[Value],
        insert_cache: Option<&std::cell::RefCell<Option<CachedInsert>>>,
        allow_insert_fill: bool,
    ) -> Result<Outcome> {
        // Lifetime budget admission (spec/design/session.md §5.4): once the session's cumulative cost
        // has reached `lifetime_max_cost`, every further statement is rejected `54P02` **before it can
        // accrue** — checked ahead of privileges/existence, so an exhausted session runs nothing. A
        // no-op when the budget is unlimited (the default). Transaction control (BEGIN/COMMIT/ROLLBACK)
        // never reaches dispatch (handled in `execute_stmt_params`), so an exhausted session can still
        // close out an open block.
        self.check_lifetime_admission()?;
        // Authorization (spec/design/session.md §5.3): enforce the session's privilege envelope
        // before the statement runs — DDL gated by `allow_ddl`, DML by per-table/per-function
        // privileges, all `42501`. Skipped on a fully-permissive session (the default), so the
        // common path pays nothing. The physical access-mode gate (`25006`) is checked earlier in
        // `execute_stmt_params`, so it wins when both apply.
        self.check_privileges(&stmt)?;
        // A statement that reads an unpopulated materialized view is 55000 before it runs
        // (materialized-views.md §4).
        self.check_matviews_populated(&stmt)?;
        let out = self.dispatch_stmt_body_cached(stmt, params, insert_cache, allow_insert_fill);
        // Publish each writer's root for the next statement only after
        // the complete statement succeeds (spec/design/gist.md §4.1).
        if out.is_ok() {
            self.refresh_gist_trees_if_dirty()?;
        }
        out
    }

    /// Route one parsed statement to its executor (the equivalent-serial `dispatchStmtBody`): the raw
    /// dispatch WITHOUT the lifetime/privilege admission and the GiST refresh that wrap it in
    /// [`Self::dispatch_stmt`]. Split out so `EXPLAIN ANALYZE` can execute its inner statement's body
    /// directly — the enclosing EXPLAIN handles both steps (spec/design/explain.md §3).
    pub(crate) fn dispatch_stmt_body(
        &mut self,
        stmt: Statement,
        params: &[Value],
    ) -> Result<Outcome> {
        self.dispatch_stmt_body_cached(stmt, params, None, false)
    }

    pub(crate) fn dispatch_stmt_body_cached(
        &mut self,
        stmt: Statement,
        params: &[Value],
        insert_cache: Option<&std::cell::RefCell<Option<CachedInsert>>>,
        allow_insert_fill: bool,
    ) -> Result<Outcome> {
        // The database a table-naming error concerns (spec/design/error-fields.md §12): the
        // statement's target qualifier, else the implicit scope. UPDATE and DELETE stamp their own
        // (they also run as writable-CTE children).
        let target_db = match &stmt {
            Statement::CreateTable(ct) if ct.temp => Some("temp".to_string()),
            Statement::CreateTable(ct) => ct.db.clone(),
            Statement::AlterTable(at) => at.db.clone(),
            Statement::CreateIndex(ci) => ci.db.clone(),
            Statement::Insert(ins) => ins.db.clone(),
            _ => None,
        };
        self.dispatch_stmt_target(stmt, params, insert_cache, allow_insert_fill)
            .map_err(|e| self.stamp_database(target_db.as_deref(), e))
    }

    fn dispatch_stmt_target(
        &mut self,
        stmt: Statement,
        params: &[Value],
        insert_cache: Option<&std::cell::RefCell<Option<CachedInsert>>>,
        allow_insert_fill: bool,
    ) -> Result<Outcome> {
        match stmt {
            Statement::Analyze(analyze) => {
                reject_params_for_ddl(params)?;
                self.execute_analyze(analyze)
            }
            // `CREATE TABLE … AS` runs a query, so its `$N` parameters bind like the query's
            // (spec/design/create-table-as.md §1); the column-definition form takes none.
            Statement::CreateTable(ct) if ct.as_query.is_some() => {
                self.execute_create_table_as(ct, params)
            }
            Statement::CreateTable(ct) => {
                reject_params_for_ddl(params)?;
                self.execute_create_table(ct)
            }
            Statement::DropTable(dt) => {
                reject_params_for_ddl(params)?;
                self.execute_drop_table(dt)
            }
            Statement::AlterTable(at) => {
                reject_params_for_ddl(params)?;
                self.execute_alter_table(at)
            }
            Statement::CreateIndex(ci) => {
                reject_params_for_ddl(params)?;
                self.execute_create_index(ci)
            }
            Statement::DropIndex(di) => {
                reject_params_for_ddl(params)?;
                self.execute_drop_index(di)
            }
            Statement::Reindex(rx) => {
                reject_params_for_ddl(params)?;
                self.execute_reindex(rx)
            }
            Statement::CreateType(ct) => {
                reject_params_for_ddl(params)?;
                self.execute_create_type(ct)
            }
            Statement::DropType(dt) => {
                reject_params_for_ddl(params)?;
                self.execute_drop_type(dt)
            }
            Statement::AlterType(at) => {
                reject_params_for_ddl(params)?;
                self.execute_alter_type(at)
            }
            Statement::CreateDomain(cd) => {
                reject_params_for_ddl(params)?;
                self.execute_create_domain(cd)
            }
            Statement::AlterDomain(ad) => {
                reject_params_for_ddl(params)?;
                self.execute_alter_domain(ad)
            }
            Statement::DropDomain(dd) => {
                reject_params_for_ddl(params)?;
                self.execute_drop_domain(dd)
            }
            Statement::CreateFunction(cf) => {
                reject_params_for_ddl(params)?;
                self.execute_create_function(cf)
            }
            Statement::DropFunction(df) => {
                reject_params_for_ddl(params)?;
                self.execute_drop_function(df)
            }
            Statement::AlterFunction(af) => {
                reject_params_for_ddl(params)?;
                self.execute_alter_function(af)
            }
            Statement::CreateOperator(_)
            | Statement::DropOperator(_)
            | Statement::CreateAggregate(_)
            | Statement::DropAggregate(_)
            | Statement::CreateCast(_)
            | Statement::DropCast(_) => {
                reject_params_for_ddl(params)?;
                self.execute_definition_stmt(stmt)
            }
            Statement::CreateSequence(cs) => {
                reject_params_for_ddl(params)?;
                self.execute_create_sequence(cs)
            }
            Statement::DropSequence(ds) => {
                reject_params_for_ddl(params)?;
                self.execute_drop_sequence(ds)
            }
            Statement::AlterSequence(als) => {
                reject_params_for_ddl(params)?;
                self.execute_alter_sequence(als)
            }
            Statement::CreateView(cv) if cv.materialized => {
                reject_params_for_ddl(params)?;
                self.execute_create_matview(cv)
            }
            Statement::CreateView(cv) => {
                reject_params_for_ddl(params)?;
                self.execute_create_view(cv)
            }
            Statement::RefreshMatView(rm) => {
                reject_params_for_ddl(params)?;
                self.execute_refresh_matview(rm)
            }
            Statement::DropView(dv) => {
                reject_params_for_ddl(params)?;
                self.execute_drop_view(dv)
            }
            Statement::AlterView(av) => {
                reject_params_for_ddl(params)?;
                self.execute_alter_view(av)
            }
            Statement::Insert(ins) => self.execute_insert_cached(
                ins,
                params,
                CteCtx::empty(),
                insert_cache,
                allow_insert_fill,
            ),
            Statement::Select(sel) => self.execute_select(sel, params),
            Statement::SetOp(so) => self.execute_set_op(so, params),
            Statement::With(wq) => self.execute_with(wq, params),
            Statement::Update(upd) => self.execute_update(upd, params, CteCtx::empty()),
            Statement::Delete(del) => self.execute_delete(del, params, CteCtx::empty()),
            Statement::Merge(m) => self.execute_merge(m, params, CteCtx::empty()),
            Statement::Truncate(t) => {
                reject_params_for_ddl(params)?;
                self.execute_truncate(t)
            }
            // EXPLAIN renders the inner statement's plan (spec/design/explain.md): plain EXPLAIN is
            // plan-only, EXPLAIN ANALYZE runs the inner and reports its actual cost + row count.
            Statement::Explain {
                analyze,
                verbose,
                costs,
                lane,
                inner,
            } => self.execute_explain(analyze, verbose, costs, lane, *inner, params),
            // Transaction control is handled by `execute_stmt_params` before dispatch.
            Statement::Begin { .. }
            | Statement::Commit
            | Statement::Rollback
            | Statement::Savepoint { .. } => {
                unreachable!("transaction control is handled before dispatch")
            }
        }
    }

    /// Whether CREATE TABLE's target name is already taken. The relation namespace is shared between
    /// tables and indexes (indexes.md §2), so a collision with either kind is the same 42P07 — PG's
    /// "relation" word. For a bare/main/temp target `relation_exists` is temp-aware
    /// (preclude-overlaps — temp-tables.md §3); an attachment target checks its OWN snapshot's
    /// namespace (each attached database is independent, attached-databases.md §3).
    /// The database domain (schema) a CREATE TABLE's new table joins, for the derived constraint
    /// name walk (constraints.md §6.7): the session's temp domain, an attachment, or main.
    fn create_table_domain(&self, target_temp: bool, attach_name: Option<&str>) -> &Snapshot {
        if target_temp {
            return self.temp_read_snap();
        }
        match attach_name {
            Some(attach) => self
                .attach_read_snap(attach)
                .expect("attachment resolved by the caller"),
            None => self.read_snap(),
        }
    }

    pub(crate) fn create_table_name_taken(&self, name: &str, attach_name: Option<&str>) -> bool {
        match attach_name {
            Some(attach) => {
                let as_snap = self
                    .attach_read_snap(attach)
                    .expect("attachment resolved by the caller");
                as_snap.table(name).is_some()
                    || as_snap.find_index(name).is_some()
                    || as_snap.view(name).is_some()
            }
            None => self.relation_exists(name),
        }
    }

    /// Analyze and run a CREATE TABLE: resolve each column's type name, enforce a
    /// single primary key across both forms (column-level and the table-level
    /// `PRIMARY KEY (a, b, …)` constraint — which is implicitly NOT NULL per member),
    /// reject duplicate table and column names, then register the table.
    /// Constraint checks mirror PostgreSQL's order (oracle-probed, constraints.md §3):
    /// a second primary key traps 42P16 before its members resolve; members resolve
    /// left to right (unknown 42703, repeated 42701); then the jed narrowings — the
    /// declaration-order rule and the per-member key-type gate — trap 0A000.
    pub(crate) fn execute_create_table(&mut self, ct: CreateTable) -> Result<Outcome> {
        self.create_table_with_columns(ct, None)
    }

    /// The database a CREATE TABLE writes into (attached-databases.md §3, Slice 1b): whether the new
    /// table is session-local temp, and the attachment it is created in (`None` for main / temp).
    /// `main`/`temp` fold into the implicit scope (main = bare persistent, temp = TEMP); a
    /// host-attached name routes the new table INTO that attachment's working snapshot (§6). TEMP
    /// with an explicit database is contradictory unless the database IS `temp` (42601); an unknown
    /// database is 42P01 and a read-only attachment 25006.
    pub(crate) fn create_table_target(&self, ct: &CreateTable) -> Result<(bool, Option<String>)> {
        let mut target_temp = ct.temp;
        let mut attach_name: Option<String> = None;
        if let Some(qual) = &ct.db {
            match qual.as_str() {
                "main" => {
                    if ct.temp {
                        return Err(EngineError::new(
                            SqlState::SyntaxError,
                            "cannot create a TEMP table in database \"main\"",
                        ));
                    }
                }
                "temp" => target_temp = true,
                other => {
                    if ct.temp {
                        return Err(EngineError::new(
                            SqlState::SyntaxError,
                            "cannot create a TEMP table in an attached database",
                        ));
                    }
                    let lname = other.to_string();
                    if self.attach_read_snap(&lname).is_none() {
                        return Err(EngineError::new(
                            SqlState::UndefinedTable,
                            format!("database \"{qual}\" is not attached"),
                        ));
                    }
                    // A DDL write to a READ-ONLY attachment is 25006 before any work (§4).
                    self.check_attachment_writable(ct.db.as_deref())?;
                    attach_name = Some(lname);
                }
            }
        }
        Ok((target_temp, attach_name))
    }

    /// CREATE TABLE over either column definitions (`prebuilt` is `None`) or the columns a
    /// `CREATE TABLE … AS` derived from its query (spec/design/create-table-as.md §3), which then
    /// skip the column-definition walk; everything after it — the target checks, the temp and
    /// attachment narrowings, and the registration — is shared.
    pub(crate) fn create_table_with_columns(
        &mut self,
        ct: CreateTable,
        prebuilt: Option<Vec<Column>>,
    ) -> Result<Outcome> {
        // A session-local temporary table (spec/design/temp-tables.md) is built exactly like a
        // persistent one but registered into the session temp snapshot at the end (§2), so it makes
        // zero file writes. The other temp narrowings (composite/collated columns, serial/IDENTITY)
        // are checked just before registration, once the columns are built.
        // Resolve the optional database qualifier (attached-databases.md §3, Slice 1b).
        let (target_temp, attach_name) = self.create_table_target(&ct)?;
        // The reservation is not a collision, so IF NOT EXISTS does not suppress it
        // (spec/design/introspection.md §4).
        check_reserved_name("table", &ct.name)?;
        // IF NOT EXISTS (grammar.md §13): a taken name is a no-op success, decided before any column
        // or constraint work (PostgreSQL's order) — so nothing in the definition is validated and
        // nothing is created (no owned `serial` sequence), and the working snapshot stays untouched.
        // The bare form keeps its 42P07 below, after the narrowings.
        if ct.if_not_exists && self.create_table_name_taken(&ct.name, attach_name.as_deref()) {
            return Ok(Outcome::Statement {
                cost: 0,
                rows_affected: None,
            });
        }
        // ON COMMIT belongs to temporary tables only — any clause, PRESERVE ROWS included, on a
        // persistent or attached table is 42P16, checked after the IF NOT EXISTS skip and before any
        // column work (PostgreSQL's DefineRelation order; temp-tables.md §5.1).
        if ct.on_commit.is_some() && !target_temp {
            return Err(EngineError::new(
                SqlState::InvalidTableDefinition,
                "ON COMMIT can only be used on temporary tables",
            ));
        }
        // Deferred narrowings on an attached-database table this slice (attached-databases.md §8), each a
        // clean 0A000 before any column work: FOREIGN KEY and EXCLUDE (their probe/backing structures
        // would need cross-scope catalog access this slice does not thread). Serial/IDENTITY and
        // composite/collated columns are checked just before registration, once the columns are built.
        if attach_name.is_some() {
            if !ct.foreign_keys.is_empty() {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "FOREIGN KEY on an attached-database table is not supported yet",
                ));
            }
            if !ct.excludes.is_empty() {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "an EXCLUDE constraint on an attached-database table is not supported yet",
                ));
            }
        }
        if self.create_table_name_taken(&ct.name, attach_name.as_deref()) {
            return Err(EngineError::new(
                SqlState::DuplicateTable,
                format!("relation already exists: {}", ct.name),
            ));
        }

        let mut columns = prebuilt.unwrap_or_else(|| Vec::with_capacity(ct.columns.len()));
        // The primary-key member ordinals in KEY order (constraints.md §3): the column-level
        // form is the one-member case; the table-level list below records its own order.
        let mut pk: Vec<usize> = Vec::new();
        let mut pk_seen = false;
        // The OWNED sequences a `serial` column desugars to (spec/design/sequences.md §12), collected
        // during the column walk and staged into the working snapshot only after the whole CREATE
        // TABLE validates — so a later failure (e.g. a bad CHECK) discards them with the statement.
        let mut pending_serials: Vec<SequenceDef> = Vec::new();
        for def in &ct.columns {
            if columns.iter().any(|c: &Column| c.name == def.name) {
                return Err(EngineError::new(
                    SqlState::DuplicateColumn,
                    format!("duplicate column name: {}", def.name),
                ));
            }
            // A `serial` / `bigserial` / `smallserial` pseudo-type (spec/design/sequences.md §12):
            // CREATE TABLE sugar for an integer column that is NOT NULL with a DEFAULT nextval(...)
            // backed by a newly-created OWNED sequence. The desugaring (the owned sequence + the
            // default + the NOT NULL force) happens in the default-classification block and the
            // column push below; here we only resolve the underlying integer type. `serial[]` is NOT
            // a serial column (it falls to the array branch as an unknown element type — §12.1).
            // A domain-typed column is its erased base plus the domain use (domain.md §2).
            let erased = self.read_snap().erase_decl(&def.type_name, &def.type_mod)?;
            let erased_def;
            let def = match &erased {
                Some(e) => {
                    erased_def = crate::ast::ColumnDef {
                        type_name: e.type_name.clone(),
                        type_mod: e.type_mod.clone(),
                        ..def.clone()
                    };
                    &erased_def
                }
                None => def,
            };
            let serial_kind = serial_pseudo_type(&def.type_name);
            // Resolve the column type: a built-in scalar, or a user-defined composite referenced by
            // name (spec/design/composite.md §3). An unknown name is 42704. A composite column
            // carries no typmod (the composite's fields carry their own); a type modifier written on
            // a composite column is rejected (0A000). A composite column is storable but never
            // keyable — the PK gate below rejects it 0A000 (§6).
            let mut temporal: Option<TemporalTypmod> = None;
            let (ty, decimal, varchar_len): (Type, Option<DecimalTypmod>, Option<u32>) =
                if let Some(sk) = serial_kind {
                    // A serial column takes no typmod (`serial(5)` is 42601) and no `[]` (handled by
                    // the array branch). Its type is the underlying integer; everything else below.
                    if def.type_mod.is_some() {
                        return Err(EngineError::new(
                            SqlState::SyntaxError,
                            format!("type modifier is not allowed for type {}", def.type_name),
                        ));
                    }
                    (Type::Scalar(sk), None, None)
                } else if let Some(base) = def.type_name.strip_suffix("[]") {
                    // An array column (spec/design/array.md §3). The element type is a scalar or a
                    // previously-defined composite (array-of-composite, §12 AC1 — `element_type_code`
                    // 14 + name); a nested-array element stays deferred (0A000). The declaration's
                    // typmod is the element's (`numeric(p,s)[]`, array.md §13).
                    let elem = match Type::builtin_named(base) {
                        Some(t) => t,
                        None => {
                            // A composite or enum element (composite.md §12, enum.md §1).
                            if let Some(ut) = self.read_snap().user_type(base) {
                                ut
                            } else {
                                return Err(EngineError::new(
                                    SqlState::UndefinedObject,
                                    format!("type does not exist: {base}"),
                                )
                                .with_position(def.type_pos.0));
                            }
                        }
                    };
                    let (elem, tm) = decl_array_elem(elem, &def.type_mod)?;
                    temporal = tm.temporal;
                    (Type::Array(Box::new(elem)), tm.decimal, tm.varchar_len)
                } else if let Some(rdesc) = crate::range::range_by_name(&def.type_name) {
                    // A range column (spec/design/ranges.md §3): structural like array, the element
                    // carried inline. A range takes no typmod (`numrange(10,2)` is not a thing — the
                    // element is the unconstrained subtype), so a type modifier is rejected.
                    if def.type_mod.is_some() {
                        return Err(EngineError::new(
                            SqlState::FeatureNotSupported,
                            "a type modifier on a range type is not supported".to_string(),
                        ));
                    }
                    let elem = crate::range::RangeElem::of(rdesc);
                    (Type::Range(Box::new(elem.ty().clone())), None, None)
                } else if Type::builtin_named(&def.type_name).is_some() {
                    let (t, tm) = resolve_builtin_decl(&def.type_name, &def.type_mod)?;
                    temporal = tm.temporal;
                    (t, tm.decimal, tm.varchar_len)
                } else if let Some(ut) = self.read_snap().user_type(&def.type_name) {
                    // A composite or enum column (composite.md §3, enum.md §1); no typmod. A host
                    // type's typmod is its typmod_in's (host-types.md §2.5).
                    if let Some(ht) = host_decl_type(&ut, &def.type_mod)? {
                        (ht, None, None)
                    } else {
                        if def.type_mod.is_some() {
                            return Err(user_type_typmod_err(&def.type_name));
                        }
                        (ut, None, None)
                    }
                } else {
                    return Err(EngineError::new(
                        SqlState::UndefinedObject,
                        format!("type does not exist: {}", def.type_name),
                    )
                    .with_position(def.type_pos.0));
                };
            if def.primary_key {
                // The key-encodable scalars may be a PRIMARY KEY. The fixed-width ones — integers,
                // boolean (`bool-byte` §2.9), uuid (`uuid-raw16` §2.7), timestamp/timestamptz (i64
                // `int-be-signflip`, spec/design/timestamp.md §6), date (i32, spec/design/date.md §5),
                // interval (`interval-span-i128` — the 16-byte span key, encoding.md §2.10) — plus
                // the variable-width `text`/`bytea` (`…-terminated-escape`, encoding.md §2.4/§2.6) and
                // `decimal` (`decimal-order-preserving` §2.5), all self-delimiting so they compose in
                // composite keys / index suffixes — plus `float` (`float-order-preserving` §2.8) — the
                // `range` container (`range-bounds` §2.11), the `array` container of a keyable scalar
                // element (`array-elements-terminated` §2.14), and the `composite` container of
                // all-keyable fields (`composite-field-slots` §2.15, `type_is_keyable` recursing). Still
                // rejected `0A000`: an array whose element is a composite, and a composite that
                // transitively contains one. An oversized key (one that can't fit a node) trips the
                // existing RECORD_MAX oversized-item 0A000, mirroring PG's btree key-size limit.
                if !self.type_is_keyable(&ty) {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!("a {} primary key is not supported yet", ty.canonical_name()),
                    ));
                }
                if pk_seen {
                    return Err(EngineError::new(
                        SqlState::InvalidTableDefinition,
                        format!(
                            "multiple primary keys for table {} are not allowed",
                            ct.name
                        ),
                    ));
                }
                pk_seen = true;
                pk.push(columns.len()); // this column's ordinal (pushed below)
            }
            // Classify the DEFAULT by syntactic form (constraints.md §2). A bad default fails
            // at CREATE TABLE either way; NOT NULL is NOT enforced here (not_null=false), so a
            // `DEFAULT NULL` on a NOT NULL column is accepted and traps 23502 only when applied.
            //   - a bare literal is pre-evaluated + type-coerced to a constant value (the
            //     fast-path: out of range 22003, cross-family 42804, decimal rounded to typmod);
            //   - any other expression is validated (structural pre-walk, then resolved against
            //     an EMPTY scope — a default may not reference a column — then its result type is
            //     checked assignable to the column, 42804) and stored as text for per-row eval.
            // A generated column (generated-columns.md §1) never has a synthesized `serial` default
            // (42601, like an explicit DEFAULT); a virtual one's type is checked here (§2.1). Its
            // expression is admitted once every column exists (below), so a later column is in
            // scope.
            if let Some(g) = &def.generated {
                if serial_kind.is_some() {
                    return Err(EngineError::new(
                        SqlState::SyntaxError,
                        format!(
                            "both default and generation expression specified for column {} of table {}",
                            def.name, ct.name
                        ),
                    ));
                }
                // A virtual column's type check (generated-columns.md §2.1).
                if g.kind == crate::ast::GeneratedKind::Virtual {
                    self.check_virtual_column_type(
                        &def.name,
                        &ty,
                        erased.as_ref().map(|e| &e.domain),
                    )?;
                }
            }
            // A `serial` pseudo-type OR a `GENERATED … AS IDENTITY` constraint both desugar to an
            // auto-numbered column: an OWNED sequence + a synthesized `DEFAULT nextval(...)` + NOT
            // NULL (sequences.md §12/§13). Identity additionally records ALWAYS/BY DEFAULT and gates
            // the column type to i16/i32/i64.
            let (default, default_expr, identity_kind) = if serial_kind.is_some()
                || def.identity.is_some()
            {
                // IDENTITY type gate: the declared column type must be smallint/integer/bigint
                // (sequences.md §13.1). serial's type is the pseudo-type (always integer), so this
                // only bites an identity column written on a non-integer type.
                if def.identity.is_some() && (!ty.is_integer() || erased.is_some()) {
                    return Err(EngineError::new(
                        SqlState::InvalidParameterValue,
                        "identity column type must be smallint, integer, or bigint".to_string(),
                    ));
                }
                // Conflicts (42601, sequences.md §13.2). An explicit DEFAULT — or a `serial` type,
                // itself a synthesized default — alongside IDENTITY is "both default and identity";
                // a `serial` column with its own explicit DEFAULT is "multiple default values" (the
                // S3 message, unchanged).
                if def.identity.is_some() && (def.default.is_some() || serial_kind.is_some()) {
                    return Err(EngineError::new(
                        SqlState::SyntaxError,
                        format!(
                            "both default and identity specified for column {} of table {}",
                            def.name, ct.name
                        ),
                    ));
                }
                if serial_kind.is_some() && def.default.is_some() {
                    return Err(EngineError::new(
                        SqlState::SyntaxError,
                        format!(
                            "multiple default values specified for column {} of table {}",
                            def.name, ct.name
                        ),
                    ));
                }
                // Create the OWNED sequence — a default ascending i64 for `serial`, or the IDENTITY
                // column's `( seq_options )` (defaulting the same way) — and synthesize the
                // `DEFAULT nextval('<auto-name>')` expression default (format_version 8 mechanism).
                // `SEQUENCE NAME` in the identity options names the sequence (sequences.md §13.1);
                // otherwise PostgreSQL's ChooseRelationName auto-name.
                let explicit_name = def
                    .identity
                    .as_ref()
                    .and_then(|id| id.options.sequence_name.clone());
                let seqname = match explicit_name {
                    Some(n) => {
                        check_reserved_name("sequence", &n)?;
                        if self.relation_exists(&n)
                            || n == ct.name
                            || pending_serials.iter().any(|s| s.name == n)
                        {
                            return Err(EngineError::new(
                                SqlState::DuplicateTable,
                                format!("relation already exists: {n}"),
                            ));
                        }
                        n
                    }
                    None => self.choose_serial_seq_name(&ct.name, &def.name, &pending_serials, &[]),
                };
                let owner = SeqOwner {
                    table: ct.name.clone(),
                    column: columns.len() as u16, // this column's ordinal (pushed below)
                };
                let mut opts = def
                    .identity
                    .as_ref()
                    .map(|id| id.options.clone())
                    .unwrap_or_default();
                // The owned sequence's data type follows the column (§14): `serial` → the
                // pseudo-type, identity → the column type. An explicit `AS` inside the identity
                // `( … )` options conflicts with that — 42601 (PG: "conflicting or redundant
                // options"). `serial` carries no parsed options, so this only fires for identity.
                if opts.data_type.is_some() {
                    return Err(EngineError::new(
                        SqlState::SyntaxError,
                        "conflicting or redundant options".to_string(),
                    ));
                }
                opts.sequence_name = None;
                let seq_scalar = serial_kind.unwrap_or_else(|| ty.scalar());
                opts.data_type = Some(
                    SeqDataType::for_scalar(seq_scalar)
                        .expect("serial / identity column is i16/i32/i64")
                        .pg_name()
                        .to_string(),
                );
                pending_serials.push(build_sequence_def(&seqname, &opts, Some(owner))?);
                // Build the synthetic default exactly as the parser would render the equivalent
                // `DEFAULT nextval('<seqname>')` (space-joined tokens — the canonical expression-text
                // form), so the in-memory expr matches what reload re-parses (constraints.md §2). The
                // sequence name is quoted inside the text when it is not a plain lowercase identifier
                // (grammar.md §3), so the regclass-style parse resolves it exactly.
                let expr_text = nextval_default_text(&seqname);
                let expr = crate::parser::parse_expression(&expr_text)?;
                let identity_kind = def.identity.as_ref().map(|id| {
                    if id.always {
                        IdentityKind::Always
                    } else {
                        IdentityKind::ByDefault
                    }
                });
                (
                    None,
                    Some(DefaultExpr {
                        expr_text,
                        expr,
                        unparsed: false,
                        host_deps: Vec::new(),
                    }),
                    identity_kind,
                )
            } else if erased.is_some() {
                // A domain column's DEFAULT is always an expression default (domain.md §7): applied
                // and checked per row, never pre-coerced at CREATE TABLE.
                match &def.default {
                    Some(d) => (None, self.build_domain_default(&ty, &def.name, d)?, None),
                    None => (None, None, None),
                }
            } else if !matches!(ty, Type::Scalar(_)) {
                // The DEFAULT of a composite, array, range (constraints.md §2) or enum (enum.md §4)
                // column is always an EXPRESSION default — a constructor, an input-syntax string, a
                // same-typed expression — validated against the column's type now and evaluated per
                // applied row. A bare `DEFAULT NULL` is the same as no default (PostgreSQL stores
                // none for it), so it records nothing. A host column's bare literal DEFAULT is a
                // constant default (host_const_default).
                let host_const = match &def.default {
                    Some(d) => self.host_const_default(&ty, temporal, &def.name, d)?,
                    None => None,
                };
                match &def.default {
                    _ if host_const.is_some() => (host_const, None, None),
                    Some(d) if !is_bare_null_default(d) => (
                        None,
                        Some(self.build_container_default(&ty, &def.name, d)?),
                        None,
                    ),
                    _ => (None, None, None),
                }
            } else {
                let sty = ty.scalar();
                match &def.default {
                    None => (None, None, None),
                    Some(d) => match &d.expr {
                        Expr::Literal(lit, _) => (
                            Some(
                                store_value(
                                    literal_to_value_for(lit, sty)?,
                                    sty,
                                    Typmod {
                                        decimal,
                                        varchar_len,
                                        temporal,
                                        host: None,
                                    },
                                    false,
                                    &def.name,
                                    &self.input_zone(),
                                )
                                .map_err(assignment_hint)?,
                            ),
                            None,
                            None,
                        ),
                        _ => {
                            reject_default_structure(&d.expr, self.host_registry())?;
                            let scope = Scope::empty(self);
                            let (dn, rty) = resolve(
                                &scope,
                                &d.expr,
                                Some(sty),
                                &mut AggCtx::Forbidden,
                                &mut ParamTypes::default(),
                            )?;
                            // A host value stores through a registered assignment or implicit
                            // cast (host-types.md §5.2).
                            let (_, rty) = host_assign_to_scalar(&scope, dn, rty, sty, None);
                            if !rty.assignable_to(sty) {
                                return Err(assignment_error(format!(
                                    "column {} is of type {} but default expression is of type {}",
                                    def.name,
                                    sty.canonical_name(),
                                    rty.type_name(),
                                )));
                            }
                            (
                                None,
                                Some(DefaultExpr {
                                    expr_text: d.text.clone(),
                                    expr: d.expr.clone(),
                                    unparsed: false,
                                    host_deps: Vec::new(),
                                }),
                                None,
                            )
                        }
                    },
                }
            };
            // The column's effective collation, frozen now (spec/design/collation.md §1). An explicit
            // `COLLATE "name"` is text / text[] only (42804 otherwise, PG-matching) and must name a
            // loaded collation or `C` (42704); a collatable column without a clause inherits the
            // per-database default. A `C` effective collation stores as `None` (the fast path).
            let collation: Option<String> = if let Some(name) = &def.collation {
                if !ty.is_collatable() {
                    return Err(type_error(format!(
                        "collations are not supported by type {}",
                        ty.canonical_name()
                    )));
                }
                resolve_collation_name(self, name)?; // validates loaded; 42704 if not
                if name == "C" {
                    None
                } else {
                    Some(name.clone())
                }
            } else if let Some(dc) = erased.as_ref().and_then(|e| e.collation.as_deref()) {
                (dc != "C").then(|| dc.to_string())
            } else if ty.is_collatable() {
                self.read_snap().default_collation().map(str::to_string)
            } else {
                None
            };
            columns.push(Column {
                name: def.name.clone(),
                ty,
                decimal,
                varchar_len,
                temporal,
                primary_key: def.primary_key,
                // PRIMARY KEY ⇒ NOT NULL; a `serial` or IDENTITY column is NOT NULL too
                // (sequences.md §12/§13).
                not_null: def.primary_key
                    || def.not_null
                    || serial_kind.is_some()
                    || def.identity.is_some(),
                default,
                default_expr,
                identity: identity_kind,
                collation,
                no_collation: false,
                collation_conflict: false,
                domain: erased.as_ref().map(|e| e.domain.clone()),
                generated: def.generated.as_ref().map(generated_expr_of),
                generated_virtual: def
                    .generated
                    .as_ref()
                    .is_some_and(|g| g.kind == crate::ast::GeneratedKind::Virtual),
            });
        }

        // Table-level `PRIMARY KEY (a, b, …)` constraints (constraints.md §3). Check order
        // mirrors PostgreSQL (oracle-probed): a second primary key is 42P16 before its
        // members resolve; members resolve left to right (42703 unknown, 42701 repeated).
        // The LIST order is the KEY order — it may differ from declaration order (the v5
        // catalog persists the ordinal list; the old 0A000 narrowing is lifted). The
        // per-member key-type gate (0A000) remains.
        for pk_list in &ct.table_pks {
            if pk_seen {
                return Err(EngineError::new(
                    SqlState::InvalidTableDefinition,
                    format!(
                        "multiple primary keys for table {} are not allowed",
                        ct.name
                    ),
                ));
            }
            pk_seen = true;
            let mut indices: Vec<usize> = Vec::with_capacity(pk_list.len());
            for name in pk_list {
                let idx = columns
                    .iter()
                    .position(|c: &Column| c.name == *name)
                    .ok_or_else(|| {
                        EngineError::new(
                            SqlState::UndefinedColumn,
                            format!("column {name} named in key does not exist"),
                        )
                    })?;
                if indices.contains(&idx) {
                    return Err(EngineError::new(
                        SqlState::DuplicateColumn,
                        format!("column {name} appears twice in primary key constraint"),
                    ));
                }
                indices.push(idx);
            }
            for &i in &indices {
                let ty = &columns[i].ty;
                if !self.type_is_keyable(ty) {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!("a {} primary key is not supported yet", ty.canonical_name()),
                    ));
                }
                columns[i].primary_key = true;
                columns[i].not_null = true; // PRIMARY KEY ⇒ NOT NULL, per member
            }
            pk = indices;
        }

        // UNIQUE constraints (constraints.md §5.1): resolve members in textual definition
        // order, AFTER the PRIMARY KEY constraints and BEFORE any CHECK validates (PG's
        // order, oracle-probed — transformIndexConstraint runs first). Each member must
        // exist (42703, PG's "named in key" wording), appear once (42701), and be of a
        // key-encodable type (0A000 — the same narrowing as a PK member / index key column;
        // unlike a PK member it stays nullable). Folding + naming happen LAST (after check
        // naming), mirroring PG's index_create-at-execution timing.
        let mut runiques: Vec<(Option<String>, Vec<usize>)> = Vec::with_capacity(ct.uniques.len());
        for u in &ct.uniques {
            let mut indices: Vec<usize> = Vec::with_capacity(u.columns.len());
            for cname in &u.columns {
                let idx = columns
                    .iter()
                    .position(|c: &Column| c.name == *cname)
                    .ok_or_else(|| {
                        EngineError::new(
                            SqlState::UndefinedColumn,
                            format!("column {cname} named in key does not exist"),
                        )
                    })?;
                if indices.contains(&idx) {
                    return Err(EngineError::new(
                        SqlState::DuplicateColumn,
                        format!("column {cname} appears twice in unique constraint"),
                    ));
                }
                indices.push(idx);
            }
            for &i in &indices {
                let ty = &columns[i].ty;
                if !self.type_is_keyable(ty) {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!(
                            "a {} unique constraint member is not supported yet",
                            ty.canonical_name()
                        ),
                    ));
                }
            }
            runiques.push((u.name.clone(), indices));
        }

        // CHECK constraints (constraints.md §4). All validation runs first, in textual
        // definition order, AFTER the PRIMARY KEY constraints resolved (PG's order,
        // oracle-probed); naming follows in a second pass, so a 42703 in a later check
        // fires before a 42710 between earlier ones. Resolution needs a catalog `Table`,
        // so build it now (checks attach below, before `put_table`).
        let mut table = Table {
            name: ct.name,
            columns,
            pk,
            checks: Vec::new(),
            indexes: Vec::new(),
            foreign_keys: Vec::new(),
            exclusions: Vec::new(),
            // A temp table's end-of-transaction action (42P16 above for any other) — temp-tables.md §5.1.
            on_commit: ct.on_commit.unwrap_or_default(),
            scalar_func: false,
        };
        // Generation expressions (generated-columns.md §2), in column order: after the key
        // constraints resolve and before any CHECK validates — PostgreSQL cooks column defaults
        // and generation expressions before the table's CHECK constraints.
        for ci in 0..table.columns.len() {
            if table.columns[ci].generated.is_some() {
                self.admit_generated_expr(&mut table, ci)?;
            }
        }
        let mut check_deps: Vec<Vec<HostFuncDep>> = Vec::with_capacity(ct.checks.len());
        for def in &ct.checks {
            // Structural rejections first (a single pre-walk — a documented micro-order
            // divergence from PG, which interleaves them with name/type resolution):
            // subquery 0A000, aggregate 42803, bind parameter 42P02 (constraints.md §4.1).
            reject_check_structure(&def.expr, self.host_registry())?;
            let scope = Scope::single(self, &table);
            let (node, ty) = resolve(
                &scope,
                &def.expr,
                None,
                &mut AggCtx::Forbidden,
                &mut ParamTypes::default(),
            )?;
            match ty {
                ResolvedType::Bool | ResolvedType::Null => {}
                ResolvedType::Int(_)
                | ResolvedType::Text
                | ResolvedType::Bpchar
                | ResolvedType::Decimal
                | ResolvedType::Float(_)
                | ResolvedType::Composite(_)
                | ResolvedType::Array(_)
                | ResolvedType::Enum(_)
                | ResolvedType::Host(_)
                | ResolvedType::Range(_) => {
                    return Err(type_error("argument of CHECK must be boolean")
                        .with_position(def.expr.location().0));
                }
            }
            // Host functions the check calls (spec/design/extensibility.md §7.1.2): each needs a
            // component identity (42P17), and the resolved dependencies persist with the check.
            check_deps.push(collect_check_host_deps(&node, self.host_registry())?);
        }
        // Naming (constraints.md §4.3): a single pass in textual order. An explicit name is
        // used as written; a derived name is built from the exact table/column names —
        // `<table>_<col>_check` when the expression references exactly one distinct column,
        // else `<table>_check` — suffixed with the smallest positive integer that frees it.
        // A collision (byte-exact; bare names are already folded) is 42710; derived names never yield to a
        // later explicit one (oracle-probed).
        let mut checks: Vec<CheckConstraint> = Vec::with_capacity(ct.checks.len());
        for (def, host_deps) in ct.checks.iter().zip(check_deps) {
            let name = match &def.name {
                Some(n) => {
                    if checks.iter().any(|c| c.name == *n) {
                        return Err(EngineError::new(
                            SqlState::DuplicateObject,
                            format!("constraint {n} for relation {} already exists", table.name),
                        ));
                    }
                    n.clone()
                }
                None => {
                    let cols = check_referenced_columns(&def.expr, &table.columns);
                    let column = match cols.as_slice() {
                        [i] => Some(table.columns[*i].name.to_string()),
                        _ => None,
                    };
                    // A derived name also walks past every constraint name of the table's
                    // database domain — its schema (constraints.md §6.7).
                    let domain = self.create_table_domain(target_temp, attach_name.as_deref());
                    choose_object_name(&table.name, column.as_deref(), "check", |n| {
                        checks.iter().any(|c| c.name == n)
                            || schema_constraint_name_taken(domain, "", n)
                    })
                }
            };
            checks.push(CheckConstraint {
                name,
                expr_text: def.text.clone(),
                expr: def.expr.clone(),
                unparsed: false,
                host_deps,
            });
        }
        // Evaluation (and on-disk) order: ascending byte order of the exact name
        // (constraints.md §4.4 — PG evaluates checks sorted by name, oracle-probed).
        checks.sort_by_key(|c| c.name.to_string());
        table.checks = checks;

        // Keys on a virtual generated column (generated-columns.md §2.2): after the generation
        // expressions and CHECKs, as PostgreSQL builds a table's indexes after them.
        if table.pk.iter().any(|&c| is_virtual(&table.columns[c])) {
            return Err(virtual_use_error("primary keys"));
        }
        if runiques
            .iter()
            .any(|(_, cols)| cols.iter().any(|&c| is_virtual(&table.columns[c])))
        {
            return Err(virtual_use_error("unique constraints"));
        }
        // UNIQUE fold + naming (constraints.md §5.2/§5.3, PG-probed). Fold first: a
        // constraint whose member list equals the primary key's (same order) creates
        // nothing; identical lists fold into the first occurrence, the surviving name being
        // the first explicitly-named one's. Then each survivor names its backing index in
        // textual order: an explicit name checks the relation namespace (42P07 — existing
        // relations, the table being created, and the statement's earlier indexes) before
        // the table's constraint names (42710); a derived `<table>_<cols>_key` suffix-walks
        // past BOTH namespaces.
        let mut survivors: Vec<(Option<String>, Vec<usize>)> = Vec::new();
        for (uname, cols) in runiques {
            if cols == table.pk {
                continue;
            }
            if let Some(existing) = survivors.iter_mut().find(|(_, c)| *c == cols) {
                if existing.0.is_none() {
                    existing.0 = uname;
                }
                continue;
            }
            survivors.push((uname, cols));
        }
        for (uname, cols) in survivors {
            let taken = |exec: &Self, t: &Table, n: &str| {
                exec.relation_exists(n) || t.name == n || t.indexes.iter().any(|i| i.name == n)
            };
            let name = match uname {
                Some(n) => {
                    // A named UNIQUE constraint IS its backing index (constraints.md §5), so the
                    // user-written name enters the relation namespace — reserved-prefix checked
                    // like any relation name (introspection.md §4).
                    check_reserved_name("constraint", &n)?;
                    if taken(self, &table, &n) {
                        return Err(EngineError::new(
                            SqlState::DuplicateTable,
                            format!("relation already exists: {n}"),
                        ));
                    }
                    if table.checks.iter().any(|c| c.name == n) {
                        return Err(EngineError::new(
                            SqlState::DuplicateObject,
                            format!("constraint {n} for relation {} already exists", table.name),
                        ));
                    }
                    n
                }
                None => {
                    let names: Vec<&str> = cols.iter().map(|&i| &*table.columns[i].name).collect();
                    let addition = name_addition(&names);
                    let domain = self.create_table_domain(target_temp, attach_name.as_deref());
                    choose_object_name(&table.name, Some(&addition), "key", |n| {
                        taken(self, &table, n)
                            || table.checks.iter().any(|c| c.name == n)
                            || schema_constraint_name_taken(domain, "", n)
                    })
                }
            };
            // Insert in catalog (ascending name byte) order — indexes.md §6.
            let name_key = name.to_string();
            let pos = table
                .indexes
                .iter()
                .position(|i| i.name > name_key)
                .unwrap_or(table.indexes.len());
            table.indexes.insert(
                pos,
                IndexDef {
                    name,
                    keys: cols.into_iter().map(IndexKey::Column).collect(),
                    unique: true,
                    constraint: true,
                    kind: IndexKind::Btree,
                    predicate: None,
                    // A PK / UNIQUE constraint index is always plain-column — no host dependency.
                    host_deps: Vec::new(),
                    timezone_deps: TimeZoneDeps::default(),
                    opclass_deps: Vec::new(),
                    orders: Vec::new(),
                },
            );
        }

        // FOREIGN KEY constraints (constraints.md §6). Resolved AFTER the PK / UNIQUE / CHECK
        // constraints (PG's order), each in textual definition order: resolve the local columns
        // (42703/42701) against this table; look up the parent (42P01, or the table itself for a
        // self-reference); resolve the referenced columns (default to the parent PK, 42830 if it
        // has none); check the arity (42830); name the constraint (explicit collision 42710, else
        // derive `<table>_<cols>_fkey` with a suffix walk through the constraint namespace);
        // resolve the selected actions; require the referenced columns to be the
        // parent PK or a UNIQUE set (42830); and require same-type pairing (42804, stricter than
        // PG). An FK owns no B-tree — enforcement probes the parent at every write (§6.4/§6.5).
        let mut resolved_fks: Vec<ForeignKeyConstraint> = Vec::with_capacity(ct.foreign_keys.len());
        for fk in &ct.foreign_keys {
            // 1. Local (referencing) columns into this table.
            let mut local: Vec<usize> = Vec::with_capacity(fk.columns.len());
            for cname in &fk.columns {
                let idx = table
                    .columns
                    .iter()
                    .position(|c| c.name == *cname)
                    .ok_or_else(|| {
                        EngineError::new(
                            SqlState::UndefinedColumn,
                            format!("column {cname} named in key does not exist"),
                        )
                    })?;
                if local.contains(&idx) {
                    return Err(EngineError::new(
                        SqlState::DuplicateColumn,
                        format!("column {cname} appears twice in foreign key constraint"),
                    ));
                }
                local.push(idx);
            }
            // 2. Parent table — a self-reference resolves against the in-progress definition;
            // any other name takes the temp-first resolution walk, and the parent must be of the
            // child's own kind (42P16, PostgreSQL's ATAddForeignKeyConstraint): an FK never crosses
            // from the session-local temp domain to the main database or back (temp-tables.md §8).
            let self_ref = fk.ref_table == table.name
                && fk_qualifier_in_scope(fk.ref_db.as_deref(), target_temp);
            let parent: &Table = if self_ref {
                &table
            } else {
                let (parent, parent_temp) =
                    self.lkp_fk_parent(fk.ref_db.as_deref(), &fk.ref_table)?;
                check_fk_persistence(target_temp, parent_temp)?;
                parent
            };
            // 3. Referenced columns into the parent (default to the parent's primary key).
            let refs: Vec<usize> = match &fk.ref_columns {
                None => {
                    if parent.pk.is_empty() {
                        // Omitting the referenced list defaults to the parent's PRIMARY KEY; a
                        // parent without one is 42704 (PG's code here — undefined_object — even
                        // when the parent has a UNIQUE), distinct from the explicit-no-match 42830.
                        return Err(EngineError::new(
                            SqlState::UndefinedObject,
                            format!(
                                "there is no primary key for referenced table {}",
                                parent.name
                            ),
                        ));
                    }
                    parent.pk.clone()
                }
                Some(cols) => {
                    let mut r: Vec<usize> = Vec::with_capacity(cols.len());
                    for cname in cols {
                        let idx = parent
                            .columns
                            .iter()
                            .position(|c| c.name == *cname)
                            .ok_or_else(|| {
                                EngineError::new(
                                    SqlState::UndefinedColumn,
                                    format!("column {cname} named in key does not exist"),
                                )
                            })?;
                        if r.contains(&idx) {
                            return Err(EngineError::new(
                                SqlState::DuplicateColumn,
                                format!("column {cname} appears twice in foreign key constraint"),
                            ));
                        }
                        r.push(idx);
                    }
                    r
                }
            };
            // 4. Referencing/referenced count must agree.
            if local.len() != refs.len() {
                return Err(EngineError::new(
                    SqlState::InvalidForeignKey,
                    "number of referencing and referenced columns for foreign key disagree"
                        .to_string(),
                ));
            }
            // 5. Name — the per-table constraint namespace: the CHECK and UNIQUE constraints
            // already defined (PostgreSQL creates the indexes before the FKs) and the earlier FKs
            // (§6.2/§6.7). A derived name also walks past the domain's other tables' names.
            let local_taken = |n: &str| {
                table.checks.iter().any(|c| c.name == n)
                    || table
                        .indexes
                        .iter()
                        .any(|i| i.is_unique_constraint() && i.name == n)
                    || resolved_fks.iter().any(|f| f.name == n)
            };
            let name = match &fk.name {
                Some(n) => {
                    if local_taken(n) {
                        return Err(EngineError::new(
                            SqlState::DuplicateObject,
                            format!("constraint {n} for relation {} already exists", table.name),
                        ));
                    }
                    n.clone()
                }
                None => {
                    let names: Vec<&str> = local.iter().map(|&i| &*table.columns[i].name).collect();
                    let addition = name_addition(&names);
                    let domain = self.create_table_domain(target_temp, attach_name.as_deref());
                    choose_object_name(&table.name, Some(&addition), "fkey", |n| {
                        local_taken(n) || schema_constraint_name_taken(domain, "", n)
                    })
                }
            };
            // 6. Resolve and store the selected referential actions (§6.6).
            let on_delete = fk_action(fk.on_delete, "DELETE")?;
            let on_update = fk_action(fk.on_update, "UPDATE")?;
            check_fk_generated_actions(&table, &local, on_delete, on_update)?;
            if local.iter().any(|&c| is_virtual(&table.columns[c])) {
                return Err(virtual_use_error("foreign key constraints"));
            }
            // 7. The referenced columns must be the parent's PK or a UNIQUE set (§6.2).
            let ref_set = sorted_unique(&refs);
            let matches_unique = (!parent.pk.is_empty() && sorted_unique(&parent.pk) == ref_set)
                || parent.indexes.iter().any(|i| {
                    i.unique
                        && i.column_ordinals()
                            .is_some_and(|c| sorted_unique(&c) == ref_set)
                });
            if !matches_unique {
                return Err(EngineError::new(
                    SqlState::InvalidForeignKey,
                    format!(
                        "there is no unique constraint matching given keys for referenced table {}",
                        parent.name
                    ),
                ));
            }
            // 8. Comparable-type pairing (§6.2 step 5). The referenced columns are a PK/UNIQUE key,
            // so they are key-encodable; every admitted local type (the same type, another integer,
            // the other float width) is key-encodable too — no separate 0A000 type gate is needed.
            for (li, ri) in local.iter().zip(&refs) {
                if !fk_types_comparable(&table.columns[*li].ty, &parent.columns[*ri].ty) {
                    return Err(EngineError::new(
                        SqlState::DatatypeMismatch,
                        format!(
                            "foreign key constraint {name} cannot be implemented: key columns {} and {} are of incompatible types: {} and {}",
                            table.columns[*li].name,
                            parent.columns[*ri].name,
                            table.columns[*li].ty.canonical_name(),
                            parent.columns[*ri].ty.canonical_name(),
                        ),
                    ));
                }
            }
            resolved_fks.push(ForeignKeyConstraint {
                name,
                columns: local,
                ref_table: parent.name.clone(),
                ref_columns: refs,
                match_full: fk.match_full,
                on_delete,
                on_update,
            });
        }
        // Held in ascending name byte order (the catalog's on-disk + evaluation order, §6.9).
        resolved_fks.sort_by_key(|f| f.name.to_string());
        table.foreign_keys = resolved_fks;

        // EXCLUDE constraints (spec/design/gist.md §7). Resolved AFTER the PK / UNIQUE / CHECK / FK
        // constraints, each in textual order: resolve the element columns (42703/42701) and the
        // `WITH` operators against the column types (42704 no-opclass / 0A000 deferred-or-unsupported),
        // name the constraint + its backing GiST index (the constraint IS its index — they share a
        // name; 42P07/42710 across the relation + constraint namespaces), and build the
        // **multi-column** GiST index that enforces it. The probe + `23P01` live in INSERT/UPDATE.
        for exc in &ct.excludes {
            let (method, indices, elements) =
                self.resolve_exclusion_definition(&table, exc.using.as_deref(), &exc.elements)?;
            if indices.iter().any(|&c| is_virtual(&table.columns[c]))
                || exc
                    .predicate
                    .as_ref()
                    .is_some_and(|p| reads_virtual(&p.expr, &table.columns))
            {
                return Err(virtual_use_error("unique constraints"));
            }
            // The partial form's predicate (gist.md §7.1), validated as a partial index's.
            let mut host_deps = Vec::new();
            let mut timezone_deps = TimeZoneDeps::default();
            let predicate = match &exc.predicate {
                Some(p) => Some(self.resolve_index_predicate(
                    &table,
                    p,
                    &mut host_deps,
                    &mut timezone_deps,
                )?),
                None => None,
            };
            // The functions of its host operators (builtin-registration.md §7 step 7d).
            self.exclusion_host_deps(&table, &elements, &mut host_deps)?;
            sort_host_deps(&mut host_deps);
            timezone_deps.validate()?;
            // Name the constraint (= its backing index name). An explicit name checks the relation
            // namespace (42P07) then the table's constraint names (42710); a derived
            // `<table>_<cols>_excl` suffix-walks both.
            let taken = |exec: &Self, t: &Table, n: &str| {
                exec.relation_exists(n) || t.name == n || t.indexes.iter().any(|i| i.name == n)
            };
            let constraint_taken = |t: &Table, n: &str| {
                t.checks.iter().any(|c| c.name == n)
                    || t.foreign_keys.iter().any(|f| f.name == n)
                    || t.exclusions.iter().any(|e| e.name == n)
            };
            let name = match &exc.name {
                Some(n) => {
                    // The named EXCLUDE constraint's backing GiST index carries the user-written
                    // name into the relation namespace (introspection.md §4).
                    check_reserved_name("constraint", n)?;
                    if taken(self, &table, n) {
                        return Err(EngineError::new(
                            SqlState::DuplicateTable,
                            format!("relation already exists: {n}"),
                        ));
                    }
                    if constraint_taken(&table, n) {
                        return Err(EngineError::new(
                            SqlState::DuplicateObject,
                            format!("constraint {n} for relation {} already exists", table.name),
                        ));
                    }
                    n.clone()
                }
                None => {
                    let names: Vec<&str> =
                        indices.iter().map(|&i| &*table.columns[i].name).collect();
                    let addition = name_addition(&names);
                    let domain = self.create_table_domain(target_temp, attach_name.as_deref());
                    choose_object_name(&table.name, Some(&addition), "excl", |n| {
                        taken(self, &table, n)
                            || constraint_taken(&table, n)
                            || schema_constraint_name_taken(domain, "", n)
                    })
                }
            };
            // Insert the backing GiST index in catalog (ascending name byte) order.
            let name_key = name.to_string();
            let pos = table
                .indexes
                .iter()
                .position(|i| i.name > name_key)
                .unwrap_or(table.indexes.len());
            let mut xdef = IndexDef {
                name: name.clone(),
                keys: indices.into_iter().map(IndexKey::Column).collect(),
                // A btree exclusion's index is NOT unique (PostgreSQL's indisunique = false):
                // the constraint, not the index, enforces it (23P01, gist.md §7.2), so it is no
                // FOREIGN KEY target and no ON CONFLICT column-list arbiter.
                unique: false,
                constraint: false,
                kind: method,
                predicate,
                // Plain-column keys: a partial predicate and the host operators carry the
                // dependencies.
                host_deps,
                timezone_deps,
                opclass_deps: Vec::new(),
                // An EXCLUDE element takes no ordering option: the backing index is ASC.
                orders: Vec::new(),
            };
            xdef.opclass_deps = gist_opclass_deps(
                &table.columns,
                &xdef,
                exc.elements.iter().map(|el| el.opclass.as_deref()),
            );
            table.indexes.insert(pos, xdef);
            table.exclusions.push(ExclusionConstraint {
                name: name.clone(),
                index: name,
                elements,
            });
        }
        // Held in ascending name byte order (the catalog's on-disk order — gist.md §8).
        table.exclusions.sort_by_key(|e| e.name.to_string());

        let index_keys: Vec<_> = table
            .indexes
            .iter()
            .map(|i| (i.name.to_string(), i.kind))
            .collect();
        // The table is brand new (no rows), so each backing index store starts empty.

        if let Some(name) = attach_name.clone() {
            // Deferred narrowings on an attached-database table this slice (attached-databases.md §8),
            // each a clean 0A000: a COMPOSITE-typed column (its type lives in the MAIN catalog — no
            // cross-scope type reference this slice), a serial/IDENTITY column (its OWNED sequence would
            // be a cross-scope sequence), and a collated column (the attachment snapshot carries no
            // collation catalog). Plain scalar / array / range / decimal columns with PK / NOT NULL /
            // DEFAULT / CHECK / UNIQUE and secondary btree indexes are fully supported.
            for c in &table.columns {
                // An enum type lives in the main catalog too (enum.md §1), as does a domain
                // (domain.md §1).
                if c.ty.is_composite() || c.ty.enum_ref().is_some() || c.domain.is_some() {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        "a composite-typed column on an attached-database table is not supported yet",
                    ));
                }
                if c.collation.is_some() {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!(
                            "COLLATE on an attached-database-table column {} is not yet supported",
                            c.name
                        ),
                    ));
                }
            }
            if !pending_serials.is_empty() {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "a serial / IDENTITY column on an attached-database table is not supported yet",
                ));
            }
            // Resolve each column's `ColType` against the MAIN snapshot's composite-type catalog (as for
            // temp) — attachment tables carry no composite column (gated above), so this is trivially
            // scalar, but the resolved tree is self-contained regardless (composite.md §4).
            let col_types: Vec<ColType> = {
                let main = self.read_snap();
                table
                    .columns
                    .iter()
                    .map(|c| main.store_col_type(c))
                    .collect()
            };
            // Build the attachment's new stores at ITS OWN page size (§2) — a file attachment may
            // serialize at a different page size than main, and its records must split to match.
            let ps = self.attach_page_size(&name);
            // Register into the attachment's working snapshot (attached-databases.md §6) — never the main
            // image; published into `Roots::attached` at commit (N-root commit, §5). `attach_write_snap`
            // clones the attachment's committed root (which already carries its `store_paging`) on first
            // write and marks it dirty, so its NEW stores bind to the attachment's own paging.
            let ws = self.attach_write_snap(&name);
            let acap = ws.cap_for(ps);
            ws.put_table_resolved(table, col_types, ps);
            for (k, kind) in index_keys {
                ws.put_index_store(k, TableStore::new_index(acap, kind));
            }
            return Ok(Outcome::Statement {
                cost: 0,
                rows_affected: None,
            });
        }

        if target_temp {
            // Deferred narrowing on a temp table this slice (spec/design/temp-tables.md §8), a clean
            // 0A000: a collated column (needs the temp snapshot to carry the collation catalog). Plain
            // scalar/array/range/decimal columns with PK / NOT NULL / DEFAULT / CHECK / UNIQUE,
            // `serial`/IDENTITY columns (the OWNED sequence is staged into the same temp snapshot
            // below), and COMPOSITE-typed columns (resolved against the MAIN type catalog just below)
            // are fully supported.
            if let Some(c) = table.columns.iter().find(|c| c.collation.is_some()) {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    format!(
                        "COLLATE on temporary-table column {} is not yet supported",
                        c.name
                    ),
                ));
            }
            // Resolve each column's `ColType` against the MAIN snapshot's composite-type catalog
            // (spec/design/temp-tables.md §8): composites are always persistent (`CREATE TYPE` is
            // persistent DDL), so the temp snapshot's own `types` map is empty — resolving there would
            // panic on a composite reference. Done here, against `read_snap()`, BEFORE the temp mutable
            // borrow; the resulting `ColType` tree is self-contained, so the temp store needs nothing
            // from the catalog after this (composite.md §4).
            let col_types: Vec<ColType> = {
                let main = self.read_snap();
                table
                    .columns
                    .iter()
                    .map(|c| main.store_col_type(c))
                    .collect()
            };
            // Register into the session-local temp snapshot — never the main image, so the table makes
            // zero file writes (§2). page_size only weighs records for the (unused-for-resident) split
            // heuristic.
            let ps = self.page_size;
            // The session-local temp snapshot rides a per-domain `MemoryBlockStore` pager
            // (temp-tables.md §6): lazily create the domain storage and stamp its paging onto the working
            // snapshot, so `put_table_resolved` / `put_index_store` attach it to every temp store.
            let store_paging = Some(self.temp_domain_paging());
            let tw = self.temp_working_mut();
            tw.store_paging = store_paging;
            let tcap = tw.cap_for(ps);
            tw.put_table_resolved(table, col_types, ps);
            for (k, kind) in index_keys {
                tw.put_index_store(k, TableStore::new_index(tcap, kind));
            }
            // Stage each `serial`/IDENTITY column's OWNED sequence into the SAME temp snapshot
            // (spec/design/sequences.md §12, temp-tables.md §8) — never the main image, so the
            // sequence (like the table) makes zero file writes and is dropped with the table. The
            // names were resolved collision-free during the column walk (`relation_exists` is
            // temp-aware); `nextval` resolves and advances them via the scope-aware sequence funnel.
            for s in pending_serials {
                tw.put_sequence(s);
            }
            return Ok(Outcome::Statement {
                cost: 0,
                rows_affected: None,
            });
        }

        self.put_table(table);
        let page_size = self.page_size;
        let cap = self.working_mut().cap_for(page_size);
        for (k, kind) in index_keys {
            self.working_mut()
                .put_index_store(k, TableStore::new_index(cap, kind));
        }
        // Stage each `serial` column's OWNED sequence now that the table validated
        // (spec/design/sequences.md §12). The names were resolved (collision-free) during the column
        // walk; the table is in the catalog, so a `DROP TABLE` will auto-drop these.
        for s in pending_serials {
            self.working_mut().put_sequence(s);
        }
        // DDL touches no rows and evaluates no expressions: zero cost.
        Ok(Outcome::Statement {
            cost: 0,
            rows_affected: None,
        })
    }

    /// Execute ALTER TABLE slices 1-5 (alter.md §1-§3.4).
    pub(crate) fn execute_alter_table(&mut self, at: AlterTable) -> Result<Outcome> {
        // A table whose row type a function definition names (builtin-registration.md D12 item 1):
        // its signature names the table, so a rename is refused, and a change that breaks the shape
        // a kernel declares is 2BP01 (executor/funcdef_ddl.rs).
        let row_typed = matches!(at.db.as_deref(), None | Some("main"))
            && !self.is_temp_table(&at.name)
            && !self.matview_fill.get();
        if row_typed && matches!(at.action, AlterTableAction::RenameTable(_)) {
            let snap = self.read_snap();
            if let Some(d) = snap.table_row_type_functions(&at.name).first() {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    format!(
                        "renaming table {} is not supported while function {} names its row type",
                        at.name,
                        d.display()
                    ),
                ));
            }
            let set = snap.table_row_type_definitions(&at.name);
            if !set.is_empty() {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    format!(
                        "renaming table {} is not supported while {} names its row type",
                        at.name,
                        set.first_desc()
                    ),
                ));
            }
        }
        let name = at.name.clone();
        let out = self.execute_alter_table_body(at)?;
        if row_typed {
            self.check_table_shape_use(&name)?;
        }
        Ok(out)
    }

    fn execute_alter_table_body(&mut self, at: AlterTable) -> Result<Outcome> {
        check_catalog_rel_write(&at.name)?;
        self.check_attachment_writable(at.db.as_deref())?;
        let temp_scope = match at.db.as_deref() {
            Some(q) => q == "temp",
            None => self.is_temp_table(&at.name),
        };
        let snap = match at.db.as_deref().map(str::to_string) {
            None => {
                if self.is_temp_table(&at.name)
                    || self.temp_read_snap().find_index(&at.name).is_some()
                    || self.temp_read_snap().sequence(&at.name).is_some()
                {
                    self.temp_read_snap()
                } else {
                    self.read_snap()
                }
            }
            Some(q) if q == "temp" => self.temp_read_snap(),
            Some(q) if q == "main" => self.read_snap(),
            Some(q) => self.attach_read_snap(&q).ok_or_else(|| {
                EngineError::new(
                    SqlState::UndefinedTable,
                    format!("database \"{}\" is not attached", at.db.as_deref().unwrap()),
                )
            })?,
        }
        .clone();
        // A materialized view (materialized-views.md §6, §9): its renames are ALTER MATERIALIZED
        // VIEW's, which rename the table half through this function with `matview_fill` set; every
        // other action is the wrong object kind.
        if !self.matview_fill.get()
            && !temp_scope
            && matches!(at.db.as_deref(), None | Some("main"))
            && snap.matview(&at.name).is_some()
        {
            let action = match at.action {
                AlterTableAction::RenameTable(new) => AlterViewAction::RenameTo(new),
                AlterTableAction::RenameColumn { old, new } => {
                    AlterViewAction::RenameColumn { old, new }
                }
                _ => {
                    return Err(EngineError::new(
                        SqlState::WrongObjectType,
                        format!(
                            "ALTER action cannot be performed on relation \"{}\"",
                            at.name
                        ),
                    )
                    .with_detail(Some(
                        "This operation is not supported for materialized views.".to_string(),
                    )));
                }
            };
            return self.execute_alter_view(AlterView {
                name: at.name,
                db: at.db,
                if_exists: at.if_exists,
                action,
                materialized: true,
            });
        }
        let Some(original_ref) = snap.table(&at.name) else {
            // A view: its renames are the view renames (views.md §7.1); every other action is the
            // wrong object kind (42809, views.md §2).
            let temp_view =
                matches!(at.db.as_deref(), None | Some("temp")) && self.is_temp_view(&at.name);
            if snap.view(&at.name).is_some() || temp_view {
                let action = match at.action {
                    AlterTableAction::RenameTable(new) => Some(AlterViewAction::RenameTo(new)),
                    AlterTableAction::RenameColumn { old, new } => {
                        Some(AlterViewAction::RenameColumn { old, new })
                    }
                    // `ALTER COLUMN … SET / DROP DEFAULT` on a view is the view's own column
                    // default (views.md §16.1), as in PostgreSQL.
                    AlterTableAction::Actions(edits) => edits
                        .into_iter()
                        .map(|edit| match edit {
                            AlterTableEdit::AlterColumn(AlterColumnAction {
                                column,
                                action: AlterColumnKind::SetDefault(def),
                            }) => Some(ViewEdit::SetDefault { column, def }),
                            AlterTableEdit::AlterColumn(AlterColumnAction {
                                column,
                                action: AlterColumnKind::DropDefault,
                            }) => Some(ViewEdit::DropDefault { column }),
                            _ => None,
                        })
                        .collect::<Option<Vec<_>>>()
                        .map(AlterViewAction::Edits),
                    _ => None,
                };
                if let Some(action) = action {
                    return self.execute_alter_view(AlterView {
                        name: at.name,
                        db: at.db,
                        if_exists: at.if_exists,
                        action,
                        materialized: false,
                    });
                }
                return Err(EngineError::new(
                    SqlState::WrongObjectType,
                    format!("{} is not a table", at.name),
                ));
            }
            if snap.find_index(&at.name).is_some() || snap.sequence(&at.name).is_some() {
                return Err(EngineError::new(
                    SqlState::WrongObjectType,
                    format!("{} is not a table", at.name),
                ));
            }
            if at.if_exists {
                return Ok(Outcome::Statement {
                    cost: 0,
                    rows_affected: None,
                });
            }
            return Err(EngineError::new(
                SqlState::UndefinedTable,
                format!("table does not exist: {}", at.name),
            ));
        };
        alter_host_gate(&self.read_snap(), original_ref, &at)?;
        let original = original_ref.clone();
        let old_key = original.name.to_string();
        let mut table = original.clone();
        let mut rename_table = false;
        let mut index_rename: Option<(String, String)> = None;
        let mut added_constraints = std::collections::HashSet::<String>::new();
        #[derive(Clone)]
        enum ColumnSource {
            Original(usize),
            Added,
        }
        enum RowStep {
            Add {
                column: Column,
                col_type: ColType,
                default: Option<RExpr>,
            },
            Drop(usize),
            SetType {
                column: usize,
                value: RExpr,
            },
            /// A stored generated column's new expression over the row (SET EXPRESSION,
            /// generated-columns.md §6.3), coerced like a computed value (§3.1 step 2).
            Recompute {
                column: usize,
                col: Box<Column>,
                col_type: ColType,
                value: RExpr,
            },
        }
        let mut column_sources: Vec<ColumnSource> = original
            .columns
            .iter()
            .enumerate()
            .map(|(i, _)| ColumnSource::Original(i))
            .collect();
        let mut type_changed_columns = vec![false; original.columns.len()];
        // The end-state ordinals of virtual generated columns whose NOT NULL this statement must
        // verify by evaluating them over every row (generated-columns.md §4.1): added, given a new
        // expression or type, or newly NOT NULL. Ordinals are fixed up as columns drop.
        let mut virtual_nn_checks: Vec<usize> = Vec::new();
        let mut row_steps = Vec::<RowStep>::new();
        let mut type_changed = false;
        let mut prep_cost = 0i64;
        let mut pending_serials = Vec::<SequenceDef>::new();
        let mut cascade_unique_cols = Vec::<Vec<usize>>::new();
        let mut cascade_dropped_column_fks = std::collections::HashSet::<(String, String)>::new();
        let attachment_scope = at
            .db
            .as_deref()
            .is_some_and(|q| !matches!(q.to_string().as_str(), "main" | "temp"));
        let main_namespace = self.read_snap().clone();
        let temp_namespace = self.temp_read_snap().clone();
        // Views that depend on the table (spec/design/views.md §6–§8). A main-database table's
        // dependents are captured now — traced against the pre-statement catalog when the action
        // edits their text — and rewritten + re-validated after the change. A table of an attached
        // database with dependent views refuses every ALTER TABLE: re-validating views there is a
        // follow-on (views.md §10).
        let mut view_plan = if attachment_scope {
            if let Some(v) = snap
                .views_depending_on(ViewDepKind::Table, &original.name)
                .first()
            {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    format!(
                        "cannot alter table {} because view {} depends on it",
                        original.name, v.name
                    ),
                ));
            }
            None
        } else {
            let rewrites = match &at.action {
                AlterTableAction::RenameTable(_) | AlterTableAction::RenameColumn { .. } => true,
                AlterTableAction::Actions(actions) => actions
                    .iter()
                    .any(|a| matches!(a, AlterTableEdit::DropColumn { .. })),
                AlterTableAction::RenameConstraint { .. } => false,
            };
            self.prepare_view_alter(&original, rewrites)?
        };
        let mut view_change: Option<ViewAlterChange> = None;
        // The views a `DROP COLUMN … CASCADE` drops (views.md §6), and the pre-statement ordinals of
        // the columns whose type changes — checked against the surviving views after every action,
        // as PostgreSQL runs type changes after the drops.
        let mut cascade_dropped_views = std::collections::BTreeSet::<String>::new();
        let mut view_type_checks = Vec::<usize>::new();
        let relation_taken = |name: &str| {
            if attachment_scope {
                snap.table(name).is_some()
                    || snap.find_index(name).is_some()
                    || snap.sequence(name).is_some()
                    || snap.view(name).is_some()
            } else {
                main_namespace.table(name).is_some()
                    || main_namespace.find_index(name).is_some()
                    || main_namespace.sequence(name).is_some()
                    || main_namespace.view(name).is_some()
                    || temp_namespace.table(name).is_some()
                    || temp_namespace.find_index(name).is_some()
                    || temp_namespace.sequence(name).is_some()
                    || temp_namespace.view(name).is_some()
            }
        };
        let mut dropped_owned_sequences = std::collections::HashSet::<String>::new();
        // ADD/DROP actions edit `table` left-to-right. A dropped index owned by this table has
        // released its relation name, while an earlier ADD has already occupied its new one.
        let working_relation_taken = |working: &Table,
                                      pending_sequences: &[SequenceDef],
                                      dropped_sequences: &std::collections::HashSet<String>,
                                      name: &str| {
            if pending_sequences.iter().any(|s| s.name == name) {
                return true;
            }
            if working.indexes.iter().any(|i| i.name == name) {
                true
            } else if original.indexes.iter().any(|i| i.name == name)
                || dropped_sequences.contains(name)
            {
                false
            } else {
                relation_taken(name)
            }
        };

        match at.action {
            AlterTableAction::RenameTable(new_name) => {
                check_reserved_name("table", &new_name)?;
                if relation_taken(&new_name) {
                    return Err(EngineError::new(
                        SqlState::DuplicateTable,
                        format!("relation already exists: {new_name}"),
                    ));
                }
                let old_name = table.name.clone();
                rewrite_stored_expressions(&mut table, |text, columns| {
                    crate::parser::rewrite_table_qualifier(text, columns, &old_name, &new_name)
                })?;
                view_change = Some(ViewAlterChange::RenameRelation(new_name.clone()));
                table.name = new_name;
                rename_table = true;
            }
            AlterTableAction::RenameColumn { old, new } => {
                let Some(ci) = table.columns.iter().position(|c| c.name == old) else {
                    return Err(EngineError::new(
                        SqlState::UndefinedColumn,
                        format!("column does not exist: {old}"),
                    ));
                };
                if table.columns.iter().any(|c| c.name == new) {
                    return Err(EngineError::new(
                        SqlState::DuplicateColumn,
                        format!("column already exists: {new}"),
                    ));
                }
                let table_name = table.name.clone();
                rewrite_stored_expressions(&mut table, |text, columns| {
                    crate::parser::rewrite_column_identifier(text, &table_name, columns, &old, &new)
                })?;
                view_change = Some(ViewAlterChange::RenameColumn {
                    ordinal: ci,
                    new: new.clone(),
                });
                table.columns[ci].name = new;
            }
            AlterTableAction::RenameConstraint { old, new } => {
                let exists = |name: &str, t: &Table| {
                    t.checks.iter().any(|c| c.name == name)
                        || t.indexes
                            .iter()
                            .any(|i| i.is_unique_constraint() && i.name == name)
                        || t.foreign_keys.iter().any(|f| f.name == name)
                        || t.exclusions.iter().any(|e| e.name == name)
                };
                if !exists(&old, &table) {
                    return Err(EngineError::new(
                        SqlState::UndefinedObject,
                        format!("constraint does not exist: {old}"),
                    ));
                }
                if exists(&new, &table) {
                    return Err(EngineError::new(
                        SqlState::DuplicateObject,
                        format!("constraint already exists: {new}"),
                    ));
                }
                for c in &mut table.checks {
                    if c.name == old {
                        c.name = new.clone();
                    }
                }
                for f in &mut table.foreign_keys {
                    if f.name == old {
                        f.name = new.clone();
                    }
                }
                for e in &mut table.exclusions {
                    if e.name == old {
                        e.name = new.clone();
                        e.index = new.clone();
                        index_rename = Some((old.clone(), new.clone()));
                    }
                }
                for i in &mut table.indexes {
                    if (i.is_unique_constraint() || index_rename.is_some()) && i.name == old {
                        i.name = new.clone();
                        index_rename = Some((old.clone(), new.clone()));
                    }
                }
                if index_rename.is_some() {
                    check_reserved_name("constraint", &new)?;
                    if relation_taken(&new) {
                        return Err(EngineError::new(
                            SqlState::DuplicateTable,
                            format!("relation already exists: {new}"),
                        ));
                    }
                }
                table.checks.sort_by_key(|x| x.name.to_string());
                table.indexes.sort_by_key(|x| x.name.to_string());
                table.foreign_keys.sort_by_key(|x| x.name.to_string());
                table.exclusions.sort_by_key(|x| x.name.to_string());
            }
            AlterTableAction::Actions(actions) => {
                let mut actions = std::collections::VecDeque::from(actions);
                while let Some(action) = actions.pop_front() {
                    if let AlterTableEdit::AddColumn {
                        column,
                        checks,
                        uniques,
                        foreign_keys,
                        if_not_exists,
                    } = action
                    {
                        if table.columns.iter().any(|c| c.name == column.name) {
                            if if_not_exists {
                                continue;
                            }
                            return Err(EngineError::new(
                                SqlState::DuplicateColumn,
                                format!("column already exists: {}", column.name),
                            ));
                        }
                        if !foreign_keys.is_empty() && attachment_scope {
                            return Err(EngineError::new(
                                SqlState::FeatureNotSupported,
                                "this constraint is not supported in this table scope",
                            ));
                        }
                        // Earlier index actions already live in `table`; named inline UNIQUE
                        // constraints are queued only after this column resolves. Both reserve their
                        // relation names while an owned serial/identity sequence chooses its name.
                        let mut reserved_relation_names: Vec<String> =
                            table.indexes.iter().map(|i| i.name.clone()).collect();
                        if !column.primary_key {
                            reserved_relation_names
                                .extend(uniques.iter().filter_map(|u| u.name.clone()));
                        }
                        let col = self.build_alter_added_column(
                            &table,
                            &column,
                            &mut pending_serials,
                            &reserved_relation_names,
                            temp_scope,
                            attachment_scope,
                        )?;
                        // A column that takes the table's name captures `(t)` in a stored expression.
                        if col.name == table.name {
                            let table_name = table.name.clone();
                            rewrite_stored_expressions(&mut table, |text, columns| {
                                crate::parser::qualify_whole_row_fields(text, &table_name, columns)
                            })?;
                        }
                        table.columns.push(col.clone());
                        let added_primary_key = col.primary_key;
                        // generated-columns.md §2.2.
                        if added_primary_key && is_virtual(&col) {
                            return Err(virtual_use_error("primary keys"));
                        }
                        if added_primary_key {
                            table.pk = vec![table.columns.len() - 1];
                        }
                        column_sources.push(ColumnSource::Added);
                        type_changed_columns.push(false);
                        let mut added = table.columns.last().unwrap().clone();
                        // A generated ADD COLUMN backfills each row from its expression over the row
                        // as the earlier actions left it — an earlier ADD COLUMN's value included
                        // (generated-columns.md §6.1). A virtual column's slot is NULL.
                        if added.generated.is_some() {
                            let ci = table.columns.len() - 1;
                            self.admit_generated_expr(&mut table, ci)?;
                            added = table.columns[ci].clone();
                            let default = if is_virtual(&added) {
                                virtual_nn_checks.push(ci);
                                None
                            } else {
                                let mut need = vec![false; table.columns.len()];
                                need[ci] = true;
                                self.resolve_generated_exprs(
                                    &table,
                                    Some(&need),
                                    &mut ParamTypes::default(),
                                )?
                                .pop()
                                .unwrap()
                            };
                            row_steps.push(RowStep::Add {
                                col_type: snap.resolve_col_type(&added.ty),
                                column: added,
                                default,
                            });
                        } else {
                            let default = self
                                .resolve_default_exprs(&Table {
                                    name: table.name.clone(),
                                    columns: vec![added.clone()],
                                    pk: Vec::new(),
                                    checks: Vec::new(),
                                    indexes: Vec::new(),
                                    foreign_keys: Vec::new(),
                                    exclusions: Vec::new(),
                                    on_commit: crate::catalog::OnCommit::PreserveRows,
                                    scalar_func: false,
                                })?
                                .pop()
                                .unwrap();
                            row_steps.push(RowStep::Add {
                                col_type: snap.resolve_col_type(&added.ty),
                                column: added,
                                default,
                            });
                        }
                        // Inline constraints are the same definitions as CREATE TABLE. Queue them
                        // immediately after the column so later comma-actions see their effects.
                        for fk in foreign_keys.into_iter().rev() {
                            actions.push_front(AlterTableEdit::AddConstraint(
                                AlterConstraintDef::ForeignKey(fk),
                            ));
                        }
                        for unique in uniques.into_iter().filter(|_| !added_primary_key).rev() {
                            actions.push_front(AlterTableEdit::AddConstraint(
                                AlterConstraintDef::Unique(unique),
                            ));
                        }
                        for check in checks.into_iter().rev() {
                            actions.push_front(AlterTableEdit::AddConstraint(
                                AlterConstraintDef::Check(check),
                            ));
                        }
                        continue;
                    }
                    if let AlterTableEdit::DropColumn {
                        name,
                        if_exists,
                        cascade,
                    } = action
                    {
                        let Some(ci) = table.columns.iter().position(|c| c.name == name) else {
                            if if_exists {
                                continue;
                            }
                            return Err(EngineError::new(
                                SqlState::UndefinedColumn,
                                format!("column does not exist: {name}"),
                            ));
                        };
                        // The 2BP01 Detail lists the column's dependents as the catalog held them
                        // before the statement (error-fields.md §9.11).
                        let col_roots = [DepObject::Column {
                            table: original.name.clone(),
                            column: match column_sources[ci] {
                                ColumnSource::Original(o) => original.columns[o].name.clone(),
                                ColumnSource::Added => name.clone(),
                            },
                        }];
                        if table.pk.contains(&ci) {
                            // Dependents refuse the drop under RESTRICT before the unsupported
                            // primary-key column drop is reached.
                            if !cascade && let Some(detail) = self.dependents_detail(&col_roots) {
                                return Err(EngineError::new(
                                    SqlState::DependentObjectsStillExist,
                                    format!(
                                        "cannot drop column {name} of table {} because other objects depend on it",
                                        table.name
                                    ),
                                )
                                .with_detail(Some(detail))
                                .hinted(error_hint::DROP_CASCADE));
                            }
                            return Err(EngineError::new(
                                SqlState::FeatureNotSupported,
                                "dropping a primary-key column is not supported yet".to_string(),
                            ));
                        }
                        // A generated column reading this one is a dependent (generated-columns.md
                        // §4.4): 2BP01 under RESTRICT; under CASCADE each such column is dropped
                        // first (requeued ahead of this drop), so no stored expression is left
                        // naming the removed column.
                        let gen_deps: Vec<String> = table
                            .columns
                            .iter()
                            .enumerate()
                            .filter(|(j, c)| {
                                *j != ci
                                    && c.generated.as_ref().is_some_and(|g| {
                                        check_referenced_columns(&g.expr, &table.columns)
                                            .contains(&ci)
                                    })
                            })
                            .map(|(_, c)| c.name.clone())
                            .collect();
                        if !gen_deps.is_empty() {
                            if !cascade {
                                return Err(EngineError::new(
                                    SqlState::DependentObjectsStillExist,
                                    format!(
                                        "cannot drop column {name} of table {} because other objects depend on it",
                                        table.name
                                    ),
                                )
                                .with_detail(self.dependents_detail(&col_roots))
                                .hinted(error_hint::DROP_CASCADE));
                            }
                            actions.push_front(AlterTableEdit::DropColumn {
                                name,
                                if_exists,
                                cascade,
                            });
                            for dep in gen_deps.into_iter().rev() {
                                actions.push_front(AlterTableEdit::DropColumn {
                                    name: dep,
                                    if_exists: false,
                                    cascade: false,
                                });
                            }
                            continue;
                        }
                        // A column a view references cannot be dropped (views.md §6): 2BP01. Under
                        // CASCADE those views are dropped, with every view depending on them.
                        if let (ColumnSource::Original(old_ci), Some(vp)) =
                            (&column_sources[ci], &mut view_plan)
                        {
                            let users: Vec<String> =
                                vp.views_using(*old_ci).map(str::to_string).collect();
                            if let Some(view) = users.first()
                                && !cascade
                            {
                                return Err(EngineError::new(
                                    SqlState::DependentObjectsStillExist,
                                    format!(
                                        "cannot drop column {name} of table {} because view {view} depends on it",
                                        original.name
                                    ),
                                )
                                .with_detail(self.dependents_detail(&col_roots))
                                .hinted(error_hint::DROP_CASCADE));
                            }
                            if !users.is_empty() {
                                let closure = self.view_drop_closure_any(users);
                                vp.forget(&closure);
                                cascade_dropped_views.extend(closure);
                            }
                        }
                        // Which checks and indexes reference the column is read from their parsed
                        // expressions, so an unparsed one blocks the drop
                        // (spec/design/unparsable-definitions.md §3.2/§3.4).
                        table.unparsed_error(false)?;
                        let dropped_source = column_sources[ci].clone();
                        // PostgreSQL owns an FK through its local (referencing) columns. Dropping
                        // one removes the whole FK under RESTRICT. A self-FK that uses the column
                        // only on the referenced side remains a dependency.
                        let table_name = table.name.clone();
                        let fk_uses_local_column =
                            |fk: &ForeignKeyConstraint| fk.columns.contains(&ci);
                        let fk_uses_self_ref_column = |fk: &ForeignKeyConstraint| {
                            fk.ref_table == table_name && fk.ref_columns.contains(&ci)
                        };
                        let self_ref_fk_dep = table
                            .foreign_keys
                            .iter()
                            .any(|fk| fk_uses_self_ref_column(fk) && !fk_uses_local_column(fk));
                        let incoming_dep = match column_sources[ci] {
                            ColumnSource::Original(old_ci) => snap.tables.iter().any(|(key, t)| {
                                key != &old_key
                                    && t.foreign_keys.iter().any(|fk| {
                                        fk.ref_table == original.name
                                            && fk.ref_columns.contains(&old_ci)
                                            && !cascade_dropped_column_fks
                                                .contains(&(key.to_string(), fk.name.to_string()))
                                            && !cascade_unique_cols
                                                .iter()
                                                .any(|cols| *cols == sorted_unique(&fk.ref_columns))
                                    })
                            }),
                            ColumnSource::Added => false,
                        };
                        // A partial exclusion whose predicate (but no element) reads the column
                        // depends on it NORMALLY, as in PostgreSQL: RESTRICT refuses, CASCADE drops
                        // the constraint (gist.md §7.1). An element column is an internal one.
                        let exclusion_predicate_dep = table.exclusions.iter().any(|e| {
                            !e.elements.iter().any(|x| x.column == ci)
                                && table.indexes.iter().any(|i| {
                                    i.name == e.index
                                        && i.predicate.as_ref().is_some_and(|p| {
                                            check_referenced_columns(&p.expr, &table.columns)
                                                .contains(&ci)
                                        })
                                })
                        });
                        if !cascade && (self_ref_fk_dep || incoming_dep || exclusion_predicate_dep)
                        {
                            return Err(EngineError::new(
                                SqlState::DependentObjectsStillExist,
                                format!(
                                    "cannot drop column {name} because other objects depend on it"
                                ),
                            )
                            .with_detail(self.dependents_detail(&col_roots))
                            .hinted(error_hint::DROP_CASCADE));
                        }
                        if cascade && let ColumnSource::Original(old_ci) = column_sources[ci] {
                            for (key, child) in snap.tables.iter() {
                                if key == &old_key {
                                    continue;
                                }
                                for fk in &child.foreign_keys {
                                    if fk.ref_table == original.name
                                        && fk.ref_columns.contains(&old_ci)
                                    {
                                        cascade_dropped_column_fks
                                            .insert((key.to_string(), fk.name.to_string()));
                                    }
                                }
                            }
                        }
                        // PostgreSQL treats same-table CHECKs, indexes (including UNIQUE), and
                        // EXCLUDE constraints as internally dependent on their columns. They
                        // disappear even under RESTRICT; CASCADE is for external dependents.
                        let mut removed = Vec::<String>::new();
                        table.checks.retain(|c| {
                            let keep =
                                !check_referenced_columns(&c.expr, &table.columns).contains(&ci);
                            if !keep {
                                removed.push(c.name.to_string());
                            }
                            keep
                        });
                        table.indexes.retain(|ix| {
                            let uses = ix.keys.iter().any(|k| match k {
                                IndexKey::Column(c) => *c == ci,
                                IndexKey::Expr(e) => {
                                    check_referenced_columns(&e.expr, &table.columns).contains(&ci)
                                }
                            }) || ix.predicate.as_ref().is_some_and(|p| {
                                check_referenced_columns(&p.expr, &table.columns).contains(&ci)
                            });
                            if uses {
                                removed.push(ix.name.to_string());
                            }
                            !uses
                        });
                        let indexes = &table.indexes;
                        table.exclusions.retain(|e| {
                            // An element column, or a column of a partial exclusion's predicate
                            // (whose backing index the predicate check above just removed).
                            let uses = e.elements.iter().any(|x| x.column == ci)
                                || !indexes.iter().any(|i| i.name == e.index);
                            if uses {
                                removed.push(e.name.to_string());
                            }
                            !uses
                        });
                        for name in removed {
                            added_constraints.remove(&name);
                        }
                        // A local-side FK is internally owned by the dropped column and disappears
                        // without CASCADE. CASCADE also removes referenced-side-only self-FKs.
                        let mut removed_fks = Vec::<String>::new();
                        table.foreign_keys.retain(|fk| {
                            let remove = fk_uses_local_column(fk)
                                || (cascade && fk_uses_self_ref_column(fk));
                            if remove {
                                removed_fks.push(fk.name.to_string());
                            }
                            !remove
                        });
                        for name in removed_fks {
                            added_constraints.remove(&name);
                        }
                        table.columns.remove(ci);
                        column_sources.remove(ci);
                        type_changed_columns.remove(ci);
                        virtual_nn_checks.retain(|&c| c != ci);
                        for c in &mut virtual_nn_checks {
                            if *c > ci {
                                *c -= 1;
                            }
                        }
                        row_steps.push(RowStep::Drop(ci));
                        for p in &mut table.pk {
                            if *p > ci {
                                *p -= 1;
                            }
                        }
                        for ix in &mut table.indexes {
                            for key in &mut ix.keys {
                                if let IndexKey::Column(c) = key
                                    && *c > ci
                                {
                                    *c -= 1;
                                }
                            }
                        }
                        for fk in &mut table.foreign_keys {
                            for c in &mut fk.columns {
                                if *c > ci {
                                    *c -= 1;
                                }
                            }
                            if fk.ref_table == table.name {
                                for c in &mut fk.ref_columns {
                                    if *c > ci {
                                        *c -= 1;
                                    }
                                }
                            }
                        }
                        for ex in &mut table.exclusions {
                            for el in &mut ex.elements {
                                if el.column > ci {
                                    el.column -= 1;
                                }
                            }
                        }
                        // The owned sequence is part of the dropped column. Remove an existing one
                        // during action processing so later actions see its relation name as free and
                        // cannot advance it through a later DEFAULT before final ordinal remapping.
                        if let ColumnSource::Original(old_ci) = dropped_source {
                            let owned: Vec<String> = snap
                                .sequences_owned_by(&original.name)
                                .into_iter()
                                .filter(|key| {
                                    snap.sequence(key)
                                        .and_then(|seq| seq.owned_by.as_ref())
                                        .is_some_and(|owner| usize::from(owner.column) == old_ci)
                                })
                                .collect();
                            // The views depending on those sequences go with them under CASCADE
                            // (views.md §6.2); under RESTRICT such a view blocks the drop (2BP01).
                            let closure = self.owned_sequence_views(
                                &owned,
                                cascade,
                                &format!("column {name} of table {}", original.name),
                                &col_roots,
                            )?;
                            if !closure.is_empty() {
                                if let Some(vp) = &mut view_plan {
                                    vp.forget(&closure);
                                }
                                cascade_dropped_views.extend(closure);
                            }
                            for key in owned {
                                dropped_owned_sequences.insert(key.clone());
                                self.remove_sequence_routed(&key);
                            }
                        }
                        pending_serials.retain_mut(|seq| {
                            let Some(owner) = &mut seq.owned_by else {
                                return true;
                            };
                            if owner.table != table.name {
                                return true;
                            }
                            if usize::from(owner.column) == ci {
                                return false;
                            }
                            if usize::from(owner.column) > ci {
                                owner.column -= 1;
                            }
                            true
                        });
                        continue;
                    }
                    if let AlterTableEdit::AddPrimaryKey(names) = action {
                        if !table.pk.is_empty() {
                            return Err(EngineError::new(
                                SqlState::InvalidTableDefinition,
                                format!(
                                    "multiple primary keys for table {} are not allowed",
                                    table.name
                                ),
                            ));
                        }
                        let mut pk = Vec::new();
                        for name in names {
                            let Some(ci) = table.columns.iter().position(|c| c.name == name) else {
                                return Err(EngineError::new(
                                    SqlState::UndefinedColumn,
                                    format!("column {name} named in key does not exist"),
                                ));
                            };
                            if pk.contains(&ci) {
                                return Err(EngineError::new(
                                    SqlState::DuplicateColumn,
                                    format!("column {name} appears twice in primary key"),
                                ));
                            }
                            let ty = &table.columns[ci].ty;
                            if !self.type_is_keyable(ty) {
                                return Err(EngineError::new(
                                    SqlState::FeatureNotSupported,
                                    format!(
                                        "a {} primary key is not supported yet",
                                        ty.canonical_name()
                                    ),
                                ));
                            }
                            pk.push(ci);
                        }
                        // generated-columns.md §2.2.
                        if pk.iter().any(|&c| is_virtual(&table.columns[c])) {
                            return Err(virtual_use_error("primary keys"));
                        }
                        for &ci in &pk {
                            table.columns[ci].primary_key = true;
                            table.columns[ci].not_null = true;
                        }
                        table.pk = pk;
                        continue;
                    }
                    if let AlterTableEdit::DropPrimaryKey { cascade } = action {
                        if table.pk.is_empty() {
                            return Err(EngineError::new(
                                SqlState::UndefinedObject,
                                "primary key does not exist".to_string(),
                            ));
                        }
                        let old_pk = sorted_unique(&table.pk);
                        let local_deps = table.foreign_keys.iter().any(|fk| {
                            fk.ref_table == table.name && sorted_unique(&fk.ref_columns) == old_pk
                        });
                        let incoming_deps = snap.tables.iter().any(|(key, child)| {
                            key != &old_key
                                && child.foreign_keys.iter().any(|fk| {
                                    fk.ref_table == original.name
                                        && sorted_unique(&fk.ref_columns) == old_pk
                                })
                        });
                        if !cascade && (local_deps || incoming_deps) {
                            return Err(EngineError::new(
                                SqlState::DependentObjectsStillExist,
                                "cannot drop primary key because other objects depend on it"
                                    .to_string(),
                            )
                            .with_detail(self.dependents_detail(&[DepObject::Index {
                                name: format!("{}_pkey", original.name),
                                table: original.name.clone(),
                                columns: original.pk.clone(),
                            }]))
                            .hinted(error_hint::DROP_CASCADE));
                        }
                        if cascade {
                            table.foreign_keys.retain(|fk| {
                                !(fk.ref_table == table.name
                                    && sorted_unique(&fk.ref_columns) == old_pk)
                            });
                            cascade_unique_cols.push(old_pk);
                        }
                        for &ci in &table.pk {
                            table.columns[ci].primary_key = false;
                        }
                        table.pk.clear();
                        continue;
                    }
                    if let AlterTableEdit::AddConstraint(def) = action {
                        if matches!(
                            &def,
                            AlterConstraintDef::ForeignKey(_) | AlterConstraintDef::Exclude(_)
                        ) {
                            if attachment_scope {
                                return Err(EngineError::new(
                                    SqlState::FeatureNotSupported,
                                    "this constraint is not supported on an attached-database table",
                                ));
                            }
                        }
                        match def {
                            AlterConstraintDef::Check(d) => {
                                reject_check_structure(&d.expr, self.host_registry())?;
                                let (node, ty) = resolve(
                                    &Scope::single(self, &table),
                                    &d.expr,
                                    None,
                                    &mut AggCtx::Forbidden,
                                    &mut ParamTypes::default(),
                                )?;
                                if !matches!(ty, ResolvedType::Bool | ResolvedType::Null) {
                                    return Err(type_error("argument of CHECK must be boolean")
                                        .with_position(d.expr.location().0));
                                }
                                let host_deps =
                                    collect_check_host_deps(&node, self.host_registry())?;
                                let name = if let Some(name) = d.name.clone() {
                                    name
                                } else {
                                    let rs = check_referenced_columns(&d.expr, &table.columns);
                                    let column = match rs.as_slice() {
                                        [i] => Some(table.columns[*i].name.to_string()),
                                        _ => None,
                                    };
                                    choose_object_name(
                                        &table.name,
                                        column.as_deref(),
                                        "check",
                                        |n| {
                                            constraint_name_taken(&table, n)
                                                || schema_constraint_name_taken(&snap, &old_key, n)
                                        },
                                    )
                                };
                                if d.name.is_some() && constraint_name_taken(&table, &name) {
                                    return Err(EngineError::new(
                                        SqlState::DuplicateObject,
                                        format!(
                                            "constraint {name} for relation {} already exists",
                                            table.name
                                        ),
                                    ));
                                }
                                table.checks.push(CheckConstraint {
                                    name: name.clone(),
                                    expr_text: d.text,
                                    expr: d.expr,
                                    unparsed: false,
                                    host_deps,
                                });
                                table.checks.sort_by_key(|x| x.name.to_string());
                                added_constraints.insert(name.to_string());
                            }
                            AlterConstraintDef::Unique(d) => {
                                let mut cols = Vec::new();
                                for n in d.columns {
                                    let Some(ci) = table.columns.iter().position(|c| c.name == n)
                                    else {
                                        return Err(EngineError::new(
                                            SqlState::UndefinedColumn,
                                            format!("column {n} named in key does not exist"),
                                        ));
                                    };
                                    if cols.contains(&ci) {
                                        return Err(EngineError::new(
                                            SqlState::DuplicateColumn,
                                            format!(
                                                "column {n} appears twice in unique constraint"
                                            ),
                                        ));
                                    }
                                    cols.push(ci)
                                }
                                for &ci in &cols {
                                    let ty = &table.columns[ci].ty;
                                    if !self.type_is_keyable(ty) {
                                        return Err(EngineError::new(
                                            SqlState::FeatureNotSupported,
                                            format!(
                                                "a {} unique constraint member is not supported yet",
                                                ty.canonical_name()
                                            ),
                                        ));
                                    }
                                }
                                // generated-columns.md §2.2.
                                if cols.iter().any(|&c| is_virtual(&table.columns[c])) {
                                    return Err(virtual_use_error("unique constraints"));
                                }
                                let name = if let Some(name) = d.name {
                                    check_reserved_name("constraint", &name)?;
                                    if working_relation_taken(
                                        &table,
                                        &pending_serials,
                                        &dropped_owned_sequences,
                                        &name,
                                    ) {
                                        return Err(EngineError::new(
                                            SqlState::DuplicateTable,
                                            format!("relation already exists: {name}"),
                                        ));
                                    }
                                    if constraint_name_taken(&table, &name) {
                                        return Err(EngineError::new(
                                            SqlState::DuplicateObject,
                                            format!(
                                                "constraint {name} for relation {} already exists",
                                                table.name
                                            ),
                                        ));
                                    }
                                    name
                                } else {
                                    let names: Vec<&str> =
                                        cols.iter().map(|&i| &*table.columns[i].name).collect();
                                    let addition = name_addition(&names);
                                    choose_object_name(&table.name, Some(&addition), "key", |n| {
                                        working_relation_taken(
                                            &table,
                                            &pending_serials,
                                            &dropped_owned_sequences,
                                            n,
                                        ) || constraint_name_taken(&table, n)
                                            || schema_constraint_name_taken(&snap, &old_key, n)
                                    })
                                };
                                table.indexes.push(IndexDef {
                                    name: name.clone(),
                                    keys: cols.into_iter().map(IndexKey::Column).collect(),
                                    unique: true,
                                    constraint: true,
                                    kind: IndexKind::Btree,
                                    predicate: None,
                                    host_deps: Vec::new(),
                                    timezone_deps: TimeZoneDeps::default(),
                                    opclass_deps: Vec::new(),
                                    orders: Vec::new(),
                                });
                                table.indexes.sort_by_key(|x| x.name.to_string());
                                added_constraints.insert(name.to_string());
                            }
                            AlterConstraintDef::ForeignKey(d) => {
                                let mut local = Vec::new();
                                for n in d.columns {
                                    let Some(ci) = table.columns.iter().position(|c| c.name == n)
                                    else {
                                        return Err(EngineError::new(
                                            SqlState::UndefinedColumn,
                                            format!("column {n} named in key does not exist"),
                                        ));
                                    };
                                    if local.contains(&ci) {
                                        return Err(EngineError::new(
                                            SqlState::DuplicateColumn,
                                            format!(
                                                "column {n} appears twice in foreign key constraint"
                                            ),
                                        ));
                                    }
                                    local.push(ci)
                                }
                                // The parent takes the temp-first resolution walk and must be of
                                // the table's own kind (42P16, temp-tables.md §8).
                                let parent = if d.ref_table == table.name
                                    && fk_qualifier_in_scope(d.ref_db.as_deref(), temp_scope)
                                {
                                    table.clone()
                                } else {
                                    let (p, parent_temp) =
                                        self.lkp_fk_parent(d.ref_db.as_deref(), &d.ref_table)?;
                                    check_fk_persistence(temp_scope, parent_temp)?;
                                    p.clone()
                                };
                                let refs = if let Some(ns) = d.ref_columns {
                                    let mut r = Vec::new();
                                    for n in ns {
                                        let Some(i) =
                                            parent.columns.iter().position(|c| c.name == n)
                                        else {
                                            return Err(EngineError::new(
                                                SqlState::UndefinedColumn,
                                                format!("column {n} named in key does not exist"),
                                            ));
                                        };
                                        if r.contains(&i) {
                                            return Err(EngineError::new(
                                                SqlState::DuplicateColumn,
                                                format!(
                                                    "column {n} appears twice in foreign key constraint"
                                                ),
                                            ));
                                        }
                                        r.push(i)
                                    }
                                    r
                                } else {
                                    if parent.pk.is_empty() {
                                        return Err(EngineError::new(
                                            SqlState::UndefinedObject,
                                            format!(
                                                "there is no primary key for referenced table {}",
                                                parent.name
                                            ),
                                        ));
                                    }
                                    parent.pk.clone()
                                };
                                if local.len() != refs.len() {
                                    return Err(EngineError::new(
                                        SqlState::InvalidForeignKey,
                                        "number of referencing and referenced columns for foreign key disagree",
                                    ));
                                }
                                let rs = sorted_unique(&refs);
                                if !(sorted_unique(&parent.pk) == rs
                                    || parent.indexes.iter().any(|i| {
                                        i.unique
                                            && i.column_ordinals()
                                                .is_some_and(|x| sorted_unique(&x) == rs)
                                    }))
                                {
                                    return Err(EngineError::new(
                                        SqlState::InvalidForeignKey,
                                        format!(
                                            "there is no unique constraint matching given keys for referenced table {}",
                                            parent.name
                                        ),
                                    ));
                                }
                                let name = if let Some(name) = d.name {
                                    if constraint_name_taken(&table, &name) {
                                        return Err(EngineError::new(
                                            SqlState::DuplicateObject,
                                            format!(
                                                "constraint {name} for relation {} already exists",
                                                table.name
                                            ),
                                        ));
                                    }
                                    name
                                } else {
                                    let names: Vec<&str> =
                                        local.iter().map(|&i| &*table.columns[i].name).collect();
                                    let addition = name_addition(&names);
                                    choose_object_name(&table.name, Some(&addition), "fkey", |n| {
                                        constraint_name_taken(&table, n)
                                            || schema_constraint_name_taken(&snap, &old_key, n)
                                    })
                                };
                                check_fk_generated_actions(
                                    &table,
                                    &local,
                                    fk_action(d.on_delete, "DELETE")?,
                                    fk_action(d.on_update, "UPDATE")?,
                                )?;
                                // generated-columns.md §2.2, after the action rule (PG's order).
                                if local.iter().any(|&c| is_virtual(&table.columns[c])) {
                                    return Err(virtual_use_error("foreign key constraints"));
                                }
                                for (&li, &ri) in local.iter().zip(&refs) {
                                    if !fk_types_comparable(
                                        &table.columns[li].ty,
                                        &parent.columns[ri].ty,
                                    ) {
                                        return Err(EngineError::new(
                                            SqlState::DatatypeMismatch,
                                            format!(
                                                "foreign key constraint {name} cannot be implemented: key columns {} and {} are of incompatible types: {} and {}",
                                                table.columns[li].name,
                                                parent.columns[ri].name,
                                                table.columns[li].ty.canonical_name(),
                                                parent.columns[ri].ty.canonical_name()
                                            ),
                                        ));
                                    }
                                }
                                table.foreign_keys.push(ForeignKeyConstraint {
                                    name: name.clone(),
                                    columns: local,
                                    ref_table: parent.name,
                                    ref_columns: refs,
                                    match_full: d.match_full,
                                    on_delete: fk_action(d.on_delete, "DELETE")?,
                                    on_update: fk_action(d.on_update, "UPDATE")?,
                                });
                                table.foreign_keys.sort_by_key(|x| x.name.to_string());
                                added_constraints.insert(name.to_string());
                            }
                            AlterConstraintDef::Exclude(d) => {
                                let (method, cols, els) = self.resolve_exclusion_definition(
                                    &table,
                                    d.using.as_deref(),
                                    &d.elements,
                                )?;
                                // generated-columns.md §2.2.
                                if cols.iter().any(|&c| is_virtual(&table.columns[c]))
                                    || d.predicate
                                        .as_ref()
                                        .is_some_and(|p| reads_virtual(&p.expr, &table.columns))
                                {
                                    return Err(virtual_use_error("unique constraints"));
                                }
                                // The partial form's predicate (gist.md §7.1), validated as a
                                // partial index's, against the working table.
                                let mut host_deps = Vec::new();
                                let mut timezone_deps = TimeZoneDeps::default();
                                let predicate = match &d.predicate {
                                    Some(p) => Some(self.resolve_index_predicate(
                                        &table,
                                        p,
                                        &mut host_deps,
                                        &mut timezone_deps,
                                    )?),
                                    None => None,
                                };
                                // The functions of its host operators (§7 step 7d).
                                self.exclusion_host_deps(&table, &els, &mut host_deps)?;
                                sort_host_deps(&mut host_deps);
                                timezone_deps.validate()?;
                                let name = if let Some(name) = d.name {
                                    check_reserved_name("constraint", &name)?;
                                    if working_relation_taken(
                                        &table,
                                        &pending_serials,
                                        &dropped_owned_sequences,
                                        &name,
                                    ) {
                                        return Err(EngineError::new(
                                            SqlState::DuplicateTable,
                                            format!("relation already exists: {name}"),
                                        ));
                                    }
                                    if constraint_name_taken(&table, &name) {
                                        return Err(EngineError::new(
                                            SqlState::DuplicateObject,
                                            format!(
                                                "constraint {name} for relation {} already exists",
                                                table.name
                                            ),
                                        ));
                                    }
                                    name
                                } else {
                                    let names: Vec<&str> =
                                        cols.iter().map(|&i| &*table.columns[i].name).collect();
                                    let addition = name_addition(&names);
                                    choose_object_name(&table.name, Some(&addition), "excl", |n| {
                                        working_relation_taken(
                                            &table,
                                            &pending_serials,
                                            &dropped_owned_sequences,
                                            n,
                                        ) || constraint_name_taken(&table, n)
                                            || schema_constraint_name_taken(&snap, &old_key, n)
                                    })
                                };
                                let mut xdef = IndexDef {
                                    name: name.clone(),
                                    keys: cols.into_iter().map(IndexKey::Column).collect(),
                                    unique: false,
                                    constraint: false,
                                    kind: method,
                                    predicate,
                                    host_deps,
                                    timezone_deps,
                                    opclass_deps: Vec::new(),
                                    // An EXCLUDE element takes no ordering option: the backing index is ASC.
                                    orders: Vec::new(),
                                };
                                xdef.opclass_deps = gist_opclass_deps(
                                    &table.columns,
                                    &xdef,
                                    d.elements.iter().map(|el| el.opclass.as_deref()),
                                );
                                table.indexes.push(xdef);
                                table.exclusions.push(ExclusionConstraint {
                                    name: name.clone(),
                                    index: name.clone(),
                                    elements: els,
                                });
                                table.indexes.sort_by_key(|x| x.name.to_string());
                                table.exclusions.sort_by_key(|x| x.name.to_string());
                                added_constraints.insert(name.to_string());
                            }
                        }
                        continue;
                    }
                    if let AlterTableEdit::DropConstraint {
                        name,
                        if_exists,
                        cascade,
                    } = action
                    {
                        let k = name.to_string();
                        let mut found = false;
                        let n = table.checks.len();
                        table.checks.retain(|x| x.name != name);
                        found |= n != table.checks.len();
                        let n = table.foreign_keys.len();
                        table.foreign_keys.retain(|x| x.name != name);
                        found |= n != table.foreign_keys.len();
                        if let Some(e) = table.exclusions.iter().find(|x| x.name == name).cloned() {
                            table.exclusions.retain(|x| x.name != name);
                            table.indexes.retain(|x| x.name != e.index);
                            found = true;
                        }
                        if let Some(ix) = table
                            .indexes
                            .iter()
                            .find(|x| x.is_unique_constraint() && x.name == name)
                            .cloned()
                        {
                            let cols = sorted_unique(&ix.column_ordinals().unwrap());
                            let original_cols: Option<Vec<usize>> = cols
                                .iter()
                                .map(|&col| match column_sources.get(col) {
                                    Some(ColumnSource::Original(old)) => Some(*old),
                                    _ => None,
                                })
                                .collect::<Option<Vec<_>>>()
                                .map(|x| sorted_unique(&x));
                            let local_deps = table
                                .foreign_keys
                                .iter()
                                .filter(|f| {
                                    f.ref_table == table.name
                                        && sorted_unique(&f.ref_columns) == cols
                                })
                                .count();
                            let mut external_deps = 0usize;
                            if let Some(old_cols) = &original_cols {
                                for (key, child) in snap.tables.iter() {
                                    if key == &old_key {
                                        continue;
                                    }
                                    for fk in &child.foreign_keys {
                                        let fk_cols = sorted_unique(&fk.ref_columns);
                                        if fk.ref_table == table.name
                                            && fk_cols == *old_cols
                                            && !cascade_dropped_column_fks
                                                .contains(&(key.to_string(), fk.name.to_string()))
                                            && !cascade_unique_cols.contains(&fk_cols)
                                        {
                                            external_deps += 1;
                                        }
                                    }
                                }
                            }
                            let deps = local_deps + external_deps;
                            if deps > 0 && !cascade {
                                return Err(EngineError::new(
                                    SqlState::DependentObjectsStillExist,
                                    format!(
                                        "cannot drop constraint {name} because other objects depend on it"
                                    ),
                                )
                                .with_detail(self.dependents_detail(&[DepObject::Index {
                                    name: name.clone(),
                                    table: original.name.clone(),
                                    columns: original_cols.clone().unwrap_or_default(),
                                }]))
                                .hinted(error_hint::DROP_CASCADE));
                            }
                            if cascade {
                                if let Some(old_cols) = original_cols {
                                    cascade_unique_cols.push(old_cols);
                                }
                                table.foreign_keys.retain(|f| {
                                    !(f.ref_table == table.name
                                        && sorted_unique(&f.ref_columns) == cols)
                                });
                            }
                            table.indexes.retain(|x| x.name != name);
                            found = true;
                        }
                        if !found && !if_exists {
                            return Err(EngineError::new(
                                SqlState::UndefinedObject,
                                format!("constraint does not exist: {name}"),
                            ));
                        }
                        added_constraints.remove(&k);
                        continue;
                    }
                    let AlterTableEdit::AlterColumn(edit) = action else {
                        unreachable!()
                    };
                    let Some(ci) = table.columns.iter().position(|c| c.name == edit.column) else {
                        return Err(EngineError::new(
                            SqlState::UndefinedColumn,
                            format!("column does not exist: {}", edit.column),
                        ));
                    };
                    match edit.action {
                        AlterColumnKind::SetDefault(_) | AlterColumnKind::DropDefault
                            if table.columns[ci].generated.is_some() =>
                        {
                            // generated-columns.md §6.5: the expression is not a default. DROP
                            // DEFAULT on a virtual column has no hint (DROP EXPRESSION is 0A000).
                            let err = EngineError::new(
                                SqlState::SyntaxError,
                                format!(
                                    "column {} of relation {} is a generated column",
                                    table.columns[ci].name, table.name
                                ),
                            );
                            return Err(if matches!(edit.action, AlterColumnKind::SetDefault(_)) {
                                err.hinted(
                                    "Use ALTER TABLE ... ALTER COLUMN ... SET EXPRESSION instead.",
                                )
                            } else if is_virtual(&table.columns[ci]) {
                                err.no_hint()
                            } else {
                                err.hinted(
                                    "Use ALTER TABLE ... ALTER COLUMN ... DROP EXPRESSION instead.",
                                )
                            });
                        }
                        AlterColumnKind::DropExpression { if_exists } => {
                            // generated-columns.md §6.2: a stored column keeps its stored values; a
                            // virtual one has none to keep (0A000, IF EXISTS or not).
                            if is_virtual(&table.columns[ci]) {
                                return Err(virtual_alter_error(
                                    "ALTER TABLE / DROP EXPRESSION is not supported for virtual generated columns",
                                    &table.columns[ci].name,
                                    &table.name,
                                ));
                            }
                            if table.columns[ci].generated.is_none() {
                                if if_exists {
                                    continue;
                                }
                                return Err(EngineError::new(
                                    SqlState::ObjectNotInPrerequisiteState,
                                    format!(
                                        "column {} of relation {} is not a generated column",
                                        table.columns[ci].name, table.name
                                    ),
                                ));
                            }
                            table.columns[ci].generated = None;
                        }
                        AlterColumnKind::SetExpression { expr, text } => {
                            // generated-columns.md §6.3.
                            if table.columns[ci].generated.is_none() {
                                return Err(EngineError::new(
                                    SqlState::ObjectNotInPrerequisiteState,
                                    format!(
                                        "column {} of relation {} is not a generated column",
                                        table.columns[ci].name, table.name
                                    ),
                                ));
                            }
                            let virtual_col = is_virtual(&table.columns[ci]);
                            if virtual_col && !table.checks.is_empty() {
                                return Err(virtual_alter_error(
                                    "ALTER TABLE / SET EXPRESSION is not supported for virtual generated columns in tables with check constraints",
                                    &table.columns[ci].name,
                                    &table.name,
                                ));
                            }
                            table.columns[ci].generated = Some(DefaultExpr {
                                expr_text: text,
                                expr,
                                unparsed: false,
                                host_deps: Vec::new(),
                            });
                            self.admit_generated_expr(&mut table, ci)?;
                            if virtual_col {
                                virtual_nn_checks.push(ci);
                            } else {
                                // A foreign key referencing the column would need its children
                                // re-checked against the new values: a narrowing (§12).
                                if let ColumnSource::Original(old) = column_sources[ci] {
                                    let referenced = snap.tables.iter().any(|(_, child)| {
                                        child.foreign_keys.iter().any(|fk| {
                                            fk.ref_table == original.name
                                                && fk.ref_columns.contains(&old)
                                        })
                                    });
                                    if referenced {
                                        return Err(EngineError::new(
                                            SqlState::FeatureNotSupported,
                                            format!(
                                                "SET EXPRESSION on column {} that a foreign key references is not supported yet",
                                                table.columns[ci].name
                                            ),
                                        ));
                                    }
                                }
                                let mut need = vec![false; table.columns.len()];
                                need[ci] = true;
                                let value = self
                                    .resolve_generated_exprs(
                                        &table,
                                        Some(&need),
                                        &mut ParamTypes::default(),
                                    )?
                                    .swap_remove(ci)
                                    .expect("a stored generated column resolves");
                                row_steps.push(RowStep::Recompute {
                                    column: ci,
                                    col: Box::new(table.columns[ci].clone()),
                                    col_type: snap.resolve_col_type(&table.columns[ci].ty),
                                    value,
                                });
                                for c in &table.checks {
                                    added_constraints.insert(c.name.to_string());
                                }
                                for i in &table.indexes {
                                    added_constraints.insert(i.name.to_string());
                                }
                                for f in &table.foreign_keys {
                                    added_constraints.insert(f.name.to_string());
                                }
                                for e in &table.exclusions {
                                    added_constraints.insert(e.name.to_string());
                                }
                            }
                        }
                        AlterColumnKind::SetDefault(def) => {
                            if table.columns[ci].identity.is_some() {
                                return Err(EngineError::new(
                                    SqlState::SyntaxError,
                                    "identity column cannot have a default".to_string(),
                                ));
                            }
                            let (value, expr) =
                                self.build_alter_default(&table.columns[ci], &def)?;
                            table.columns[ci].default = value;
                            table.columns[ci].default_expr = expr;
                        }
                        AlterColumnKind::DropDefault => {
                            if table.columns[ci].identity.is_some() {
                                return Err(EngineError::new(
                                    SqlState::SyntaxError,
                                    "identity column cannot drop its default".to_string(),
                                ));
                            }
                            table.columns[ci].default = None;
                            table.columns[ci].default_expr = None;
                        }
                        AlterColumnKind::AddIdentity(spec) => {
                            // alter.md §2.8, PostgreSQL's order: the owned sequence is defined
                            // first (type gate 22023, option errors, the name), then the column's
                            // prerequisites (55000).
                            if attachment_scope {
                                return Err(EngineError::new(
                                    SqlState::FeatureNotSupported,
                                    "a serial / IDENTITY column on an attached-database table is not supported yet",
                                ));
                            }
                            let col = &table.columns[ci];
                            let Some(dtype) = SeqDataType::for_scalar(col.ty.scalar())
                                .filter(|_| col.ty.is_integer())
                            else {
                                return Err(EngineError::new(
                                    SqlState::InvalidParameterValue,
                                    "identity column type must be smallint, integer, or bigint",
                                ));
                            };
                            let mut opts = spec.options.clone();
                            if opts.data_type.is_some() {
                                return Err(EngineError::new(
                                    SqlState::SyntaxError,
                                    "conflicting or redundant options",
                                ));
                            }
                            opts.data_type = Some(dtype.pg_name().to_string());
                            let explicit_name = opts.sequence_name.take();
                            let reserved: Vec<String> =
                                table.indexes.iter().map(|i| i.name.clone()).collect();
                            let seqname = match &explicit_name {
                                Some(n) => n.clone(),
                                None => self.choose_serial_seq_name(
                                    &table.name,
                                    &col.name,
                                    &pending_serials,
                                    &reserved,
                                ),
                            };
                            let seq = build_sequence_def(
                                &seqname,
                                &opts,
                                Some(SeqOwner {
                                    table: table.name.clone(),
                                    column: ci as u16,
                                }),
                            )?;
                            if explicit_name.is_some() {
                                self.check_identity_sequence_name(
                                    &table.name,
                                    &seqname,
                                    &pending_serials,
                                    &reserved,
                                )?;
                            }
                            let col = &table.columns[ci];
                            if !col.not_null {
                                return Err(EngineError::new(
                                    SqlState::ObjectNotInPrerequisiteState,
                                    format!(
                                        "column \"{}\" of relation \"{}\" must be declared NOT NULL before identity can be added",
                                        col.name, table.name
                                    ),
                                ));
                            }
                            if col.identity.is_some() {
                                return Err(EngineError::new(
                                    SqlState::ObjectNotInPrerequisiteState,
                                    format!(
                                        "column \"{}\" of relation \"{}\" is already an identity column",
                                        col.name, table.name
                                    ),
                                ));
                            }
                            // A stored generated column counts as having one (PostgreSQL keeps its
                            // expression as the column's default).
                            if col.default.is_some()
                                || col.default_expr.is_some()
                                || col.generated.is_some()
                            {
                                return Err(EngineError::new(
                                    SqlState::ObjectNotInPrerequisiteState,
                                    format!(
                                        "column \"{}\" of relation \"{}\" already has a default value",
                                        col.name, table.name
                                    ),
                                ));
                            }
                            pending_serials.push(seq);
                            let expr_text = nextval_default_text(&seqname);
                            table.columns[ci].default_expr = Some(DefaultExpr {
                                expr: crate::parser::parse_expression(&expr_text)?,
                                expr_text,
                                unparsed: false,
                                host_deps: Vec::new(),
                            });
                            table.columns[ci].identity = Some(if spec.always {
                                IdentityKind::Always
                            } else {
                                IdentityKind::ByDefault
                            });
                        }
                        AlterColumnKind::SetIdentity {
                            generated,
                            options,
                            restart,
                        } => {
                            if table.columns[ci].identity.is_none() {
                                return Err(not_identity_column(&table, ci));
                            }
                            if options != SeqOptions::default() || restart.is_some() {
                                let dtype = SeqDataType::for_scalar(table.columns[ci].ty.scalar())
                                    .expect("identity column is integer");
                                match identity_sequence_slot(
                                    &snap,
                                    &original.name,
                                    &table,
                                    ci,
                                    match column_sources[ci] {
                                        ColumnSource::Original(o) => Some(o),
                                        ColumnSource::Added => None,
                                    },
                                    &pending_serials,
                                    &dropped_owned_sequences,
                                ) {
                                    IdentitySeqSlot::Pending(si) => {
                                        pending_serials[si] = apply_seq_alter(
                                            &pending_serials[si],
                                            &options,
                                            restart,
                                            dtype,
                                        )?;
                                    }
                                    IdentitySeqSlot::Existing(key) => {
                                        let current = self
                                            .sequence(&key)
                                            .cloned()
                                            .expect("identity owned sequence exists");
                                        self.put_sequence_routed(apply_seq_alter(
                                            &current, &options, restart, dtype,
                                        )?);
                                    }
                                }
                            }
                            if let Some(always) = generated {
                                table.columns[ci].identity = Some(if always {
                                    IdentityKind::Always
                                } else {
                                    IdentityKind::ByDefault
                                });
                            }
                        }
                        AlterColumnKind::DropIdentity { if_exists } => {
                            if table.columns[ci].identity.is_none() {
                                if if_exists {
                                    continue;
                                }
                                return Err(not_identity_column(&table, ci));
                            }
                            match identity_sequence_slot(
                                &snap,
                                &original.name,
                                &table,
                                ci,
                                match column_sources[ci] {
                                    ColumnSource::Original(o) => Some(o),
                                    ColumnSource::Added => None,
                                },
                                &pending_serials,
                                &dropped_owned_sequences,
                            ) {
                                IdentitySeqSlot::Pending(si) => {
                                    pending_serials.remove(si);
                                }
                                IdentitySeqSlot::Existing(key) => {
                                    // A view depending on the sequence blocks the drop (2BP01;
                                    // views.md §6.2).
                                    self.owned_sequence_views(
                                        std::slice::from_ref(&key),
                                        false,
                                        &format!("sequence {key}"),
                                        &[DepObject::Sequence(key.clone())],
                                    )?;
                                    dropped_owned_sequences.insert(key.clone());
                                    self.remove_sequence_routed(&key);
                                }
                            }
                            table.columns[ci].identity = None;
                            table.columns[ci].default = None;
                            table.columns[ci].default_expr = None;
                        }
                        AlterColumnKind::SetNotNull => table.columns[ci].not_null = true,
                        AlterColumnKind::DropNotNull => {
                            if table.columns[ci].identity.is_some() {
                                return Err(EngineError::new(
                                    SqlState::SyntaxError,
                                    "identity column cannot drop not null".to_string(),
                                ));
                            }
                            if table.columns[ci].primary_key {
                                return Err(EngineError::new(
                                    SqlState::InvalidTableDefinition,
                                    "column is in a primary key".to_string(),
                                ));
                            }
                            table.columns[ci].not_null = false;
                        }
                        AlterColumnKind::SetType {
                            type_name,
                            type_mod,
                            using,
                        } => {
                            // generated-columns.md §6.4/§6.6: a generated column's own type takes no
                            // USING (42611, PostgreSQL's rule), and a column a generated column reads
                            // cannot change type (0A000).
                            if table.columns[ci].generated.is_some() && using.is_some() {
                                return Err(EngineError::new(
                                    SqlState::InvalidColumnDefinition,
                                    "cannot specify USING when altering type of generated column",
                                )
                                .with_detail(Some(format!(
                                    "Column \"{}\" is a generated column.",
                                    table.columns[ci].name
                                ))));
                            }
                            if let Some(g) = generated_reader_of(&table, ci) {
                                return Err(EngineError::new(
                                    SqlState::FeatureNotSupported,
                                    "cannot alter type of a column used by a generated column",
                                )
                                .with_detail(Some(format!(
                                    "Column \"{}\" is used by generated column \"{}\".",
                                    table.columns[ci].name, table.columns[g].name
                                ))));
                            }
                            // A column a view references cannot change type (views.md §6); checked
                            // after every action, so a view a DROP COLUMN … CASCADE drops does not
                            // block it.
                            if let ColumnSource::Original(old_ci) = &column_sources[ci] {
                                view_type_checks.push(*old_ci);
                            }
                            let old_column = table.columns[ci].clone();
                            let mut target = self.build_alter_added_column(
                                &table,
                                &crate::ast::ColumnDef {
                                    name: table.columns[ci].name.clone(),
                                    type_name: type_name.clone(),
                                    type_pos: SrcPos::NONE,
                                    type_mod: type_mod.clone(),
                                    primary_key: false,
                                    not_null: false,
                                    default: None,
                                    identity: None,
                                    generated: None,
                                    collation: None,
                                },
                                &mut Vec::new(),
                                &[],
                                temp_scope,
                                attachment_scope,
                            )?;
                            if old_column.primary_key && !self.type_is_keyable(&target.ty) {
                                return Err(EngineError::new(
                                    SqlState::FeatureNotSupported,
                                    format!(
                                        "a {} primary key is not supported yet",
                                        target.ty.canonical_name()
                                    ),
                                ));
                            }
                            if table.columns[ci].identity.is_some()
                                && (!target.ty.is_integer() || target.domain.is_some())
                            {
                                return Err(EngineError::new(
                                    SqlState::InvalidParameterValue,
                                    "identity column type must be smallint, integer, or bigint"
                                        .to_string(),
                                ));
                            }
                            // A virtual generated column keeps a NULL slot: its new type passes the
                            // virtual rule, its expression coerces to it, and its reads see the new
                            // type (generated-columns.md §6.4).
                            if is_virtual(&old_column) {
                                self.check_virtual_column_type(
                                    &old_column.name,
                                    &target.ty,
                                    target.domain.as_ref(),
                                )?;
                                target.generated = old_column.generated.clone();
                                target.generated_virtual = true;
                                target.not_null = old_column.not_null;
                                self.check_generated_retype(&table, ci, &mut target)?;
                                table.columns[ci] = target;
                                type_changed_columns[ci] = true;
                                virtual_nn_checks.push(ci);
                                // The slot stays NULL, but the leaves re-encode under the new type.
                                row_steps.push(RowStep::SetType {
                                    column: ci,
                                    value: RExpr::ConstNull,
                                });
                                for c in &table.checks {
                                    added_constraints.insert(c.name.to_string());
                                }
                                continue;
                            }
                            // Without USING, convert to the unbounded base first. The assignment
                            // node checks the length before any character can be lost (alter.md
                            // §3.3), a domain's own checks following it (domain.md §3). A retained
                            // default is checked at its normal store site, with USING too.
                            let erased = self.read_snap().erase_decl(&type_name, &type_mod)?;
                            let has_length = target.varchar_len.is_some();
                            let unbounded = match &erased {
                                Some(er) => er.type_name.clone(),
                                None => type_name.clone(),
                            };
                            let assign_length = has_length && using.is_none();
                            let (cast_type, cast_mod) = if assign_length {
                                (unbounded.clone(), None)
                            } else {
                                (type_name.clone(), type_mod.clone())
                            };
                            let source = using.unwrap_or_else(|| {
                                Expr::Column(table.columns[ci].name.clone(), SrcPos::NONE)
                            });
                            let cast = Expr::Cast {
                                inner: Box::new(source),
                                type_name: cast_type,
                                type_mod: cast_mod,
                                pos: SrcPos::NONE,
                                cast_pos: SrcPos::NONE,
                                type_pos: SrcPos::NONE,
                                noop: Default::default(),
                            };
                            let (value, ty) = resolve(
                                &Scope::single(self, &table),
                                &cast,
                                None,
                                &mut AggCtx::Forbidden,
                                &mut ParamTypes::default(),
                            )?;
                            if ty != resolved_type_of_col(&target.ty, self) {
                                return Err(type_error(format!(
                                    "USING expression is not of type {}",
                                    target.ty.canonical_name()
                                )));
                            }
                            let value = if assign_length {
                                let value = RExpr::AssignCoerce {
                                    inner: Box::new(value),
                                    col_type: Box::new(snap.resolve_col_type(&target.ty)),
                                    typmod: Typmod::of_column(&target),
                                    column: target.name.clone(),
                                };
                                match (&erased, self.column_domain_plan(&target)?) {
                                    (Some(er), Some(plan)) => RExpr::DomainCoerce {
                                        inner: Box::new(value),
                                        plan,
                                        label: Some(er.domain.type_text()),
                                        base: None,
                                    },
                                    _ => value,
                                }
                            } else {
                                value
                            };
                            // A stored generated column converts its stored values like any column
                            // and keeps its expression, which must coerce to the new type
                            // (generated-columns.md §6.4).
                            if old_column.generated.is_some() {
                                target.generated = old_column.generated.clone();
                                self.check_generated_retype(&table, ci, &mut target)?;
                            }
                            target.primary_key = table.columns[ci].primary_key;
                            target.not_null = table.columns[ci].not_null;
                            target.identity = table.columns[ci].identity;
                            if let Some(default) = old_column.default.clone() {
                                let default_table = Table {
                                    name: table.name.clone(),
                                    columns: vec![old_column.clone()],
                                    pk: Vec::new(),
                                    checks: Vec::new(),
                                    indexes: Vec::new(),
                                    foreign_keys: Vec::new(),
                                    exclusions: Vec::new(),
                                    on_commit: crate::catalog::OnCommit::PreserveRows,
                                    scalar_func: false,
                                };
                                // A domain target converts the constant to its erased base: the
                                // domain's constraints apply when the default is applied, not now
                                // (domain.md §4).
                                let default_mod = match &erased {
                                    _ if has_length => None,
                                    Some(er) => er.type_mod.clone(),
                                    None => type_mod.clone(),
                                };
                                let default_cast = Expr::Cast {
                                    inner: Box::new(Expr::Column(
                                        old_column.name.clone(),
                                        SrcPos::NONE,
                                    )),
                                    type_name: unbounded.clone(),
                                    type_mod: default_mod,
                                    pos: SrcPos::NONE,
                                    cast_pos: SrcPos::NONE,
                                    type_pos: SrcPos::NONE,
                                    noop: Default::default(),
                                };
                                let (node, _) = resolve(
                                    &Scope::single(self, &default_table),
                                    &default_cast,
                                    None,
                                    &mut AggCtx::Forbidden,
                                    &mut ParamTypes::default(),
                                )?;
                                let rng = self.session.statement_rng();
                                let env = EvalEnv {
                                    exec: self,
                                    params: &[],
                                    outer: &[],
                                    rng: &rng,
                                    ctes: CteCtx::empty(),
                                    host_batch: None,
                                };
                                let mut default_meter = self.session.new_meter();
                                let converted = node.eval(&[default], &env, &mut default_meter)?;
                                prep_cost += default_meter.accrued;
                                if target.ty.is_enum()
                                    || matches!(
                                        target.ty,
                                        Type::Composite(_) | Type::Array(_) | Type::Range(_)
                                    )
                                    || target.domain.is_some()
                                    || has_length
                                {
                                    // Keep a literal expression when assignment must still check
                                    // the length, as for an enum, a container (whose default is
                                    // always an expression, constraints.md §2) or a domain
                                    // (enum.md §4, domain.md §7).
                                    if !matches!(converted, Value::Null) {
                                        let expr_text = converted.sql_literal();
                                        let expr = crate::parser::parse_expression(&expr_text)?;
                                        target.default_expr = Some(DefaultExpr {
                                            expr_text,
                                            expr,
                                            unparsed: false,
                                            host_deps: Vec::new(),
                                        });
                                    }
                                } else {
                                    target.default = Some(converted);
                                }
                            } else if let Some(default) = old_column.default_expr.clone() {
                                if default.unparsed {
                                    return Err(unparsable_default_error(
                                        &original.name,
                                        &old_column.name,
                                    ));
                                }
                                let (default_type, default_mod) = if has_length {
                                    (&unbounded, None)
                                } else {
                                    (&type_name, type_mod.clone())
                                };
                                // An array, range or composite written as a string literal is read
                                // as the old type first, bare, when the base type changes.
                                let string_literal =
                                    matches!(default.expr, Expr::Literal(Literal::Text(_), _));
                                let container = matches!(
                                    old_column.ty,
                                    Type::Array(_) | Type::Range(_) | Type::Composite(_)
                                );
                                let default =
                                    if string_literal && container && old_column.ty != target.ty {
                                        default_as(default, &old_column.ty.canonical_name(), None)?
                                    } else {
                                        default
                                    };
                                let default = default_as(default, default_type, default_mod)?;
                                resolve(
                                    &Scope::empty(self),
                                    &default.expr,
                                    None,
                                    &mut AggCtx::Forbidden,
                                    &mut ParamTypes::default(),
                                )?;
                                target.default_expr = Some(default);
                            }
                            if old_column.identity.is_some() {
                                let old_dtype = SeqDataType::for_scalar(old_column.ty.scalar())
                                    .expect("identity column is integer");
                                let new_dtype = SeqDataType::for_scalar(target.ty.scalar())
                                    .expect("identity column is integer");
                                match identity_sequence_slot(
                                    &snap,
                                    &original.name,
                                    &table,
                                    ci,
                                    match column_sources[ci] {
                                        ColumnSource::Original(o) => Some(o),
                                        ColumnSource::Added => None,
                                    },
                                    &pending_serials,
                                    &dropped_owned_sequences,
                                ) {
                                    IdentitySeqSlot::Pending(si) => {
                                        pending_serials[si] = retype_identity_sequence(
                                            &pending_serials[si],
                                            old_dtype,
                                            new_dtype,
                                        )?;
                                    }
                                    IdentitySeqSlot::Existing(key) => {
                                        let current = self
                                            .sequence(&key)
                                            .cloned()
                                            .expect("identity owned sequence exists");
                                        self.put_sequence_routed(retype_identity_sequence(
                                            &current, old_dtype, new_dtype,
                                        )?);
                                    }
                                }
                            }
                            table.columns[ci] = target;
                            type_changed_columns[ci] = true;
                            type_changed = true;
                            row_steps.push(RowStep::SetType { column: ci, value });
                            for c in &table.checks {
                                added_constraints.insert(c.name.to_string());
                            }
                            for i in &table.indexes {
                                added_constraints.insert(i.name.to_string());
                            }
                            for f in &table.foreign_keys {
                                added_constraints.insert(f.name.to_string());
                            }
                            for e in &table.exclusions {
                                added_constraints.insert(e.name.to_string());
                            }
                        }
                    }
                }
            }
        }
        if let Some(vp) = &view_plan
            && view_type_checks.iter().any(|&o| vp.view_using(o).is_some())
        {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                "cannot alter type of a column used by a view",
            ));
        }

        if type_changed {
            for fk in &table.foreign_keys {
                let parent = if fk.ref_table == table.name {
                    &table
                } else {
                    snap.table(&fk.ref_table).expect("existing FK parent")
                };
                for (&local, &referenced) in fk.columns.iter().zip(&fk.ref_columns) {
                    if !fk_types_comparable(
                        &table.columns[local].ty,
                        &parent.columns[referenced].ty,
                    ) {
                        return Err(type_error(format!(
                            "foreign key constraint {} cannot be implemented: key columns {} and {} are of incompatible types: {} and {}",
                            fk.name,
                            table.columns[local].name,
                            parent.columns[referenced].name,
                            table.columns[local].ty.canonical_name(),
                            parent.columns[referenced].ty.canonical_name(),
                        )));
                    }
                }
            }
            for (key, child) in snap.tables.iter() {
                if key == &old_key {
                    continue;
                }
                for fk in &child.foreign_keys {
                    if fk.ref_table != original.name {
                        continue;
                    }
                    if cascade_dropped_column_fks.contains(&(key.to_string(), fk.name.to_string()))
                        || cascade_unique_cols
                            .iter()
                            .any(|cols| *cols == sorted_unique(&fk.ref_columns))
                    {
                        continue;
                    }
                    for (&local, &old_ref) in fk.columns.iter().zip(&fk.ref_columns) {
                        let Some(new_ref) = column_sources.iter().position(
                            |s| matches!(s, ColumnSource::Original(old) if *old == old_ref),
                        ) else {
                            continue;
                        };
                        if !fk_types_comparable(
                            &child.columns[local].ty,
                            &table.columns[new_ref].ty,
                        ) {
                            return Err(type_error(format!(
                                "foreign key constraint {} cannot be implemented: key columns {} and {} are of incompatible types: {} and {}",
                                fk.name,
                                child.columns[local].name,
                                table.columns[new_ref].name,
                                child.columns[local].ty.canonical_name(),
                                table.columns[new_ref].ty.canonical_name(),
                            )));
                        }
                    }
                }
            }
        }

        // Every surviving index on a retyped column must still admit the new type — the CREATE INDEX
        // column gate, checked before any row is rewritten, as PostgreSQL re-creates the index under
        // the new type before its table rewrite (alter.md §3.3).
        for index in &table.indexes {
            for key in &index.keys {
                if let IndexKey::Column(ci) = key
                    && type_changed_columns[*ci]
                {
                    self.check_index_column_type(index.kind, &table.columns[*ci].ty)?;
                }
            }
        }
        // A GiST exclusion over a retyped column re-resolves its operators under the new type, as
        // PostgreSQL re-creates the constraint, and a GiST index re-records its host opclasses
        // (builtin-registration.md §7 steps 7c–7d).
        let had_host_gist = |ci: usize| match column_sources[ci] {
            ColumnSource::Original(src) => {
                matches!(&original.columns[src].ty, Type::Host(h) if h.layout.gist)
            }
            ColumnSource::Added => false,
        };
        self.retype_gist_definitions(&mut table, &type_changed_columns, had_host_gist)?;
        // Only expressions whose inputs changed can choose a new overload.
        let reads_retyped = |e: &Expr, columns: &[Column]| {
            check_referenced_columns(e, columns)
                .iter()
                .any(|&i| type_changed_columns[i])
        };
        if type_changed {
            for i in 0..table.indexes.len() {
                let ix = &table.indexes[i];
                let affected =
                    |e: &IndexKeyExpr| e.unparsed || reads_retyped(&e.expr, &table.columns);
                if ix.predicate.as_ref().is_some_and(affected)
                    || ix
                        .keys
                        .iter()
                        .any(|k| matches!(k, IndexKey::Expr(e) if affected(e)))
                {
                    table.indexes[i] = self.readmit_index_def(&table, ix, false)?;
                }
            }
        }
        let page_size = at
            .db
            .as_deref()
            .filter(|q| !matches!(q.to_string().as_str(), "main" | "temp"))
            .map(|q| self.attach_page_size(q))
            .unwrap_or(self.page_size);
        let rewrite_needed = column_sources.len() != original.columns.len()
            || column_sources
                .iter()
                .enumerate()
                .any(|(i, source)| !matches!(source, ColumnSource::Original(old) if *old == i));
        let pk_rekeyed = table.pk.len() != original.pk.len()
            || table.pk.iter().zip(&original.pk).any(|(&next, &old)| {
                !matches!(column_sources.get(next), Some(ColumnSource::Original(source)) if *source == old)
			})
			|| table
				.pk
				.iter()
				.any(|&column| type_changed_columns[column]);
        let table_rewrite_needed = rewrite_needed || !row_steps.is_empty() || pk_rekeyed;
        let clear_statistics = row_steps.iter().any(|step| {
            matches!(
                step,
                RowStep::Drop(_) | RowStep::SetType { .. } | RowStep::Recompute { .. }
            )
        });
        let rewrite_col_types: Option<Vec<ColType>> = table_rewrite_needed.then(|| {
            let main = self.read_snap();
            table
                .columns
                .iter()
                .map(|c| main.store_col_type(c))
                .collect()
        });
        // The shape the rewrite's compression attempts are counted under: the rewritten table's
        // stored shape, so a key column the leaf does not store has no weight (format.md "Record").
        let rewrite_shape = rewrite_col_types
            .as_ref()
            .map(|cols| crate::format::LeafShape::table(cols.clone(), &table.pk));
        let mut meter = self.session.new_meter();
        meter.charge_nested(prep_cost);
        meter.checkpoint()?;
        let mut rewrite_entries: Option<Vec<(Vec<u8>, Row)>> = None;
        let mut rewrite_next_rowid = 0i64;
        // Make owned sequences (ADD COLUMN serial/identity, ADD IDENTITY) visible to their
        // synthesized nextval defaults. Statement-level rollback restores the prior working root if
        // any later validation fails.
        for seq in pending_serials.iter().cloned() {
            match at.db.as_deref().map(str::to_string) {
                None if temp_scope => self.temp_working_mut().put_sequence(seq),
                None => self.working_mut().put_sequence(seq),
                Some(q) if q == "temp" => self.temp_working_mut().put_sequence(seq),
                Some(q) if q == "main" => self.working_mut().put_sequence(seq),
                Some(q) => self.attach_write_snap(&q).put_sequence(seq),
            }
        }
        if table_rewrite_needed {
            let old_mask = vec![true; original.columns.len()];
            let store = self.store_scoped(at.db.as_deref(), &original.name);
            let rewrite_cap = store.cap();
            let (mut rows, pages, slabs) = store.scan_with_units(&old_mask)?;
            rewrite_next_rowid = store.next_rowid();
            if pk_rekeyed && table.pk.is_empty() {
                rewrite_next_rowid = 0;
            }
            meter.charge_block(pages, slabs);
            let rng = self.session.statement_rng();
            let env = EvalEnv {
                exec: self,
                params: &[],
                outer: &[],
                rng: &rng,
                ctes: CteCtx::empty(),
                host_batch: None,
            };
            let pk: Vec<(usize, Type)> = table
                .pk
                .iter()
                .map(|&i| (i, table.columns[i].ty.clone()))
                .collect();
            // Resolved column types for the NEW table shape (parallel to `table.columns`) — the
            // vehicle a composite PK key encoder needs when this rewrite re-keys rows (§2.15).
            let col_types: Vec<ColType> = table
                .columns
                .iter()
                .map(|c| self.read_snap().resolve_col_type(&c.ty))
                .collect();
            let colls = self.column_collations(&table.columns);
            let mut seen_keys = std::collections::HashSet::new();
            let mut compress_units = 0i64;
            for (key, row) in &mut rows {
                meter.checkpoint()?;
                meter.charge(COSTS.storage_row_read);
                // A large value stays deferred: a step's expression reads it through the
                // evaluator's demand fault, and one the rewrite copies unchanged keeps its stored
                // form and chain (large-values.md §15.2), settled below once the row's key is known.
                store.resolve_inline_columns(row)?;
                for step in &row_steps {
                    match step {
                        RowStep::Add {
                            column,
                            col_type,
                            default,
                        } => {
                            // A virtual generated column's slot is NULL (generated-columns.md
                            // §6.1); its NOT NULL is verified after the rewrite.
                            if is_virtual(column) {
                                row.push(Value::Null);
                                continue;
                            }
                            // A generated column's `default` is its expression over the row
                            // as built so far (generated-columns.md §6.1).
                            let value = match (&column.generated, default) {
                                (Some(_), Some(rx)) => rx.eval(row, &env, &mut meter)?,
                                _ => {
                                    self.eval_default(column, default.as_ref(), &rng, &mut meter)?
                                }
                            };
                            let value = self.metered_store(&mut meter, |iz| {
                                coerce_for_store(
                                    value,
                                    col_type,
                                    Typmod::of_column(column),
                                    column.not_null,
                                    &column.name,
                                    iz,
                                )
                            })?;
                            // Each existing row's new value is checked (domain.md §4).
                            self.enforce_column_domain(column, &value, &rng, &mut meter)?;
                            row.push(value);
                        }
                        RowStep::Drop(column) => {
                            row.remove(*column);
                        }
                        RowStep::SetType { column, value } => {
                            row[*column] = value.eval(row, &env, &mut meter)?;
                        }
                        RowStep::Recompute {
                            column,
                            col,
                            col_type,
                            value,
                        } => {
                            let v = value.eval(row, &env, &mut meter)?;
                            let v = if matches!(v, Value::Null) {
                                Value::Null
                            } else {
                                self.metered_store(&mut meter, |iz| {
                                    coerce_for_store(
                                        v,
                                        col_type,
                                        Typmod::of_column(col),
                                        false,
                                        &col.name,
                                        iz,
                                    )
                                })
                                .map_err(|e| assignment_hint(e.with_table(&table.name)))?
                            };
                            self.enforce_column_domain(col, &v, &rng, &mut meter)?;
                            row[*column] = v;
                        }
                    }
                }
                let next_row = std::mem::take(row);
                for (i, value) in next_row.iter().enumerate() {
                    if table.columns[i].not_null
                        && !is_virtual(&table.columns[i])
                        && matches!(value, Value::Null)
                    {
                        return Err(EngineError::not_null_violation(&table.columns[i].name));
                    }
                }
                *row = next_row;
                // A key member is resolved before the key is encoded from it.
                for &k in &table.pk {
                    if let Some(Value::Unfetched(u)) = row.get(k) {
                        row[k] = crate::format::resolve_unfetched_self(u)?;
                    }
                }
                if pk_rekeyed {
                    if pk.is_empty() {
                        *key = crate::encoding::encode_int(ScalarType::Int64, rewrite_next_rowid);
                        rewrite_next_rowid += 1;
                    } else {
                        *key = encode_pk_key(&pk, &col_types, &colls, row)?;
                    }
                    if !seen_keys.insert(key.clone()) {
                        let pk_ords: Vec<usize> = pk.iter().map(|(o, _)| *o).collect();
                        return Err(EngineError::unique_violation(
                            &table.name,
                            pkey_name(&table.name),
                        )
                        .with_detail(self.pk_detail(
                            &table.name,
                            &table.columns,
                            &pk_ords,
                            row,
                            DUPLICATED,
                        )));
                    }
                }
                let shape = rewrite_shape.as_ref().expect("rewrite leaf shape");
                // A copied large value of a non-key column stays deferred where the new row's plan
                // stores it in its stored form; every other deferred value is resolved, unmetered.
                crate::storage::TableStore::settle_rewritten(
                    shape,
                    &table.pk,
                    key,
                    row,
                    rewrite_cap,
                    self.compress_memo(),
                )?;
                compress_units += crate::format::record_compress_units(
                    shape,
                    key,
                    row,
                    rewrite_cap,
                    self.compress_memo(),
                ) as i64;
            }
            meter.charge(COSTS.value_compress * compress_units);
            meter.checkpoint()?;
            rewrite_entries = Some(rows);
        }

        let mut mask = vec![false; original.columns.len()];
        let mut not_null_names = vec![None::<String>; original.columns.len()];
        for (i, source) in column_sources.iter().enumerate() {
            if let ColumnSource::Original(old) = source
                && !original.columns[*old].not_null
                && table.columns[i].not_null
            {
                // A virtual column's NOT NULL reads its expression (generated-columns.md §4.1).
                if is_virtual(&table.columns[i]) {
                    if !virtual_nn_checks.contains(&i) {
                        virtual_nn_checks.push(i);
                    }
                    continue;
                }
                mask[*old] = true;
                not_null_names[*old] = Some(table.columns[i].name.clone());
            }
        }
        if mask.iter().any(|x| *x) {
            let store = self.store_scoped(at.db.as_deref(), &original.name);
            let (entries, pages, slabs) = store.scan_with_units(&mask)?;
            meter.charge_block(pages, slabs);
            for (_, mut row) in entries {
                meter.checkpoint()?;
                meter.charge(COSTS.storage_row_read);
                store.resolve_inline_columns(&mut row)?;
                for (i, check) in mask.iter().enumerate() {
                    if *check && matches!(row[i], Value::Null) {
                        return Err(EngineError::not_null_violation(
                            not_null_names[i].as_deref().unwrap(),
                        ));
                    }
                }
            }
        }
        // Virtual generated columns' NOT NULL (generated-columns.md §4.1): evaluated over every row
        // for a column this statement added, re-expressed, retyped or made NOT NULL, and for every
        // virtual NOT NULL column when the table is rewritten (PostgreSQL's phase-3 scan).
        if table_rewrite_needed {
            for (i, c) in table.columns.iter().enumerate() {
                if is_virtual(c) && c.not_null && !virtual_nn_checks.contains(&i) {
                    virtual_nn_checks.push(i);
                }
            }
        }
        virtual_nn_checks.retain(|&i| table.columns[i].not_null && is_virtual(&table.columns[i]));
        virtual_nn_checks.sort_unstable();
        if !virtual_nn_checks.is_empty() {
            let scope = Scope::single(self, &table);
            let mut nodes = Vec::with_capacity(virtual_nn_checks.len());
            for &i in &virtual_nn_checks {
                let name = table.columns[i].name.clone();
                nodes.push((i, collect_column(&scope, &AggCtx::Forbidden, i, &name)?.0));
            }
            let store = self.store_scoped(at.db.as_deref(), &original.name);
            let rows = match &rewrite_entries {
                Some(rows) => rows.clone(),
                None => {
                    let all_mask = vec![true; table.columns.len()];
                    let (rows, pages, slabs) = store.scan_with_units(&all_mask)?;
                    meter.charge_block(pages, slabs);
                    rows
                }
            };
            let rng = self.session.statement_rng();
            let env = EvalEnv {
                exec: self,
                params: &[],
                outer: &[],
                rng: &rng,
                ctes: CteCtx::empty(),
                host_batch: None,
            };
            for (_, mut row) in rows {
                meter.checkpoint()?;
                if rewrite_entries.is_none() {
                    meter.charge(COSTS.storage_row_read);
                }
                store.resolve_inline_columns(&mut row)?;
                for (i, node) in &nodes {
                    if matches!(node.eval(&row, &env, &mut meter)?, Value::Null) {
                        return Err(EngineError::not_null_violation(&table.columns[*i].name));
                    }
                }
            }
        }
        let mut constraint_entries =
            std::collections::HashMap::<String, Vec<(Vec<u8>, usize)>>::new();
        if !added_constraints.is_empty() {
            // Presence in this map is also the publication-time identity marker for a newly-added
            // backing index. Seed empty indexes so DROP+ADD name reuse cannot retain the old store.
            for ix in table
                .indexes
                .iter()
                .filter(|ix| added_constraints.contains(&ix.name))
            {
                constraint_entries.insert(ix.name.to_string(), Vec::new());
            }
            let store = self.store_scoped(at.db.as_deref(), &original.name);
            let rows = if let Some(rows) = &rewrite_entries {
                rows.clone()
            } else {
                let all_mask = vec![true; table.columns.len()];
                let (rows, pages, slabs) = store.scan_with_units(&all_mask)?;
                meter.charge_block(pages, slabs);
                rows
            };
            // Only the checks this statement validates (an ADD CONSTRAINT, or every check after ALTER
            // COLUMN TYPE) are resolved, so an existing stale check never blocks an unrelated ADD
            // (spec/design/extensibility.md §7.1.2). Each validated check is evaluated against EVERY
            // row with the current host-function implementations below, so its dependency list is
            // re-collected from this end-state resolution rather than verified: that is the rebuild a
            // DROP + ADD performs, and it lets a type change select a different host overload.
            let mut checks: Vec<(String, RExpr)> = Vec::new();
            for i in 0..table.checks.len() {
                if !added_constraints.contains(&table.checks[i].name.to_string()) {
                    continue;
                }
                if table.checks[i].unparsed {
                    return Err(unparsable_check_error(&table.name, &table.checks[i].name));
                }
                let check = &table.checks[i];
                let bindings = if reads_retyped(&check.expr, &table.columns) {
                    Cow::Borrowed(self.host_registry())
                } else {
                    self.host_registry()
                        .bind_signatures(&check.host_deps, false)?
                };
                let (node, _) = resolve(
                    &Scope::single(self, &table).with_bindings(&bindings),
                    &check.expr,
                    None,
                    &mut AggCtx::Forbidden,
                    &mut ParamTypes::default(),
                )?;
                table.checks[i].host_deps = collect_check_host_deps(&node, self.host_registry())?;
                checks.push((table.checks[i].name.clone(), node));
            }
            let colls = self.column_collations(&table.columns);
            // Resolved column types for the new table shape (composite index key vehicle, §2.15).
            let col_types: Vec<ColType> = table
                .columns
                .iter()
                .map(|c| self.read_snap().resolve_col_type(&c.ty))
                .collect();
            let mut seen =
                std::collections::HashMap::<String, std::collections::HashSet<Vec<u8>>>::new();
            let rng = self.session.statement_rng();
            for (key, mut row) in rows.iter().cloned() {
                meter.checkpoint()?;
                if rewrite_entries.is_none() {
                    meter.charge(COSTS.storage_row_read);
                }
                store.resolve_inline_columns(&mut row)?;
                for ck in &checks {
                    // PostgreSQL's ADD CHECK validation carries no DETAIL (error-fields.md §9.2).
                    self.eval_checks(
                        std::slice::from_ref(ck),
                        &row,
                        &rng,
                        &table.name,
                        &mut meter,
                    )
                    .map_err(|e| e.with_detail(None))?;
                }
                for ix in table
                    .indexes
                    .iter()
                    .filter(|i| added_constraints.contains(&i.name))
                {
                    let ri = self.resolve_index(&table, ix)?;
                    if ix.unique
                        && let Some(p) = self.index_prefix(&col_types, &colls, &ri, &row)?
                    {
                        let s = seen.entry(ix.name.to_string()).or_default();
                        if !s.insert(p) {
                            let env = EvalEnv {
                                exec: self,
                                params: &[],
                                outer: &[],
                                rng: &rng,
                                ctes: CteCtx::empty(),
                                host_batch: None,
                            };
                            return Err(EngineError::unique_violation(&table.name, &ix.name)
                                .with_detail(self.index_detail(
                                    &table.name,
                                    &table.columns,
                                    ix,
                                    &ri,
                                    &row,
                                    &env,
                                    DUPLICATED,
                                )));
                        }
                    }
                    constraint_entries
                        .entry(ix.name.to_string())
                        .or_default()
                        .extend(
                            self.index_entries(
                                &table.columns,
                                &col_types,
                                &colls,
                                &ri,
                                &key,
                                &row,
                            )?
                            .into_iter()
                            .map(|ek| (ek, key.len())),
                        );
                }
            }
            for fk in table
                .foreign_keys
                .iter()
                .filter(|f| added_constraints.contains(&f.name))
            {
                let parent = if fk.ref_table == table.name {
                    &table
                } else {
                    snap.table(&fk.ref_table).unwrap()
                };
                let pc = self.column_collations(&parent.columns);
                for (_, mut row) in rows.iter().cloned() {
                    store.resolve_inline_columns(&mut row)?;
                    if fk_match_full_violated(fk, &row) {
                        return Err(EngineError::fk_violation_match_full(&table.name, &fk.name));
                    }
                    if let Some(p) = fk_probe(fk, parent, &pc, &row, &fk.columns)? {
                        let hit = if std::ptr::eq(parent, &table) {
                            let mut found = false;
                            for (_, mut candidate) in rows.iter().cloned() {
                                meter.charge(COSTS.constraint_check);
                                meter.checkpoint()?;
                                store.resolve_inline_columns(&mut candidate)?;
                                if let Some(pp) =
                                    fk_probe(fk, parent, &pc, &candidate, &fk.ref_columns)?
                                    && p.bytes() == pp.bytes()
                                {
                                    found = true;
                                    break;
                                }
                            }
                            found
                        } else {
                            self.fk_probe_hits(&p, &parent.name, temp_scope)?
                        };
                        if !hit {
                            return Err(EngineError::fk_violation_insert(&table.name, &fk.name)
                                .with_detail(self.fk_child_detail(
                                    &table.name,
                                    &table.columns,
                                    fk,
                                    &row,
                                )));
                        }
                    }
                }
            }
            // EXCLUDE validation over the existing rows (gist.md §7, alter.md §5): every unordered
            // pair of PARTICIPATING rows — those a partial constraint's predicate admits (§7.1) —
            // charges one constraint_check; a pair conflicts when both carry a probe key and the
            // keys conflict (equal ordered prefixes for a btree exclusion, §7.2, the conjunction
            // for a GiST one).
            let validated: Vec<ExclusionConstraint> = table
                .exclusions
                .iter()
                .filter(|e| added_constraints.contains(&e.name))
                .cloned()
                .collect();
            for ex in &validated {
                let def = table
                    .indexes
                    .iter()
                    .find(|i| i.name == ex.index)
                    .expect("an exclusion constraint has its backing index");
                let chk =
                    self.new_exclusion_check(&table, ex, def, self.resolve_index(&table, def)?)?;
                let mut members: Vec<(Row, Option<ExclusionKey>)> = Vec::new();
                for (_, r) in &rows {
                    let mut a = r.clone();
                    store.resolve_inline_columns(&mut a)?;
                    if !self.exclusion_participates(&chk, &a)? {
                        continue;
                    }
                    let k = self.exclusion_key(&chk, &table.columns, &col_types, &colls, &a)?;
                    members.push((a, k));
                }
                for i in 0..members.len() {
                    for j in 0..i {
                        meter.charge(COSTS.constraint_check);
                        meter.checkpoint()?;
                        let ((a, ka), (b, kb)) = (&members[i], &members[j]);
                        let conflict = match (ka, kb) {
                            (Some(ka), Some(kb)) => {
                                exclusion_keys_conflict(self, &table.columns, &chk, ka, a, kb, b)?
                            }
                            _ => false,
                        };
                        if conflict {
                            return Err(EngineError::exclusion_violation(&table.name, &ex.name)
                                .with_detail(self.exclusion_detail(
                                    &table.name,
                                    &table.columns,
                                    ex,
                                    a,
                                    b,
                                    false,
                                )));
                        }
                    }
                }
            }
            for es in constraint_entries.values_mut() {
                es.sort();
            }
        }
        let rekeyed = rewrite_entries.is_some() && pk_rekeyed;
        if rekeyed {
            constraint_entries.clear();
            let colls = self.column_collations(&table.columns);
            let col_types: Vec<ColType> = table
                .columns
                .iter()
                .map(|c| self.read_snap().resolve_col_type(&c.ty))
                .collect();
            for ix in &table.indexes {
                let ri = self.resolve_index(&table, ix)?;
                let out = constraint_entries.entry(ix.name.to_string()).or_default();
                for (key, row) in rewrite_entries.as_ref().unwrap() {
                    out.extend(
                        self.index_entries(&table.columns, &col_types, &colls, &ri, key, row)?
                            .into_iter()
                            .map(|ek| (ek, key.len())),
                    );
                }
                out.sort();
            }
        }
        let ir = index_rename.as_ref().map(|(a, b)| (a.as_str(), b.as_str()));
        let memo = self.compress_memo_handle();
        let ws = match at.db.as_deref().map(str::to_string) {
            None if self.is_temp_table(&original.name) => self.temp_working_mut(),
            None => self.working_mut(),
            Some(q) if q == "temp" => self.temp_working_mut(),
            Some(q) if q == "main" => self.working_mut(),
            Some(q) => self.attach_write_snap(&q),
        };
        if let Some(entries) = &rewrite_entries {
            ws.alter_table_rewrite(
                table.clone(),
                rewrite_col_types.expect("rewrite column types"),
                entries,
                rewrite_next_rowid,
                page_size,
                memo,
            )?;
        } else {
            ws.alter_table_catalog(&old_key, table.clone(), rename_table, ir);
        }
        if clear_statistics {
            ws.clear_statistics(&table.name);
        }
        if rekeyed {
            ws.rebuild_alter_indexes(&original, &table, &constraint_entries, page_size)?;
        } else {
            ws.sync_alter_constraint_indexes(
                &original,
                &table,
                &constraint_entries,
                page_size,
                ir,
            )?;
        }
        ws.cascade_dropped_unique_fks(&table.name, &cascade_unique_cols);
        if rewrite_needed {
            let mut original_to_new = vec![None; original.columns.len()];
            for (next, source) in column_sources.iter().enumerate() {
                if let ColumnSource::Original(old) = source {
                    original_to_new[*old] = Some(next);
                }
            }
            let pending: std::collections::HashSet<String> =
                pending_serials.iter().map(|s| s.name.to_string()).collect();
            ws.remap_alter_column_dependents(&table.name, &original_to_new, &pending);
        }
        // Drop the views a DROP COLUMN … CASCADE took (views.md §6), then rewrite and re-validate
        // the surviving dependent views against the post-statement catalog (§7/§8); a failure is
        // 0A000 and discards the whole statement.
        for name in &cascade_dropped_views {
            self.remove_view_scoped(name);
        }
        if let Some(plan) = view_plan {
            let change = view_change.unwrap_or_else(|| ViewAlterChange::Other {
                dropped: (0..original.columns.len())
                    .filter(|old| {
                        !column_sources
                            .iter()
                            .any(|s| matches!(s, ColumnSource::Original(o) if o == old))
                    })
                    .collect(),
            });
            self.finish_view_alter(plan, &change)?;
        }
        Ok(Outcome::Statement {
            cost: meter.accrued,
            rows_affected: None,
        })
    }

    /// Validate a composite, array, range, enum or host column's DEFAULT (constraints.md §2) and keep
    /// it as an EXPRESSION default: the structural pre-walk (no column reference, subquery, …), then
    /// resolution against an empty scope by the column assignment rule — a `ROW(…)` coerces
    /// field-by-field, a string literal parses through the type's input now (22P02 / 22000 at CREATE,
    /// as in PostgreSQL), a bare NULL field adapts — so a bad default fails at DDL time. Every
    /// application re-evaluates it per row.
    fn build_container_default(
        &self,
        ty: &Type,
        col_name: &str,
        def: &DefaultDef,
    ) -> Result<DefaultExpr> {
        reject_default_structure(&def.expr, self.host_registry())?;
        let scope = Scope::empty(self);
        resolve_container_default(
            &scope,
            ty,
            col_name,
            &def.expr,
            &mut AggCtx::Forbidden,
            &mut ParamTypes::default(),
        )?;
        Ok(DefaultExpr {
            expr_text: def.text.clone(),
            expr: def.expr.clone(),
            unparsed: false,
            host_deps: Vec::new(),
        })
    }

    /// The DEFAULT of a domain-typed column, or of a domain itself (spec/design/domain.md §1): always
    /// an expression default over the erased base `ty`, validated as a column expression default and
    /// applied (then checked) per row. A bare `DEFAULT NULL` is no default.
    pub(crate) fn build_domain_default(
        &self,
        ty: &Type,
        name: &str,
        def: &DefaultDef,
    ) -> Result<Option<DefaultExpr>> {
        if is_bare_null_default(def) {
            return Ok(None);
        }
        match ty {
            Type::Composite(_)
            | Type::Enum(_)
            | Type::Host(_)
            | Type::Array(_)
            | Type::Range(_) => {
                // A bare literal over a built-in's entry converts now, as a constant default does
                // (the scalar arm below): its conversion error is the DDL's; the text is still
                // what persists. A literal naming the transaction clock (date's 'today') stays an
                // expression (date.md §6).
                if let Type::Host(h) = ty
                    && let Some(e) = h.entry.as_ref().filter(|e| e.inline_scalarless().is_some())
                    && let Expr::Literal(lit, _) = &def.expr
                    && !matches!(lit, Literal::Text(t) if e.clock_special(t))
                {
                    coerce_for_store(
                        literal_to_value(lit),
                        &ColType::Host(HostUse::of(e.clone())),
                        Typmod::NONE,
                        false,
                        name,
                        &self.input_zone(),
                    )
                    .map_err(assignment_hint)?;
                }
                Ok(Some(self.build_container_default(ty, name, def)?))
            }
            Type::Scalar(sty) => {
                // A bare literal converts now, as a constant default does — its conversion error
                // (`'x'` for an integer is 22P02) is the DDL's; the text is still what persists.
                if let Expr::Literal(lit, _) = &def.expr {
                    store_value(
                        literal_to_value_for(lit, *sty)?,
                        *sty,
                        Typmod::NONE,
                        false,
                        name,
                        &self.input_zone(),
                    )
                    .map_err(assignment_hint)?;
                }
                reject_default_structure(&def.expr, self.host_registry())?;
                let scope = Scope::empty(self);
                let (dn, rt) = resolve(
                    &scope,
                    &def.expr,
                    Some(*sty),
                    &mut AggCtx::Forbidden,
                    &mut ParamTypes::default(),
                )?;
                // A host value stores through a registered assignment or implicit cast
                // (host-types.md §5.2).
                let (_, rt) = host_assign_to_scalar(&scope, dn, rt, *sty, None);
                if !rt.assignable_to(*sty) {
                    return Err(assignment_error(format!(
                        "column {name} is of type {} but default expression is of type {}",
                        sty.canonical_name(),
                        rt.type_name()
                    )));
                }
                Ok(Some(DefaultExpr {
                    expr_text: def.text.clone(),
                    expr: def.expr.clone(),
                    unparsed: false,
                    host_deps: Vec::new(),
                }))
            }
            Type::Record(_) => {
                unreachable!("an anonymous record is never a column type (composite.md §1)")
            }
        }
    }

    /// A host column's constant default (layout-classes.md §13.1, host-types.md §8): a bare
    /// literal DEFAULT (NULL included) converts now by the column's store rule and persists as a
    /// value, as a built-in scalar column's does. `None` leaves any other default, and any other
    /// column, to its own path.
    /// A built-in's own typmod (`time(p)`'s `temporal`) applies as its scalar's did; a host use's
    /// is its reference's.
    fn host_const_default(
        &self,
        ty: &Type,
        temporal: Option<TemporalTypmod>,
        name: &str,
        def: &DefaultDef,
    ) -> Result<Option<Value>> {
        let Type::Host(h) = ty else {
            return Ok(None);
        };
        let Expr::Literal(lit, _) = &def.expr else {
            return Ok(None);
        };
        let entry = h.entry_or_placeholder();
        if let Literal::Text(t) = lit
            && entry.clock_relative(t)
        {
            // A literal naming the transaction clock (date's 'today'/'now'/…) must NOT fold at
            // CREATE TABLE: it is an EXPRESSION default, re-resolved to the STABLE clock node and
            // evaluated per INSERT — where PostgreSQL folds the literal to the table-creation day,
            // the documented fold-footgun divergence (date.md §6). 'epoch' and every ordinary
            // string stay constants.
            return Ok(None);
        }
        let rule = entry.class_rule.is_some();
        // A built-in's own typmod (time(p)) applies as its scalar's did; a host use's is its
        // reference's, but a type with a typmod input reads the literal under it (host-types.md
        // §2.5).
        let host = h.typmod.filter(|_| entry.has_typmod_input());
        let v = coerce_for_store(
            literal_to_value(lit),
            &ColType::Host(HostUse::of(entry)),
            Typmod {
                temporal,
                host,
                ..Typmod::NONE
            },
            false,
            name,
            &self.input_zone(),
        )
        .map_err(assignment_hint)?;
        if !matches!(v, Value::Null) && h.typmod.is_some() && rule {
            // A use whose class follows its typmod (layout-classes.md §13.7 7i) need not hold the
            // unapplied value its default converts to, so the default persists as expression
            // text: it is still converted now, and applied, checked and stored per row.
            return Ok(None);
        }
        Ok(Some(v))
    }

    pub(crate) fn build_alter_default(
        &self,
        col: &Column,
        def: &DefaultDef,
    ) -> Result<(Option<Value>, Option<DefaultExpr>)> {
        if col.domain.is_some() {
            return Ok((None, self.build_domain_default(&col.ty, &col.name, def)?));
        }
        let Type::Scalar(sty) = &col.ty else {
            // A bare `DEFAULT NULL` on a container column is the same as no default (PostgreSQL
            // stores none for it); any other container DEFAULT is an expression default
            // (constraints.md §2).
            if let Some(v) = self.host_const_default(&col.ty, col.temporal, &col.name, def)? {
                return Ok((Some(v), None));
            }
            if is_bare_null_default(def) {
                return Ok((None, None));
            }
            return Ok((
                None,
                Some(self.build_container_default(&col.ty, &col.name, def)?),
            ));
        };
        let sty = *sty;
        if let Expr::Literal(lit, _) = &def.expr {
            return Ok((
                Some(
                    store_value(
                        literal_to_value_for(lit, sty)?,
                        sty,
                        Typmod::of_column(col),
                        false,
                        &col.name,
                        &self.input_zone(),
                    )
                    .map_err(assignment_hint)?,
                ),
                None,
            ));
        }
        reject_default_structure(&def.expr, self.host_registry())?;
        let scope = Scope::empty(self);
        let (dn, rt) = resolve(
            &scope,
            &def.expr,
            Some(sty),
            &mut AggCtx::Forbidden,
            &mut ParamTypes::default(),
        )?;
        // A host value stores through a registered assignment or implicit cast (host-types.md §5.2).
        let (_, rt) = host_assign_to_scalar(&scope, dn, rt, sty, None);
        if !rt.assignable_to(sty) {
            return Err(assignment_error(format!(
                "column {} is of type {} but default expression is of type {}",
                col.name,
                sty.canonical_name(),
                rt.type_name()
            )));
        }
        Ok((
            None,
            Some(DefaultExpr {
                expr_text: def.text.clone(),
                expr: def.expr.clone(),
                unparsed: false,
                host_deps: Vec::new(),
            }),
        ))
    }

    /// Resolve one ADD COLUMN definition using the same type/default/identity rules as CREATE
    /// TABLE. Inline CHECK/UNIQUE/REFERENCES definitions are deliberately handled by the existing
    /// ALTER ADD CONSTRAINT path after this returns.
    fn build_alter_added_column(
        &self,
        table: &Table,
        def: &crate::ast::ColumnDef,
        pending_serials: &mut Vec<SequenceDef>,
        reserved_relation_names: &[String],
        temp_scope: bool,
        attachment_scope: bool,
    ) -> Result<Column> {
        // A domain-typed column is its erased base plus the domain use (domain.md §2).
        let erased = self.read_snap().erase_decl(&def.type_name, &def.type_mod)?;
        let erased_def;
        let def = match &erased {
            Some(e) => {
                erased_def = crate::ast::ColumnDef {
                    type_name: e.type_name.clone(),
                    type_mod: e.type_mod.clone(),
                    ..def.clone()
                };
                &erased_def
            }
            None => def,
        };
        let serial_kind = serial_pseudo_type(&def.type_name);
        let mut temporal: Option<TemporalTypmod> = None;
        let (ty, decimal, varchar_len): (Type, Option<DecimalTypmod>, Option<u32>) =
            if let Some(sk) = serial_kind {
                if def.type_mod.is_some() {
                    return Err(EngineError::new(
                        SqlState::SyntaxError,
                        format!("type modifier is not allowed for type {}", def.type_name),
                    ));
                }
                (Type::Scalar(sk), None, None)
            } else if let Some(base) = def.type_name.strip_suffix("[]") {
                let elem = match Type::builtin_named(base) {
                    Some(t) => t,
                    None => match self.read_snap().user_type(base) {
                        Some(ut) => ut,
                        None => {
                            return Err(EngineError::new(
                                SqlState::UndefinedObject,
                                format!("type does not exist: {base}"),
                            )
                            .with_position(def.type_pos.0));
                        }
                    },
                };
                // The declaration's typmod is the element's (array.md §13).
                let (elem, tm) = decl_array_elem(elem, &def.type_mod)?;
                temporal = tm.temporal;
                (Type::Array(Box::new(elem)), tm.decimal, tm.varchar_len)
            } else if let Some(rdesc) = crate::range::range_by_name(&def.type_name) {
                if def.type_mod.is_some() {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        "a type modifier on a range type is not supported",
                    ));
                }
                (
                    Type::Range(Box::new(crate::range::RangeElem::of(rdesc).ty().clone())),
                    None,
                    None,
                )
            } else if Type::builtin_named(&def.type_name).is_some() {
                let (t, tm) = resolve_builtin_decl(&def.type_name, &def.type_mod)?;
                temporal = tm.temporal;
                (t, tm.decimal, tm.varchar_len)
            } else if let Some(ut) = self.read_snap().user_type(&def.type_name) {
                if let Some(ht) = host_decl_type(&ut, &def.type_mod)? {
                    (ht, None, None)
                } else {
                    if def.type_mod.is_some() {
                        return Err(user_type_typmod_err(&def.type_name));
                    }
                    (ut, None, None)
                }
            } else {
                return Err(EngineError::new(
                    SqlState::UndefinedObject,
                    format!("type does not exist: {}", def.type_name),
                )
                .with_position(def.type_pos.0));
            };

        let collation = if let Some(name) = &def.collation {
            if !ty.is_collatable() {
                return Err(type_error(format!(
                    "collations are not supported by type {}",
                    ty.canonical_name()
                )));
            }
            resolve_collation_name(self, name)?;
            if name == "C" {
                None
            } else {
                Some(name.clone())
            }
        } else if let Some(dc) = erased.as_ref().and_then(|e| e.collation.as_deref()) {
            (dc != "C").then(|| dc.to_string())
        } else if ty.is_collatable() {
            self.read_snap().default_collation().map(str::to_string)
        } else {
            None
        };
        if temp_scope && collation.is_some() {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                "COLLATE on a temporary-table column is not yet supported",
            ));
        }
        if attachment_scope
            && (ty.is_composite()
                || ty.enum_ref().is_some()
                || erased.is_some()
                || collation.is_some())
        {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                "this column type or collation is not supported on an attached-database table",
            ));
        }

        let mut col = Column {
            name: def.name.clone(),
            ty,
            decimal,
            varchar_len,
            temporal,
            primary_key: def.primary_key,
            not_null: def.primary_key
                || def.not_null
                || serial_kind.is_some()
                || def.identity.is_some(),
            default: None,
            default_expr: None,
            identity: None,
            collation,
            no_collation: false,
            collation_conflict: false,
            domain: erased.as_ref().map(|e| e.domain.clone()),
            generated: def.generated.as_ref().map(generated_expr_of),
            generated_virtual: def
                .generated
                .as_ref()
                .is_some_and(|g| g.kind == crate::ast::GeneratedKind::Virtual),
        };
        if let Some(g) = &def.generated {
            if serial_kind.is_some() {
                return Err(EngineError::new(
                    SqlState::SyntaxError,
                    format!(
                        "both default and generation expression specified for column {} of table {}",
                        def.name, table.name
                    ),
                ));
            }
            if g.kind == crate::ast::GeneratedKind::Virtual {
                self.check_virtual_column_type(&col.name, &col.ty, col.domain.as_ref())?;
            }
        }
        if def.primary_key {
            if !table.pk.is_empty() {
                return Err(EngineError::new(
                    SqlState::InvalidTableDefinition,
                    format!(
                        "multiple primary keys for table {} are not allowed",
                        table.name
                    ),
                ));
            }
            if !self.type_is_keyable(&col.ty) {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    format!(
                        "a {} primary key is not supported yet",
                        col.ty.canonical_name()
                    ),
                ));
            }
        }
        if serial_kind.is_some() || def.identity.is_some() {
            if attachment_scope {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "a serial / IDENTITY column on an attached-database table is not supported yet",
                ));
            }
            if def.identity.is_some() && (!col.ty.is_integer() || col.domain.is_some()) {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    "identity column type must be smallint, integer, or bigint",
                ));
            }
            if def.identity.is_some() && (def.default.is_some() || serial_kind.is_some()) {
                return Err(EngineError::new(
                    SqlState::SyntaxError,
                    format!(
                        "both default and identity specified for column {} of table {}",
                        def.name, table.name
                    ),
                ));
            }
            if serial_kind.is_some() && def.default.is_some() {
                return Err(EngineError::new(
                    SqlState::SyntaxError,
                    format!(
                        "multiple default values specified for column {} of table {}",
                        def.name, table.name
                    ),
                ));
            }
            let mut opts = def
                .identity
                .as_ref()
                .map(|x| x.options.clone())
                .unwrap_or_default();
            let seqname = match opts.sequence_name.take() {
                Some(n) => {
                    self.check_identity_sequence_name(
                        &table.name,
                        &n,
                        pending_serials,
                        reserved_relation_names,
                    )?;
                    n
                }
                None => self.choose_serial_seq_name(
                    &table.name,
                    &def.name,
                    pending_serials,
                    reserved_relation_names,
                ),
            };
            if opts.data_type.is_some() {
                return Err(EngineError::new(
                    SqlState::SyntaxError,
                    "conflicting or redundant options",
                ));
            }
            let seq_scalar = serial_kind.unwrap_or_else(|| col.ty.scalar());
            opts.data_type = Some(
                SeqDataType::for_scalar(seq_scalar)
                    .expect("serial/identity is integer")
                    .pg_name()
                    .to_string(),
            );
            pending_serials.push(build_sequence_def(
                &seqname,
                &opts,
                Some(SeqOwner {
                    table: table.name.clone(),
                    column: table.columns.len() as u16,
                }),
            )?);
            let expr_text = nextval_default_text(&seqname);
            col.default_expr = Some(DefaultExpr {
                expr: crate::parser::parse_expression(&expr_text)?,
                expr_text,
                unparsed: false,
                host_deps: Vec::new(),
            });
            col.identity = def.identity.as_ref().map(|id| {
                if id.always {
                    IdentityKind::Always
                } else {
                    IdentityKind::ByDefault
                }
            });
        } else if col.domain.is_some() {
            if let Some(default) = &def.default {
                col.default_expr = self.build_domain_default(&col.ty, &col.name, default)?;
            }
        } else if let Some(default) = &def.default {
            let (value, expr) = self.build_alter_default(&col, default)?;
            col.default = value;
            col.default_expr = expr;
        }
        Ok(col)
    }

    /// Resolve a table's CHECK constraints for a write statement: each stored expression
    /// against a one-relation scope, in the catalog's (evaluation/name) order. Cannot fail
    /// for a catalog produced by CREATE TABLE or a well-formed file (both validated); a
    /// hand-corrupted expression surfaces its natural resolve error.
    pub(crate) fn resolve_checks(&self, table: &Table) -> Result<Vec<(String, RExpr)>> {
        self.resolve_checks_with_params(table, &mut ParamTypes::default())
    }

    pub(crate) fn resolve_checks_with_params(
        &self,
        table: &Table,
        params: &mut ParamTypes,
    ) -> Result<Vec<(String, RExpr)>> {
        if table.checks.is_empty() {
            return Ok(Vec::new());
        }
        let mut out = Vec::with_capacity(table.checks.len());
        for c in &table.checks {
            if c.unparsed {
                return Err(unparsable_check_error(&table.name, &c.name));
            }
            let bindings = self.host_registry().for_bindings(&c.host_deps)?;
            let scope = Scope::single(self, table).with_bindings(&bindings);
            let (mut node, _) = resolve(&scope, &c.expr, None, &mut AggCtx::Forbidden, params)?;
            // Reopen soundness (spec/design/extensibility.md §7.1.2): every host call must still match
            // the dependency persisted with the check, else XX002 before any mutation. Verified
            // before folding, so a folded immutable host call is checked too (planner.md §3.7).
            verify_check_host_deps(&c.name, &node, self.host_registry(), &c.host_deps)?;
            // A CHECK folds like any other expression (planner.md §3.7).
            fold::fold_constants(self, &mut node);
            out.push((c.name.clone(), node));
        }
        Ok(out)
    }

    /// Resolve an index's key elements for one statement's maintenance (spec/design/indexes.md §4),
    /// modeled on [`resolve_checks`](Self::resolve_checks): a column key keeps its ordinal; an
    /// expression key resolves against the table's columns to an `RExpr` + its encoding `Type` +
    /// collation. Returns an owned [`ResolvedIndex`], so the write paths can hold it while
    /// mutating stores.
    pub(crate) fn resolve_index(&self, table: &Table, def: &IndexDef) -> Result<ResolvedIndex> {
        self.resolve_index_with_params(table, def, &mut ParamTypes::default())
    }

    pub(crate) fn resolve_index_with_params(
        &self,
        table: &Table,
        def: &IndexDef,
        params: &mut ParamTypes,
    ) -> Result<ResolvedIndex> {
        // An index whose stored expression did not parse can neither be maintained nor used: the read
        // path swallows this error and skips the index, a write propagates it
        // (spec/design/unparsable-definitions.md §3.4).
        if def.unparsed() {
            return Err(unparsable_index_error(&table.name, &def.name));
        }
        params.uncacheable |= def.timezone_deps.dynamic;
        verify_index_timezone_deps(&def.timezone_deps, &self.session.env)?;
        // A GiST index's host opclasses must still be the ones that built its bounds (§7 step 7c).
        verify_opclass_deps(table, def)?;
        let bindings = self.index_bindings(def, true)?;
        let mut keys = Vec::with_capacity(def.keys.len());
        for k in &def.keys {
            keys.push(self.resolve_index_key(table, &def.name, k, params, &bindings)?);
        }
        // Re-resolve a partial index's predicate against the table's current columns (indexes.md §9).
        let predicate = match &def.predicate {
            None => None,
            Some(p) => {
                let scope = Scope::index(self, table).with_bindings(&bindings);
                Some(resolve_boolean_filter_unfolded(&scope, &p.expr, params)?)
            }
        };
        // Reopen soundness (extensibility.md §8.1/§11, step 4): if this index depends on host
        // functions, verify each still matches the dependency persisted with the index. A mismatch is
        // `XX002`, which the read path swallows (`resolve_index(...).ok()?` → the planner skips it and
        // heap-scans) and a write propagates (the table is read-only until a rebuild).
        if predicate.is_some() || keys.iter().any(|k| matches!(k, ResolvedKey::Expr(..))) {
            let reg = self.host_registry();
            for k in &keys {
                if let ResolvedKey::Expr(rexpr, ..) = k {
                    verify_index_host_deps(rexpr, reg, &def.host_deps)?;
                }
            }
            if let Some(pred) = &predicate {
                verify_index_host_deps(pred, reg, &def.host_deps)?;
            }
        }
        // Each key and the predicate fold like any other expression (planner.md §3.7), after the
        // verification above has seen every host call they make.
        let (keys, predicate) = self.fold_index_exprs(keys, predicate);
        Ok(ResolvedIndex {
            name: def.name.clone(),
            unique: def.unique,
            kind: def.kind,
            gist_ops: crate::gist::disk::gist_ops(table, def),
            orders: (0..keys.len()).map(|i| def.key_order(i)).collect(),
            keys,
            predicate,
        })
    }

    /// Fold an index's resolved expression keys and predicate (planner.md §3.7) — after their host
    /// dependencies were verified over the unfolded expressions, so a folded immutable host call is
    /// still checked.
    fn fold_index_exprs(
        &self,
        mut keys: Vec<ResolvedKey>,
        mut predicate: Option<RExpr>,
    ) -> (Vec<ResolvedKey>, Option<RExpr>) {
        for k in &mut keys {
            if let ResolvedKey::Expr(rexpr, ..) = k {
                fold::fold_constants(self, rexpr);
            }
        }
        if let Some(pred) = &mut predicate {
            fold::fold_constants(self, pred);
        }
        (keys, predicate)
    }

    /// A plain column index with no predicate or host exclusion resolves no calls.
    fn index_bindings(
        &self,
        def: &IndexDef,
        verify_types: bool,
    ) -> Result<Cow<'_, crate::extension::ExtensionRegistry>> {
        let reg = self.host_registry();
        if def.predicate.is_none()
            && def.host_deps.is_empty()
            && def.keys.iter().all(|k| matches!(k, IndexKey::Column(_)))
        {
            return Ok(Cow::Borrowed(reg));
        }
        reg.bind_signatures(&def.host_deps, verify_types)
    }

    /// One index key element resolved for maintenance: a column keeps its ordinal; an expression
    /// resolves to an `RExpr` + its encoding `Type` + collation.
    fn resolve_index_key(
        &self,
        table: &Table,
        index: &str,
        key: &IndexKey,
        params: &mut ParamTypes,
        bindings: &crate::extension::ExtensionRegistry,
    ) -> Result<ResolvedKey> {
        match key {
            IndexKey::Column(ord) => Ok(ResolvedKey::Column(*ord)),
            IndexKey::Expr(e) => {
                let scope = Scope::index(self, table).with_bindings(bindings);
                // Unfolded: the caller verifies its host dependencies, then folds it
                // ([`fold_index_exprs`](Self::fold_index_exprs), planner.md §3.7).
                let (rexpr, rtype) =
                    resolve(&scope, &e.expr, None, &mut AggCtx::Forbidden, params)?;
                let ty = index_expr_key_type(&rtype, e.gist_type.is_some())?;
                verify_gist_result(e, &ty, index)?;
                let coll = resolve_deriv(scope.catalog, derive_collation(&scope, &e.expr)?)?;
                Ok(ResolvedKey::Expr(rexpr, ty, coll))
            }
        }
    }

    /// Resolve an index for the integrity check's agreement (spec/design/integrity-check.md §3.4,
    /// §3.5): the write path's [`resolve_index`](Self::resolve_index), except that the reasons this
    /// environment cannot derive the index's entries are told apart in skip precedence.
    /// Check for unparsable text, then missing host functions, host types and loaded data.
    pub(crate) fn resolve_index_for_check(
        &self,
        table: &Table,
        def: &IndexDef,
    ) -> Result<std::result::Result<ResolvedIndex, IndexDeriveSkip>> {
        if def.unparsed() {
            return Ok(Err(IndexDeriveSkip::Unparsable));
        }
        let Ok(bindings) = self.index_bindings(def, false) else {
            return Ok(Err(IndexDeriveSkip::HostFunction));
        };
        // Verify every recorded function (including exclusion operators) and its concrete
        // types before attempting conversions or resolving under an incompatible type.
        let reg = self.host_registry();
        if let Some((_, reason)) = stale_host_dep(reg, &def.host_deps) {
            return Ok(Err(reason));
        }
        let params = &mut ParamTypes::default();
        let mut host = false;
        let mut loaded = false;
        let mut other: Option<EngineError> = None;
        let mut note = |e: EngineError| match e.state() {
            SqlState::UndefinedFunction => host = true,
            SqlState::CollationVersionMismatch => loaded = true,
            _ => {
                other.get_or_insert(e);
            }
        };
        let mut keys = Vec::with_capacity(def.keys.len());
        for k in &def.keys {
            match self.resolve_index_key(table, &def.name, k, params, &bindings) {
                Ok(rk) => keys.push(rk),
                Err(e) => note(e),
            }
        }
        let predicate = match &def.predicate {
            None => None,
            Some(p) => {
                let scope = Scope::index(self, table).with_bindings(&bindings);
                match resolve_boolean_filter_unfolded(&scope, &p.expr, params) {
                    Ok(pred) => Some(pred),
                    Err(e) => {
                        note(e);
                        None
                    }
                }
            }
        };
        let exprs = keys
            .iter()
            .filter_map(|k| match k {
                ResolvedKey::Expr(rexpr, ..) => Some(rexpr),
                ResolvedKey::Column(_) => None,
            })
            .chain(predicate.as_ref());
        for rexpr in exprs {
            if verify_index_host_deps(rexpr, reg, &def.host_deps).is_err() {
                host = true;
            }
        }
        if host {
            return Ok(Err(IndexDeriveSkip::HostFunction));
        }
        // Nor can a key over a custom-key host type whose key code is not registered
        // (host-types.md §2.3, §9).
        if def.column_ordinals().unwrap_or_default().iter().any(|&ci| {
            table
                .columns
                .get(ci)
                .is_some_and(|c| c.ty.custom_key_unavailable())
        }) {
            return Ok(Err(IndexDeriveSkip::HostType));
        }
        // A GiST index over a host type whose opclass this environment does not provide: its
        // entries cannot be derived (host-types.md §9).
        let gist_ops = crate::gist::disk::gist_ops(table, def);
        if gist_ops
            .iter()
            .any(|op| matches!(op, crate::gist::GistOpclass::Host(g) if !g.usable()))
        {
            return Ok(Err(IndexDeriveSkip::HostType));
        }
        // Nor from a host opclass other than the one that built them (builtin-registration.md §7
        // step 7c).
        if verify_opclass_deps(table, def).is_err() {
            return Ok(Err(IndexDeriveSkip::HostType));
        }
        // An unavailable GiST expression result type also raises XX002.
        // Only classify it as missing loaded data after checking the host types.
        if loaded || verify_index_timezone_deps(&def.timezone_deps, &self.session.env).is_err() {
            return Ok(Err(IndexDeriveSkip::LoadedData));
        }
        if let Some(e) = other {
            return Err(e);
        }
        // Fold after the host verification above (planner.md §3.7).
        let (keys, predicate) = self.fold_index_exprs(keys, predicate);
        // The collations the index's keys encode under or its expressions compare with — a key
        // column's, an expression key's derived collation, and every column an expression key or the
        // predicate reads — must be loaded at the catalog's pinned version (`C` never counts).
        let unavailable = |name: Option<&str>| self.collation_unavailable(name);
        let missing = keys.iter().any(|k| match k {
            ResolvedKey::Column(ci) => unavailable(table.columns[*ci].collation.as_deref()),
            ResolvedKey::Expr(rexpr, _, coll) => {
                unavailable(coll.as_ref().map(|c| c.name.as_str()))
                    || reads_unavailable_collation(rexpr, table, &unavailable)
            }
        }) || predicate
            .as_ref()
            .is_some_and(|p| reads_unavailable_collation(p, table, &unavailable));
        if missing {
            return Ok(Err(IndexDeriveSkip::LoadedData));
        }
        Ok(Ok(ResolvedIndex {
            name: def.name.clone(),
            unique: def.unique,
            kind: def.kind,
            gist_ops,
            orders: (0..keys.len()).map(|i| def.key_order(i)).collect(),
            keys,
            predicate,
        }))
    }

    /// Whether collation `name` is not loaded at the catalog's pinned version (`C` and no collation
    /// never count) — the integrity check's `missing_loaded_data` (spec/design/integrity-check.md
    /// §3.5).
    pub(crate) fn collation_unavailable(&self, name: Option<&str>) -> bool {
        match name {
            None | Some("C") => false,
            Some(name) => {
                self.committed.collation_skew(name).is_some()
                    || self.session.env.collation(name).is_none()
            }
        }
    }

    /// Resolve a `CHECK` for the integrity check's constraint pass (spec/design/integrity-check.md
    /// §3.4, §3.5): the write path's resolution ([`resolve_checks`](Self::resolve_checks)), except
    /// that the reasons this environment cannot evaluate it are told apart, as for an index — stored
    /// text this binary does not parse, then a host function not registered at the pinned component
    /// and version, then a collation of a column it reads not loaded at the pinned version. Any other
    /// resolution failure fails the call.
    pub(crate) fn resolve_check_for_check(
        &self,
        table: &Table,
        check: &CheckConstraint,
    ) -> Result<std::result::Result<RExpr, IndexDeriveSkip>> {
        if check.unparsed {
            return Ok(Err(IndexDeriveSkip::Unparsable));
        }
        let Ok(bindings) = self.host_registry().for_bindings(&check.host_deps) else {
            return Ok(Err(IndexDeriveSkip::HostFunction));
        };
        let scope = Scope::single(self, table).with_bindings(&bindings);
        let params = &mut ParamTypes::default();
        let mut node = match resolve(&scope, &check.expr, None, &mut AggCtx::Forbidden, params) {
            Ok((node, _)) => node,
            Err(e) if e.state() == SqlState::UndefinedFunction => {
                return Ok(Err(IndexDeriveSkip::HostFunction));
            }
            Err(e) if e.state() == SqlState::CollationVersionMismatch => {
                return Ok(Err(IndexDeriveSkip::LoadedData));
            }
            Err(e) => return Err(e),
        };
        let reg = self.host_registry();
        if verify_check_host_deps(&check.name, &node, reg, &check.host_deps).is_err() {
            return Ok(Err(IndexDeriveSkip::HostFunction));
        }
        // Verified before folding, so a folded immutable host call is checked too.
        fold::fold_constants(self, &mut node);
        let unavailable = |name: Option<&str>| self.collation_unavailable(name);
        if reads_unavailable_collation(&node, table, &unavailable) {
            return Ok(Err(IndexDeriveSkip::LoadedData));
        }
        Ok(Ok(node))
    }

    /// Evaluate a resolved `CHECK` over one stored row for the integrity check (§3.4), as the write
    /// path does ([`eval_checks`](Self::eval_checks)) but unmetered — maintenance evaluation, like
    /// [`index_entries`](Self::index_entries). The caller resets the scalar allowance per row.
    /// The integrity check's domain check plan of a column (spec/design/integrity-check.md §3.4),
    /// or the skip it takes when this environment cannot build the plan.
    pub(crate) fn domain_plan_for_check(
        &self,
        col: &Column,
    ) -> Result<std::result::Result<Option<std::sync::Arc<DomainPlan>>, IndexDeriveSkip>> {
        match self.column_domain_plan(col) {
            Ok(plan) => Ok(Ok(plan)),
            Err(e) if e.state() == SqlState::UnparsableStoredDefinition => {
                Ok(Err(IndexDeriveSkip::Unparsable))
            }
            Err(e) if e.state() == SqlState::UndefinedFunction => {
                Ok(Err(IndexDeriveSkip::HostFunction))
            }
            // XX002 is a stale collation, or a host function a domain check of the column's type
            // recorded at another component or version (builtin-registration.md §7 step 7a).
            Err(e) if e.state() == SqlState::CollationVersionMismatch => {
                if self.reaches_stale_domain_check(col) {
                    Ok(Err(IndexDeriveSkip::HostFunction))
                } else {
                    Ok(Err(IndexDeriveSkip::LoadedData))
                }
            }
            Err(e) => Err(e),
        }
    }

    /// Whether `col`'s type reaches a domain one of whose checks records a host function this
    /// environment no longer registers at that signature, component and version.
    fn reaches_stale_domain_check(&self, col: &Column) -> bool {
        let snap = self.read_snap();
        let reg = self.host_registry();
        snap.domain_map().iter().any(|(name, d)| {
            d.checks
                .iter()
                .any(|c| stale_host_dep(reg, &c.host_deps).is_some())
                && (col
                    .domain
                    .as_ref()
                    .is_some_and(|u| !u.element && snap.domain_reaches(&u.name, name))
                    || snap.decl_contains_domain(&col.ty, col.domain.as_ref(), name, 0))
        })
    }

    /// Apply a domain check plan to one stored value for the integrity check, unmetered as its
    /// `CHECK` evaluation is.
    pub(crate) fn apply_domain_plan_for_check(&self, plan: &DomainPlan, v: &Value) -> Result<()> {
        let rng = self.session.statement_rng();
        let env = EvalEnv {
            exec: self,
            params: &[],
            outer: &[],
            rng: &rng,
            ctes: CteCtx::empty(),
            host_batch: None,
        };
        let mut m = self.session.scratch_meter();
        self.apply_domain_plan(plan, v, &env, &mut m)
    }

    pub(crate) fn eval_check_for_check(&self, check: &RExpr, row: &Row) -> Result<Value> {
        let rng = self.session.statement_rng();
        let env = EvalEnv {
            exec: self,
            params: &[],
            outer: &[],
            rng: &rng,
            ctes: CteCtx::empty(),
            host_batch: None,
        };
        let mut m = self.session.scratch_meter();
        check.eval(row, &env, &mut m)
    }

    /// Resolve every index of a table once per statement (the maintenance driver — INSERT / UPDATE
    /// / DELETE build their `ResolvedIndex` list up front, parallel to `table.indexes`).
    pub(crate) fn resolve_table_indexes(&self, table: &Table) -> Result<Vec<ResolvedIndex>> {
        self.resolve_table_indexes_with_params(table, &mut ParamTypes::default())
    }

    pub(crate) fn resolve_table_indexes_with_params(
        &self,
        table: &Table,
        params: &mut ParamTypes,
    ) -> Result<Vec<ResolvedIndex>> {
        table
            .indexes
            .iter()
            .map(|d| self.resolve_index_with_params(table, d, params))
            .collect()
    }

    /// A row's secondary-index entry keys for maintenance (spec/design/indexes.md §4), building the
    /// unmetered eval env internally (an index expression is immutable — no params/CTE/seam, so the
    /// statement's rng is never read). Returns owned bytes, so callers compute all entries
    /// through this `&self` call BEFORE taking a `&mut` store borrow to write them.
    pub(crate) fn index_entries(
        &self,
        columns: &[Column],
        col_types: &[ColType],
        colls: &[Option<std::sync::Arc<Collation>>],
        rindex: &ResolvedIndex,
        storage_key: &[u8],
        row: &Row,
    ) -> Result<Vec<Vec<u8>>> {
        let rng = self.session.statement_rng();
        let env = EvalEnv {
            exec: self,
            params: &[],
            outer: &[],
            rng: &rng,
            ctes: CteCtx::empty(),
            host_batch: None,
        };
        index_entry_keys(columns, col_types, colls, rindex, storage_key, row, &env)
    }

    /// A row's uniqueness-probe prefix for one index (spec/design/indexes.md §8), building the
    /// unmetered eval env internally (as [`index_entries`](Self::index_entries)). `col_types` is the
    /// table's resolved column types (composite index columns key through their field codec, §2.15).
    pub(crate) fn index_prefix(
        &self,
        col_types: &[ColType],
        colls: &[Option<std::sync::Arc<Collation>>],
        rindex: &ResolvedIndex,
        row: &Row,
    ) -> Result<Option<Vec<u8>>> {
        let rng = self.session.statement_rng();
        let env = EvalEnv {
            exec: self,
            params: &[],
            outer: &[],
            rng: &rng,
            ctes: CteCtx::empty(),
            host_batch: None,
        };
        index_prefix_key(col_types, colls, rindex, row, &env)
    }

    /// A candidate row's arbiter key for `ON CONFLICT` (spec/design/upsert.md §3), building the
    /// unmetered eval env internally (an expression-index arbiter evaluates its keys — as
    /// [`index_prefix`](Self::index_prefix)).
    pub(crate) fn arbiter_probe_key(
        &self,
        arb: &Arbiter,
        pk: &[(usize, Type)],
        col_types: &[ColType],
        colls: &[Option<std::sync::Arc<Collation>>],
        rindexes: &[ResolvedIndex],
        row: &Row,
    ) -> Result<Option<Vec<u8>>> {
        let rng = self.session.statement_rng();
        let env = EvalEnv {
            exec: self,
            params: &[],
            outer: &[],
            rng: &rng,
            ctes: CteCtx::empty(),
            host_batch: None,
        };
        arbiter_key(arb, pk, col_types, colls, rindexes, row, &env)
    }

    /// Resolve each column's **expression** `DEFAULT` (constraints.md §2) to an `RExpr`, once
    /// per INSERT statement — `insert_rows` (and the VALUES `DEFAULT`-keyword materialization)
    /// evaluate it per omitted/`DEFAULT` slot. Returns a slot per column (parallel to
    /// `table.columns`): `Some(node)` for an expression default, `None` for a column with a
    /// constant default or no default. The default resolves against an EMPTY scope (no columns;
    /// a column reference was rejected 0A000 at CREATE TABLE) with the column's type as the
    /// adaptable-operand hint.
    pub(crate) fn resolve_default_exprs(&self, table: &Table) -> Result<Vec<Option<RExpr>>> {
        self.resolve_default_exprs_with_params(table, &mut ParamTypes::default())
    }

    pub(crate) fn resolve_default_exprs_with_params(
        &self,
        table: &Table,
        params: &mut ParamTypes,
    ) -> Result<Vec<Option<RExpr>>> {
        self.resolve_default_exprs_for(table, None, params)
    }

    /// [`resolve_default_exprs_with_params`](Self::resolve_default_exprs_with_params) restricted to
    /// the columns `need` marks (`None` = every column): a statement resolves only the defaults it can
    /// apply, so a host function behind a default it never applies need not be registered
    /// (spec/design/extensibility.md §7.1.1). An unneeded column's slot stays `None`.
    pub(crate) fn resolve_default_exprs_for(
        &self,
        table: &Table,
        need: Option<&[bool]>,
        params: &mut ParamTypes,
    ) -> Result<Vec<Option<RExpr>>> {
        let mut out = Vec::with_capacity(table.columns.len());
        // A stored generated column's slot carries its resolved generation expression instead
        // (generated-columns.md §3.1): the INSERT row build computes it over the base row, and
        // `eval_default` never evaluates it as a default.
        let mut generated = if table.columns.iter().any(|c| c.generated.is_some()) {
            self.resolve_generated_exprs(table, need, params)?
        } else {
            Vec::new()
        };
        for (i, col) in table.columns.iter().enumerate() {
            if need.is_some_and(|n| !n[i]) {
                out.push(None);
                continue;
            }
            if col.generated.is_some() {
                out.push(generated[i].take());
                continue;
            }
            // A column with no default of its own takes its domain's (domain.md §4).
            let domain_default = if col.default_expr.is_none() && col.default.is_none() {
                self.column_domain_default(col)
            } else {
                None
            };
            match col.default_expr.as_ref().or(domain_default.as_ref()) {
                Some(de) if de.unparsed => {
                    return Err(unparsable_default_error(&table.name, &col.name));
                }
                Some(de) => {
                    let scope = Scope::empty(self);
                    let mut node = match &col.ty {
                        Type::Scalar(s) => {
                            let (node, rt) = resolve(
                                &scope,
                                &de.expr,
                                Some(*s),
                                &mut AggCtx::Forbidden,
                                params,
                            )?;
                            // A host value stores through a registered assignment or implicit cast
                            // (host-types.md §5.2).
                            host_assign_to_scalar(&scope, node, rt, *s, Some(&mut *params)).0
                        }
                        // A composite column's default resolves by the container assignment rule
                        // it was validated with (a `ROW(…)` coerces field-by-field).
                        ty => resolve_container_assign_ty(
                            &scope,
                            ty,
                            &col.name,
                            &de.expr,
                            &mut AggCtx::Forbidden,
                            params,
                        )?,
                    };
                    // A DEFAULT folds like any other expression (planner.md §3.7).
                    fold::fold_constants(self, &mut node);
                    out.push(Some(node));
                }
                None => out.push(None),
            }
        }
        Ok(out)
    }

    /// The value an omitted column or a `DEFAULT` value slot takes (constraints.md §2): the
    /// column's pre-evaluated constant (`col.default`, or NULL when it has none), OR — for an
    /// expression default — the resolved `RExpr` evaluated against an empty row through the
    /// per-statement seam/clock (`rng`) and metered (`operator_eval` per node). Reused by the
    /// VALUES materialization (a `DEFAULT` keyword) and `insert_rows` (an omitted column),
    /// sharing ONE `StmtRng` so a multi-row `DEFAULT uuidv7()` stays monotonic.
    pub(crate) fn eval_default(
        &self,
        col: &Column,
        default_rexpr: Option<&RExpr>,
        rng: &crate::seam::StmtRng,
        meter: &mut Meter,
    ) -> Result<Value> {
        // A stored generated column has no default: its slot is computed after the base row
        // (generated-columns.md §3.1), so a `DEFAULT` keyword materializes a placeholder.
        if col.generated.is_some() {
            return Ok(Value::Null);
        }
        match default_rexpr {
            Some(rx) => {
                meter.checkpoint()?;
                let env = EvalEnv {
                    exec: self,
                    params: &[],
                    outer: &[],
                    rng,
                    ctes: CteCtx::empty(),
                    host_batch: None,
                };
                rx.eval(&[], &env, meter)
            }
            None => Ok(col.default.clone().unwrap_or(Value::Null)),
        }
    }

    /// Run a `DROP TABLE [IF EXISTS] a [, …] [CASCADE | RESTRICT]`: remove each named table's
    /// definition and row store from the catalog (keyed by exact name). Two-phase /
    /// all-or-nothing (spec/design/grammar.md §13): every name is resolved and validated first
    /// — a missing table is 42P01 (unless `IF EXISTS` skips just that name), a non-table relation
    /// is 42809, and an external FK dependent is 2BP01 under `RESTRICT` — and only if the whole
    /// list checks out is anything removed. A repeated name is deduplicated; a FK between two
    /// tables both in the drop set never blocks; `CASCADE` drops the surviving tables' now-dangling
    /// FK constraints. Like CREATE TABLE it touches no rows and evaluates no expression tree, so it
    /// accrues zero cost.
    pub(crate) fn execute_drop_table(&mut self, dt: DropTable) -> Result<Outcome> {
        // The scope a resolved target lives in (temp-tables.md §3) — it governs which working
        // snapshot the removal routes to in phase 3.
        enum Scope {
            Temp,
            Persistent,
        }
        // ---- Phase 1: resolve & classify every name into the drop set. Nothing is removed yet.
        // A repeated name is deduplicated (PG collects the targets into a set, so `DROP TABLE a, a`
        // drops `a` once and succeeds); `seen` is the set of exact keys actually being dropped.
        let mut targets: Vec<(String, Scope)> = Vec::new();
        let mut seen: BTreeSet<String> = BTreeSet::new();
        for name in &dt.names {
            let key = name.to_string();
            if seen.contains(&key) {
                continue; // already resolved this exact target (deduplicated)
            }
            // A built-in catalog relation resolves BEFORE the user catalog (introspection.md §5),
            // and a system relation cannot be dropped: 42809. IF EXISTS does not suppress this (the
            // relation exists — this is a kind rejection, not a missing name).
            if is_catalog_rel_name(&key) {
                return Err(EngineError::new(
                    SqlState::WrongObjectType,
                    format!("cannot drop system relation \"{key}\""),
                ));
            }
            // Resolution walk: session-local temp → persistent. Preclude-overlaps keeps a name in at
            // most one scope, so this is just "where it lives" (temp-tables.md §3).
            let scope = if self.is_temp_table(name) {
                Scope::Temp
            } else if self.read_snap().matview(name).is_some() {
                return Err(EngineError::new(
                    SqlState::WrongObjectType,
                    format!("\"{name}\" is not a table"),
                )
                .hinted(error_hint::DROP_MATVIEW_INSTEAD));
            } else if self.read_snap().table(name).is_some() {
                Scope::Persistent
            } else {
                // Not a table in any scope. An index's name is the wrong object kind (42809 —
                // indexes.md §2); `IF EXISTS` does NOT suppress this. Otherwise a missing table is
                // 42P01, unless `IF EXISTS` makes it a no-op for just this name (PG turns the
                // missing-table error into a notice).
                if self.find_index(name).is_some() || self.is_view(name) {
                    return Err(EngineError::new(
                        SqlState::WrongObjectType,
                        format!("{name} is not a table"),
                    ));
                }
                if dt.if_exists {
                    continue;
                }
                return Err(EngineError::new(
                    SqlState::UndefinedTable,
                    format!("table does not exist: {name}"),
                ));
            };
            seen.insert(key.clone());
            targets.push((key, scope));
        }
        // ---- Phase 2: FK dependency check (RESTRICT) / removal collection (CASCADE). An FK never
        // crosses domains (temp-tables.md §8), so each domain's drop set is scanned in its own
        // snapshot — the main database first, then the session-local temp domain; a dependent whose
        // referencing table is itself in the drop set does not count (so `DROP TABLE parent, child`
        // succeeds even under RESTRICT).
        // A view depending on a table being dropped blocks the statement under RESTRICT; CASCADE
        // drops it, with every view depending on it (views.md §6).
        let persistent: Vec<String> = targets
            .iter()
            .filter(|(_, scope)| matches!(scope, Scope::Persistent))
            .map(|(key, _)| key.clone())
            .collect();
        let all_targets: Vec<String> = targets.iter().map(|(key, _)| key.clone()).collect();
        let cascade_views = self.drop_table_views(&all_targets, dt.cascade)?;
        // A function definition naming a dropped table's row type (builtin-registration.md D12
        // item 3): 2BP01, or dropped under CASCADE, as PostgreSQL's dependency on the table's type.
        self.drop_table_functions(&persistent, dt.cascade)?;
        let table_roots: Vec<DepObject> = all_targets
            .iter()
            .map(|key| {
                DepObject::Table(
                    self.table(key)
                        .map_or_else(|| key.clone(), |t| t.name.clone()),
                )
            })
            .collect();
        let temp_seen: BTreeSet<String> = targets
            .iter()
            .filter(|(_, scope)| matches!(scope, Scope::Temp))
            .map(|(key, _)| key.clone())
            .collect();
        let persistent_seen: BTreeSet<String> = persistent.iter().cloned().collect();
        let main_deps = self
            .read_snap()
            .foreign_key_dependents_excluding(&persistent_seen);
        let temp_deps = self
            .temp_read_snap()
            .foreign_key_dependents_excluding(&temp_seen);
        let (cascade_removals, temp_cascade_removals) = if dt.cascade {
            (main_deps, temp_deps)
        } else {
            let deps: Vec<&FkDependent> = main_deps.iter().chain(&temp_deps).collect();
            // RESTRICT (the default, and the bare form's behavior): an external FK dependent blocks
            // the drop with 2BP01 — the same message the single-table check produced.
            if let Some(d) = deps.first() {
                return Err(EngineError::new(
                    SqlState::DependentObjectsStillExist,
                    format!(
                        "cannot drop table {} because other objects depend on it: constraint {} on table {}",
                        d.dropped_name, d.fk_name, d.ref_table_name
                    ),
                )
                .with_detail(self.dependents_detail(&table_roots))
                .hinted(error_hint::DROP_CASCADE));
            }
            (Vec::new(), Vec::new())
        };
        // ---- Phase 3: apply. CASCADE first drops the dependent views and each surviving table's
        // now-dangling FK constraint (in place, preserving its rows), each in its own domain: views
        // live only in the main database, and an FK in its tables' domain.
        for name in &cascade_views {
            self.remove_view_scoped(name);
        }
        for d in &cascade_removals {
            self.working_mut()
                .remove_foreign_key(&d.ref_table_key, &d.fk_name);
        }
        for d in &temp_cascade_removals {
            self.temp_working_mut()
                .remove_foreign_key(&d.ref_table_key, &d.fk_name);
        }
        // Then remove every target from its own scope, auto-dropping the sequences it owns — a
        // `serial`/IDENTITY column's owned sequence (spec/design/sequences.md §12; an owned sequence
        // is never an FK dependent, so the phase-2 check never blocked on it). A temp drop touches
        // only its temp snapshot, never the main image, so it makes zero file writes.
        for (key, scope) in &targets {
            match scope {
                Scope::Temp => {
                    let owned = self.temp_read_snap().sequences_owned_by(key);
                    let w = self.temp_working_mut();
                    for sk in &owned {
                        w.remove_sequence(sk);
                    }
                    w.remove_table(key);
                }
                Scope::Persistent => {
                    let owned = self.read_snap().sequences_owned_by(key);
                    let w = self.working_mut();
                    for sk in &owned {
                        w.remove_sequence(sk);
                    }
                    w.remove_table(key);
                }
            }
        }
        Ok(Outcome::Statement {
            cost: 0,
            rows_affected: None,
        })
    }

    /// Analyze and run a CREATE INDEX (spec/design/indexes.md §2). Validation mirrors
    /// PostgreSQL's order (oracle-probed): the table must exist (42P01); each key column, in
    /// list order, must exist (42703) and be of a key-encodable type (0A000 — the same
    /// narrowing as a PRIMARY KEY member); then an explicit name is checked against the
    /// shared relation namespace (42P07), or an omitted name derives PG's choice — the
    /// exact `<table>_<col>..._idx` with the smallest free suffix. The index is then
    /// built by scanning the table once: `page_read` per node + `storage_row_read` per row
    /// (the metered build scan — cost.md §3); maintenance thereafter is unmetered.
    pub(crate) fn execute_create_index(&mut self, ci: CreateIndex) -> Result<Outcome> {
        // A standalone CREATE INDEX targets whichever scope owns the table — session-local temp,
        // persistent, or a host-attached database (temp-tables.md §8, attached-databases.md §3).
        // A built-in catalog relation cannot be indexed (introspection.md §5): 42809, checked by
        // NAME before qualifier validation, like the DML targets.
        check_catalog_rel_write(&ci.table)?;
        // A DDL write to a READ-ONLY host attachment is 25006 before any work — checked BEFORE the
        // qualifier existence gate so a read-only attachment refuses the write deterministically (§4).
        self.check_attachment_writable(ci.db.as_deref())?;
        // An index on a view is the wrong object kind (views.md §2).
        if matches!(ci.db.as_deref(), None | Some("main"))
            && self.table_scoped(ci.db.as_deref(), &ci.table).is_none()
            && self.is_view(&ci.table)
        {
            return Err(EngineError::new(
                SqlState::WrongObjectType,
                format!("cannot create index on relation \"{}\"", ci.table),
            ));
        }
        self.check_table_qualifier(ci.db.as_deref(), &ci.table)?; // attached-databases.md §3
        let attach_name: Option<String> = if is_attachment_scope(ci.db.as_deref()) {
            ci.db.as_ref().map(|d| d.to_string())
        } else {
            None
        };
        let table = self
            .table_scoped(ci.db.as_deref(), &ci.table)
            .ok_or_else(|| {
                EngineError::new(
                    SqlState::UndefinedTable,
                    format!("table does not exist: {}", ci.table),
                )
            })?;
        let table_key = table.name.to_string();
        let columns = table.columns.clone();
        // Refuse building a collated index on a version-skewed table (slice 2d, collation.md §12,
        // XX002): the new B-tree would be pinned inconsistently with the file's other structures.
        self.ensure_collations_writable(&columns)?;
        // An index on a table with a column of an unavailable host type is XX002 (host-types.md §9).
        unavailable_host_column(&self.read_snap(), table)?;
        // Resolve the access method (spec/design/gin.md §3): the default / `btree` is the ordered
        // B-tree, `gin` a GIN inverted index; an unknown method is 42704. Resolved here (not in the
        // parser) so the error is the resolve-time undefined_object, after the table-exists check
        // and before the column checks.
        let kind = match ci.using.as_deref().map(str::to_string).as_deref() {
            None | Some("btree") => IndexKind::Btree,
            Some("gin") => IndexKind::Gin,
            Some("gist") => IndexKind::Gist,
            Some(other) => {
                return Err(EngineError::new(
                    SqlState::UndefinedObject,
                    format!("access method does not exist: {other}"),
                ));
            }
        };
        let mut ci_keys: Vec<IndexKey> = Vec::with_capacity(ci.keys.len());
        // Host-function dependencies this index's key/predicate expressions reference
        // (spec/design/extensibility.md §8.1, step 4) — collected as each expression resolves, then
        // persisted so a reopening binary can re-check them. Empty for the common index with no host
        // function (byte-identical to v30 then).
        let mut host_deps: Vec<HostFuncDep> = Vec::new();
        let mut timezone_deps = TimeZoneDeps::default();
        for (elem_i, elem) in ci.keys.iter().enumerate() {
            let opclass = ci.key_opclasses.get(elem_i).and_then(Option::as_deref);
            let unknown_class = |name: &str| {
                let method = match kind {
                    IndexKind::Gin => "gin",
                    IndexKind::Gist => "gist",
                    IndexKind::Btree => "btree",
                };
                EngineError::new(
                    SqlState::UndefinedObject,
                    format!(
                        "operator class \"{name}\" does not exist for access method \"{method}\""
                    ),
                )
            };
            // An EXPRESSION key element (spec/design/indexes.md §1/§2): resolve it against the
            // table's columns, validate it is immutable + indexable-typed, and store its canonical
            // text (v26), plus the type of a GiST expression (v90).
            let key = match elem {
                IndexKeyElem::Expr { text, expr } => {
                    if let Some(name) = opclass
                        && kind != IndexKind::Gist
                    {
                        return Err(unknown_class(name));
                    }
                    if kind == IndexKind::Gin {
                        return Err(EngineError::new(
                            SqlState::FeatureNotSupported,
                            format!(
                                "an expression key on a {} index is not supported yet",
                                ci.using.as_deref().unwrap_or("")
                            ),
                        ));
                    }
                    let ty = self
                        .admit_index_expr(
                            table,
                            expr,
                            Some(kind),
                            self.host_registry(),
                            &mut host_deps,
                            &mut timezone_deps,
                        )?
                        .expect("key admission resolves a type");
                    if kind == IndexKind::Gist {
                        if let Some(name) = opclass
                            && !crate::host_type::opclass_known(kind, Some(&ty), name)
                        {
                            return Err(unknown_class(name));
                        }
                        self.check_index_column_type(kind, &ty)?;
                    }
                    IndexKey::Expr(IndexKeyExpr {
                        expr_text: text.clone(),
                        expr: expr.clone(),
                        gist_type: (kind == IndexKind::Gist).then(|| Box::new(ty)),
                        unparsed: false,
                    })
                }
                IndexKeyElem::Column(name) => {
                    let idx = table.column_index(name).ok_or_else(|| {
                        EngineError::new(
                            SqlState::UndefinedColumn,
                            format!("column does not exist: {name}"),
                        )
                    })?;
                    let ty = &columns[idx].ty;
                    if let Some(name) = opclass
                        && !crate::host_type::opclass_known(kind, Some(ty), name)
                    {
                        return Err(unknown_class(name));
                    }
                    self.check_index_column_type(kind, ty)?;
                    IndexKey::Column(idx)
                }
            };
            // Ordering options (indexes.md §11): only an ordered B-tree takes them. PostgreSQL rejects
            // any WRITTEN option on an unordered access method, explicit `ASC` included — the
            // direction first, then the NULLS placement (0A000).
            if kind != IndexKind::Btree {
                let spec = ci.key_orders.get(elem_i).copied().unwrap_or_default();
                let method = if kind == IndexKind::Gin {
                    "gin"
                } else {
                    "gist"
                };
                if spec.desc.is_some() {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!("access method \"{method}\" does not support ASC/DESC options"),
                    ));
                }
                if spec.nulls_first.is_some() {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!(
                            "access method \"{method}\" does not support NULLS FIRST/LAST options"
                        ),
                    ));
                }
            }
            // A duplicate column in the list is ALLOWED (PostgreSQL allows it — indexes.md §1).
            ci_keys.push(key);
        }
        // GIN has no uniqueness (undefined for an inverted index — spec/design/gin.md §3, 0A000).
        // A multi-column GIN takes up to 32 key columns (PostgreSQL's INDEX_MAX_KEYS, 54011), each
        // with its own operator class (§4.4).
        if kind == IndexKind::Gin {
            if ci.unique {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "access method gin does not support unique indexes".to_string(),
                ));
            }
            if ci_keys.len() > GIN_MAX_KEY_COLUMNS {
                return Err(EngineError::new(
                    SqlState::TooManyColumns,
                    format!("cannot use more than {GIN_MAX_KEY_COLUMNS} columns in an index"),
                ));
            }
        }
        // GiST narrowings (spec/design/gist.md §1/§5.2): no uniqueness (a bounding tree has no
        // unique key — express it as EXCLUDE (… WITH =), GX3). A multi-column GiST index takes up to
        // 32 key columns (PostgreSQL's INDEX_MAX_KEYS, 54011), each with its own opclass. A temp
        // table's GiST index keeps its resident R-tree on the session temp snapshot (gist.md §4.2).
        if kind == IndexKind::Gist {
            if ci.unique {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "access method gist does not support unique indexes".to_string(),
                ));
            }
            if ci_keys.len() > GIN_MAX_KEY_COLUMNS {
                return Err(EngineError::new(
                    SqlState::TooManyColumns,
                    format!("cannot use more than {GIN_MAX_KEY_COLUMNS} columns in an index"),
                ));
            }
        }
        // A non-btree (GIN / GiST) index on an attached-database table is a deferred narrowing this
        // slice (attached-databases.md §8) — the attachment stores only btree PK / UNIQUE / secondary
        // indexes.
        if attach_name.is_some() && kind != IndexKind::Btree {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!(
                    "a {} index on an attached-database table is not supported yet",
                    ci.using.as_deref().unwrap_or("")
                ),
            ));
        }
        // The optional `WHERE predicate` making the index PARTIAL (spec/design/indexes.md §9): a
        // boolean expression over the table's own columns, validated with PG-agreeing codes. B-tree
        // or GiST (gist.md §5.1); a partial GIN index is a follow-on. Validated after the key elements
        // (PG resolves the key list first) and stored as canonical text (format_version 27).
        let predicate: Option<IndexKeyExpr> = match &ci.predicate {
            None => None,
            Some(pred) => {
                if kind == IndexKind::Gin {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!(
                            "a partial (WHERE) {} index is not supported yet",
                            ci.using.as_deref().unwrap_or("")
                        ),
                    ));
                }
                Some(self.resolve_index_predicate(
                    table,
                    pred,
                    &mut host_deps,
                    &mut timezone_deps,
                )?)
            }
        };
        // No index reads a virtual generated column (generated-columns.md §2.2): its key columns,
        // then its expressions and predicate, as PostgreSQL's DefineIndex checks them.
        if ci_keys
            .iter()
            .any(|k| matches!(k, IndexKey::Column(c) if is_virtual(&table.columns[*c])))
            || ci_keys.iter().any(|k| match k {
                IndexKey::Expr(e) => reads_virtual(&e.expr, &table.columns),
                IndexKey::Column(_) => false,
            })
            || ci
                .predicate
                .as_ref()
                .is_some_and(|p| reads_virtual(&p.expr, &table.columns))
        {
            return Err(virtual_use_error("indexes"));
        }
        sort_host_deps(&mut host_deps);
        // `relation_taken` checks the namespace of the target scope: an attachment's OWN snapshot for an
        // attached table (each attached database is an independent namespace, §3), else the temp-aware
        // implicit namespace.
        let relation_taken = |n: &str| -> bool {
            if let Some(name) = &attach_name {
                let as_snap = self
                    .attach_read_snap(name)
                    .expect("attachment resolved above");
                as_snap.table(n).is_some()
                    || as_snap.find_index(n).is_some()
                    || as_snap.view(n).is_some()
            } else {
                self.relation_exists(n)
            }
        };
        let name = match &ci.name {
            Some(n) => {
                check_reserved_name("index", n)?;
                if relation_taken(n) {
                    // IF NOT EXISTS turns the collision into a no-op success, decided here — after
                    // the whole definition validated, before the build scan (PostgreSQL's
                    // index_create order; indexes.md §1). The jed_ reservation above still applies.
                    if ci.if_not_exists {
                        return Ok(Outcome::Statement {
                            cost: 0,
                            rows_affected: None,
                        });
                    }
                    return Err(EngineError::new(
                        SqlState::DuplicateTable,
                        format!("relation already exists: {n}"),
                    ));
                }
                n.clone()
            }
            None => {
                // PG's ChooseIndexName / ChooseIndexColumnNames (probed): exact table + one
                // name part per key element (list order; a repeated part becomes `part1`, …) +
                // "idx", truncated to fit 63 bytes, then the smallest free suffix. A column key's
                // part is the column name; a bare-function-call expression's is the function name
                // (`lower(email)` → `lower`); any other expression's is the literal `expr`
                // (indexes.md §2, grammar.md §3.1).
                let parts = index_column_names(ci.keys.iter().map(index_name_part).collect());
                let addition = name_addition(&parts);
                choose_object_name(&table_key, Some(&addition), "idx", |n| relation_taken(n))
            }
        };

        timezone_deps.validate()?;
        let mut def = IndexDef {
            name,
            keys: ci_keys,
            unique: ci.unique,
            constraint: false,
            kind,
            predicate,
            host_deps,
            timezone_deps,
            opclass_deps: Vec::new(),
            orders: IndexDef::canonical_orders(
                ci.key_orders.iter().map(|o| o.effective()).collect(),
            ),
        };
        def.opclass_deps = gist_opclass_deps(
            &table.columns,
            &def,
            ci.key_opclasses.iter().map(Option::as_deref),
        );
        // The build scan (cost.md §3): page_read per table-tree node + storage_row_read per
        // row. The touched set is the columns the key elements read — an index column for a
        // column key, or every column an expression key references (which may be variable-width,
        // so a spilled value adds its `value_decompress` slabs — indexes.md §5). An empty table
        // charges 0. Entries are computed here against the pre-index store; the writes below are
        // unmetered. An expression key evaluating with an error aborts the build (nothing is
        // registered — indexes.md §4), preserving all-or-nothing.
        let mut meter = self.session.new_meter();
        let entries = self.build_index_entries(ci.db.as_deref(), table, &def, &mut meter)?;
        meter.checkpoint()?;

        let name_key = def.name.to_string();
        let kind = def.kind;
        // Register and populate the index in the table's database. An attachment can
        // have its own page size (attached-databases.md §2).
        let ps = attach_name
            .as_deref()
            .map_or(self.page_size, |name| self.attach_page_size(name));
        let net = self.session.net_staging();
        let snap = self.write_relation_snap(ci.db.as_deref(), &table_key);
        snap.put_index(&table_key, def, ps);
        let istore = snap.index_store_mut(&name_key);
        istore.set_net_staging(net);
        index_build_insert(istore, kind, entries)?;
        Ok(Outcome::Statement {
            cost: meter.accrued,
            rows_affected: None,
        })
    }

    /// Run a REINDEX (spec/design/indexes.md §10): rebuild each target index in place from its stored
    /// definition, as if it were dropped and created again with the same name, keys, uniqueness,
    /// method, and predicate — but in one all-or-nothing statement that keeps the index's catalog
    /// position and constraint links. Every key expression and predicate is re-admitted against the
    /// handle's current environment, so the rebuilt index records the current host-function
    /// identities and timezone data (extensibility.md §8.1, index-dependencies.md). Every new tree is
    /// built before any is installed, so a failure (23505, a resolution error, the cost ceiling)
    /// changes nothing. Cost: each index charges exactly its CREATE INDEX build scan.
    pub(crate) fn execute_reindex(&mut self, rx: Reindex) -> Result<Outcome> {
        let targets = self.reindex_targets(&rx)?;
        let mut meter = self.session.new_meter();
        let mut rebuilt: Vec<(String, String, IndexDef, Vec<(Vec<u8>, usize)>)> = Vec::new();
        for (scope, table_key, names) in &targets {
            if names.is_empty() {
                continue;
            }
            self.check_attachment_writable(Some(scope))?;
            let table = self
                .snap_for_scope(scope)
                .and_then(|s| s.table(table_key))
                .expect("a REINDEX target table resolved above");
            unavailable_host_column(&self.read_snap(), table)?;
            self.ensure_collations_writable(&table.columns)?;
            for name in names {
                let old = table
                    .indexes
                    .iter()
                    .find(|i| &i.name == name)
                    .expect("a REINDEX target index belongs to its table");
                let def = self.readmit_index_def(table, old, true)?;
                let entries = self.build_index_entries(Some(scope), table, &def, &mut meter)?;
                rebuilt.push((scope.clone(), table_key.clone(), def, entries));
            }
        }
        meter.checkpoint()?;
        for (scope, table_key, def, entries) in rebuilt {
            let name_key = def.name.to_string();
            let ps = match scope.as_str() {
                "main" | "temp" => self.page_size,
                other => self.attach_page_size(other),
            };
            let snap = match scope.as_str() {
                "temp" => self.temp_working_mut(),
                "main" => self.working_mut(),
                other => {
                    let other = other.to_string();
                    self.attach_write_snap(&other)
                }
            };
            let kind = def.kind;
            snap.remove_index(&table_key, &name_key);
            snap.put_index(&table_key, def, ps);
            let istore = self.index_store_mut_scoped(Some(&scope), &table_key, &name_key);
            // The same build insert as CREATE INDEX, so a GIN index's posting runs come out identical.
            index_build_insert(istore, kind, entries)?;
        }
        Ok(Outcome::Statement {
            cost: meter.accrued,
            rows_affected: None,
        })
    }

    /// Re-admit a stored index definition for REINDEX (spec/design/indexes.md §10): an unparsed key
    /// or predicate is XX003 (unparsable-definitions.md §3.4); every expression is resolved again and
    /// its host-function and timezone dependencies re-collected from the current environment exactly
    /// as CREATE INDEX collects them (a missing function 42883, a no-longer-admissible one 42P17, an
    /// unloaded named zone 22023). Column keys, uniqueness, method, and predicate text carry over.
    fn readmit_index_def(&self, table: &Table, old: &IndexDef, reindex: bool) -> Result<IndexDef> {
        let unparsed = old
            .keys
            .iter()
            .any(|k| matches!(k, IndexKey::Expr(e) if e.unparsed))
            || old.predicate.as_ref().is_some_and(|p| p.unparsed);
        if unparsed {
            return Err(crate::catalog::unparsable_index_error(
                &table.name,
                &old.name,
            ));
        }
        let mut host_deps: Vec<HostFuncDep> = Vec::new();
        let mut timezone_deps = TimeZoneDeps::default();
        // REINDEX refreshes implementations, preserving the selected overloads.
        // ALTER TYPE must instead resolve against the new operand types.
        let bindings = if reindex {
            self.index_bindings(old, false)?
        } else {
            Cow::Borrowed(self.host_registry())
        };
        for k in &old.keys {
            if let IndexKey::Expr(e) = k {
                let ty = self
                    .admit_index_expr(
                        table,
                        &e.expr,
                        Some(old.kind),
                        &bindings,
                        &mut host_deps,
                        &mut timezone_deps,
                    )?
                    .expect("key admission resolves a type");
                verify_gist_result(e, &ty, &old.name)?;
                if old.kind == IndexKind::Gist {
                    self.check_index_column_type(old.kind, &ty)?;
                }
            }
        }
        if let Some(pred) = &old.predicate {
            self.admit_index_expr(
                table,
                &pred.expr,
                None,
                &bindings,
                &mut host_deps,
                &mut timezone_deps,
            )?;
        }
        // Check every key, even for an empty table or a repeated type. REINDEX
        // may refresh a component or version, never replace a missing class.
        if old.kind == IndexKind::Gist {
            for (key, name) in old.keys.iter().zip(old.gist_key_names(&table.columns)) {
                if let Some(name) = name {
                    require_gist_name(key.gist_type(&table.columns), name)?;
                }
            }
        }
        // The backing index of an exclusion also records its host operators' functions (§7 step
        // 7d).
        for ex in &table.exclusions {
            if ex.index == old.name {
                for (el, name) in ex.elements.iter().zip(old.gist_key_names(&table.columns)) {
                    if let ExclusionOp::Host { .. } = el.op {
                        self.host_exclusion_op(&table.columns[el.column].ty, el.symbol(), name)?;
                    }
                }
                self.exclusion_host_deps(table, &ex.elements, &mut host_deps)?;
            }
        }
        sort_host_deps(&mut host_deps);
        timezone_deps.validate()?;
        let mut def = old.clone();
        def.host_deps = host_deps;
        def.timezone_deps = timezone_deps;
        // The opclasses are re-recorded from the current registrations; one now missing is 42704 as
        // at CREATE INDEX (builtin-registration.md §7 step 7c).
        def.opclass_deps =
            gist_opclass_deps(&table.columns, old, old.gist_key_names(&table.columns));
        if def.opclass_deps.len() != old.opclass_deps.len() {
            for dep in &old.opclass_deps {
                if !def.opclass_deps.iter().any(|d| d.ty == dep.ty) {
                    return Err(EngineError::new(
                        SqlState::UndefinedObject,
                        format!(
                            "data type {} has no default operator class for access method gist",
                            dep.ty.canonical_name()
                        ),
                    ));
                }
            }
        }
        Ok(def)
    }

    /// Resolve a REINDEX's targets (spec/design/indexes.md §10) as `(scope, table key, index names)`
    /// triples, each scope explicit (`main` / `temp` / an attachment) and each table's indexes in
    /// catalog (name byte) order. INDEX names one index (42P01 when no relation has the name, 42809
    /// when it is not an index); TABLE names one table (42809 for a catalog relation, an index, a view,
    /// or a sequence; 42P01 when missing); DATABASE takes every table of the named database in name
    /// byte order — `main` (the default) followed by the session's temporary tables, or one attachment;
    /// SYSTEM has no system catalogs to rebuild. Any other database name is 0A000, as PostgreSQL.
    fn reindex_targets(&self, rx: &Reindex) -> Result<Vec<(String, String, Vec<String>)>> {
        let index_names =
            |t: &Table| -> Vec<String> { t.indexes.iter().map(|i| i.name.to_string()).collect() };
        match rx.kind {
            ReindexKind::Index | ReindexKind::Table => {
                let name = rx.name.as_deref().expect("INDEX/TABLE carry a name");
                if rx.kind == ReindexKind::Table {
                    check_catalog_rel_write(name)?;
                }
                let scope = match rx.db.as_deref() {
                    Some(q) => {
                        let q = q.to_string();
                        if q != "main" && q != "temp" && self.attach_read_snap(&q).is_none() {
                            return Err(EngineError::new(
                                SqlState::UndefinedTable,
                                format!("database \"{q}\" is not attached"),
                            ));
                        }
                        q
                    }
                    // The resolution walk: a name in the session's temporary domain (a table, an
                    // index, or an owned sequence — preclude-overlaps keeps it in one scope), else main.
                    None if self.is_temp_table(name)
                        || self.is_temp_index(name)
                        || self.is_temp_sequence(name) =>
                    {
                        "temp".to_string()
                    }
                    None => "main".to_string(),
                };
                let snap = self.snap_for_scope(&scope).expect("scope validated above");
                let shown = match &rx.db {
                    Some(q) => format!("{q}.{name}"),
                    None => name.to_string(),
                };
                let found = if rx.kind == ReindexKind::Index {
                    snap.find_index(name)
                        .map(|(tk, _)| (tk.to_string(), vec![name.to_string()]))
                } else {
                    snap.table(name)
                        .map(|t| (t.name.to_string(), index_names(t)))
                };
                if let Some((table_key, names)) = found {
                    return Ok(vec![(scope, table_key, names)]);
                }
                let other_kind = snap.table(name).is_some()
                    || snap.find_index(name).is_some()
                    || snap.view(name).is_some()
                    || snap.sequence(name).is_some()
                    || (rx.kind == ReindexKind::Index && is_catalog_rel_name(name));
                if other_kind {
                    let what = if rx.kind == ReindexKind::Index {
                        "an index"
                    } else {
                        "a table or materialized view"
                    };
                    return Err(EngineError::new(
                        SqlState::WrongObjectType,
                        format!("\"{shown}\" is not {what}"),
                    ));
                }
                Err(EngineError::new(
                    SqlState::UndefinedTable,
                    format!("relation \"{shown}\" does not exist"),
                ))
            }
            ReindexKind::Database | ReindexKind::System => {
                if rx.kind == ReindexKind::System && rx.concurrently {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        "cannot reindex system catalogs concurrently",
                    ));
                }
                let scope = match rx.name.as_deref() {
                    None => "main".to_string(),
                    Some(n) => {
                        let n = n.to_string();
                        if n != "main" && (n == "temp" || self.attach_read_snap(&n).is_none()) {
                            return Err(EngineError::new(
                                SqlState::FeatureNotSupported,
                                "can only reindex the currently open database",
                            ));
                        }
                        n
                    }
                };
                if rx.kind == ReindexKind::System {
                    return Ok(Vec::new());
                }
                let mut scopes = vec![scope.clone()];
                if scope == "main" {
                    scopes.push("temp".to_string());
                }
                let mut out = Vec::new();
                for sc in scopes {
                    let snap = self.snap_for_scope(&sc).expect("scope validated above");
                    for t in snap.tables_sorted() {
                        out.push((sc.clone(), t.name.to_string(), index_names(t)));
                    }
                }
                Ok(out)
            }
        }
    }

    /// Resolve one index key expression (`predicate` false) or partial-index predicate (`predicate`
    /// true) against `table` and admit it for a persisted index (spec/design/indexes.md §1/§2/§9):
    /// a subquery is 0A000 and a bind parameter 42P02 (structural pre-walk); an aggregate 42803 /
    /// window 42P20 / non-boolean predicate 42804 fall out of the resolver; a non-immutable operation
    /// is 42P17; a key's result type must be key-encodable (0A000). The host-function and timezone
    /// dependencies it reaches accumulate into `host_deps` / `tz` (extensibility.md §8.1,
    /// index-dependencies.md). Shared by CREATE INDEX and REINDEX (§10), which re-admits every stored
    /// expression against the current environment.
    fn admit_index_expr(
        &self,
        table: &Table,
        expr: &Expr,
        key_kind: Option<IndexKind>,
        bindings: &crate::extension::ExtensionRegistry,
        host_deps: &mut Vec<HostFuncDep>,
        tz: &mut TimeZoneDeps,
    ) -> Result<Option<Type>> {
        // A subquery is not a deterministic function of the row — 0A000 (the resolver admits an
        // uncorrelated one, so it is rejected here, before resolution).
        reject_index_predicate_structure(expr)?;
        let scope = Scope::index(self, table).with_bindings(bindings);
        let mut pt = ParamTypes::for_index();
        let (node, ty) = if key_kind.is_none() {
            // Unfolded: a folded immutable host call is still a dependency (planner.md §3.7).
            let node = resolve_boolean_filter_unfolded(&scope, expr, &mut pt)?;
            if pt.nonimmutable {
                return Err(EngineError::new(
                    SqlState::InvalidObjectDefinition,
                    "functions in index predicate must be marked IMMUTABLE".to_string(),
                ));
            }
            (node, None)
        } else {
            let (node, rtype) = resolve(&scope, expr, None, &mut AggCtx::Forbidden, &mut pt)?;
            // Dependencies accumulate at each resolved operation, through every child.
            if pt.nonimmutable {
                return Err(EngineError::new(
                    SqlState::InvalidObjectDefinition,
                    "functions in index expression must be marked IMMUTABLE".to_string(),
                ));
            }
            (
                node,
                Some(index_expr_key_type(
                    &rtype,
                    key_kind == Some(IndexKind::Gist),
                )?),
            )
        };
        // Collect + admit any host functions the expression calls (§8.1, step 4): each must be
        // IMMUTABLE + carry a component identity, else 42P17 (this also closes the latent leak where
        // a volatile host function passed the syntactic immutability walk).
        collect_index_host_deps(&node, self.host_registry(), host_deps)?;
        tz.merge(&pt.timezone_deps);
        Ok(ty)
    }

    /// Compute a new index's entry keys from `table`'s current rows (the CREATE INDEX build, shared
    /// with REINDEX — spec/design/indexes.md §2/§10), sorted by entry key. The build scan is metered
    /// on `meter` (cost.md §3): page_read per table-tree node + storage_row_read per row, over the
    /// touched set of columns the keys and predicate read (a spilled value adds its
    /// `value_decompress` slabs). A UNIQUE definition verifies the rows (23505, indexes.md §8). An
    /// expression key evaluating with an error aborts the build, so nothing is registered.
    pub(crate) fn build_index_entries(
        &self,
        scope: Option<&str>,
        table: &Table,
        def: &IndexDef,
        meter: &mut Meter,
    ) -> Result<Vec<(Vec<u8>, usize)>> {
        let columns = table.columns.clone();
        let colls = self.column_collations(&columns);
        let mut mask = vec![false; columns.len()];
        for k in &def.keys {
            match k {
                IndexKey::Column(c) => mask[*c] = true,
                IndexKey::Expr(e) => {
                    for c in check_referenced_columns(&e.expr, &columns) {
                        mask[c] = true;
                    }
                }
            }
        }
        // A partial index's predicate is evaluated per row during the build (indexes.md §9), so the
        // columns it references join the touched set — the scan reads (and, if spilled, decompresses)
        // them, keeping the build cost deterministic and cross-core identical.
        if let Some(pred) = &def.predicate {
            for c in check_referenced_columns(&pred.expr, &columns) {
                mask[c] = true;
            }
        }
        // Resolve the index once (column ordinals + resolved expression keys); the eval env for any
        // expression key (the statement's rng — index expressions are immutable, so it is never
        // read). Built before the `&mut self` writes below, so the `&self` borrow is released first.
        let rindex = self.resolve_index(table, def)?;
        let rng = self.session.statement_rng();
        // Each entry with its storage-key length (a GIN entry's term ‖ storage-key split, gin.md §4.5).
        let mut entries: Vec<(Vec<u8>, usize)> = Vec::new();
        // A UNIQUE build verifies the existing rows before the index is registered
        // (indexes.md §8): two rows sharing a fully-non-NULL key tuple — i.e. an exempt-free
        // prefix — trap 23505 and create nothing. Unmetered validation (cost.md §3).
        let mut seen_prefixes: HashSet<Vec<u8>> = HashSet::new();
        {
            let env = EvalEnv {
                exec: self,
                params: &[],
                outer: &[],
                rng: &rng,
                ctes: CteCtx::empty(),
                host_batch: None,
            };
            let store = self.store_scoped(scope, &table.name);
            // Resolved column types (composite index key vehicle, §2.15).
            let col_types: Vec<ColType> = store.col_types().to_vec();
            let (table_entries, nodes, slabs) = store.scan_with_units(&mask)?;
            meter.charge_block(nodes, slabs);
            entries.reserve(table_entries.len());
            for (key, mut row) in table_entries {
                meter.checkpoint()?; // enforce the cost ceiling per scanned row (CLAUDE.md §13)
                meter.charge(COSTS.storage_row_read);
                // Resolve a faulted row's touched columns before encoding (an expression key may
                // read a spilled value; the evaluator's `Unfetched` backstop also handles it).
                store.resolve_inline_columns(&mut row)?;
                if def.unique
                    && let Some(prefix) = index_prefix_key(&col_types, &colls, &rindex, &row, &env)?
                    && !seen_prefixes.insert(prefix)
                {
                    return Err(
                        EngineError::unique_violation(&table.name, &def.name).with_detail(
                            self.index_detail(
                                &table.name,
                                &columns,
                                def,
                                &rindex,
                                &row,
                                &env,
                                DUPLICATED,
                            ),
                        ),
                    );
                }
                entries.extend(
                    index_entry_keys(&columns, &col_types, &colls, &rindex, &key, &row, &env)?
                        .into_iter()
                        .map(|ek| (ek, key.len())),
                );
            }
        }
        meter.checkpoint()?;
        // Sorted by entry key (indexes.md §1): every insert is then a right-edge append, so the built
        // tree packs ~full instead of splintering under the storage-key order the scan produced
        // (random in entry-key space). Part of the byte contract — the sort fixes the built tree's
        // shape across cores.
        entries.sort_unstable();
        Ok(entries)
    }

    /// Run a DROP INDEX (spec/design/indexes.md §2, grammar.md §30): every name is resolved, then
    /// every index checked for a constraint that needs it, before any is dropped. A pure catalog
    /// edit — zero cost, like DROP TABLE. Each index is removed from the snapshot that owns it, so
    /// dropping a temp table's index makes zero file writes.
    pub(crate) fn execute_drop_index(&mut self, di: DropIndex) -> Result<Outcome> {
        let mut targets: Vec<DropIndexTarget> = Vec::new();
        for (db, name) in &di.names {
            let Some(t) = self.resolve_drop_index(db.as_deref(), name, di.if_exists)? else {
                continue;
            };
            let listed = |o: &DropIndexTarget| o.scope == t.scope && o.def.name == t.def.name;
            if !targets.iter().any(listed) {
                targets.push(t);
            }
        }
        for t in &targets {
            self.check_index_owner(t, &targets)?;
        }
        for t in &targets {
            let snap = match t.scope.as_str() {
                "temp" => self.temp_working_mut(),
                "main" => self.working_mut(),
                other => self.attach_write_snap(other),
            };
            snap.remove_index(&t.table_key, &t.def.name);
        }
        Ok(Outcome::Statement {
            cost: 0,
            rows_affected: None,
        })
    }

    /// Resolve one `DROP INDEX` name: a table's, view's or sequence's name is 42809, a missing one 42704 (`None`
    /// under `IF EXISTS`). An unqualified index is resolved along the resolution walk (session-local
    /// → persistent — temp-tables.md §8); a qualifier names the database (`main`, `temp`, or a host
    /// attachment — attached-databases.md §3, an unknown one 42P01, a read-only attachment 25006).
    fn resolve_drop_index(
        &self,
        db: Option<&str>,
        name: &str,
        if_exists: bool,
    ) -> Result<Option<DropIndexTarget>> {
        let scope = match db {
            Some(q) => {
                self.check_attachment_writable(Some(q))?;
                if q != "main" && q != "temp" && self.attach_read_snap(q).is_none() {
                    return Err(EngineError::new(
                        SqlState::UndefinedTable,
                        format!("database \"{q}\" is not attached"),
                    ));
                }
                q.to_string()
            }
            None if self.is_temp_index(name) => "temp".to_string(),
            None => "main".to_string(),
        };
        let snap = self.snap_for_scope(&scope).expect("scope validated above");
        // Unqualified, `table` covers both implicit scopes, so DROP INDEX naming a table is 42809
        // regardless of kind; qualified, only the named database's relations count.
        let not_index = match db {
            None => {
                self.table(name).is_some() || self.is_view(name) || self.sequence(name).is_some()
            }
            Some(_) => {
                snap.table(name).is_some()
                    || snap.view(name).is_some()
                    || snap.sequence(name).is_some()
            }
        };
        if not_index {
            return Err(EngineError::new(
                SqlState::WrongObjectType,
                format!("{name} is not an index"),
            ));
        }
        match snap.find_index(name) {
            Some((table_key, def)) => Ok(Some(DropIndexTarget {
                table_key: table_key.to_string(),
                def: def.clone(),
                scope,
            })),
            None if if_exists => Ok(None),
            None => Err(EngineError::new(
                SqlState::UndefinedObject,
                format!("index does not exist: {name}"),
            )),
        }
    }

    /// Refuse a `DROP INDEX` of an index a constraint owns — a UNIQUE constraint's backing index or
    /// an EXCLUDE constraint's (spec/design/constraints.md §5.5, gist.md §7). 2BP01, matching
    /// PostgreSQL's "cannot drop index … because constraint … requires it"; `ALTER TABLE … DROP
    /// CONSTRAINT` drops both.
    fn check_index_owner(
        &self,
        target: &DropIndexTarget,
        targets: &[DropIndexTarget],
    ) -> Result<()> {
        let def = &target.def;
        let snap = self.snap_for_scope(&target.scope);
        let Some(t) = snap.and_then(|s| s.table(&target.table_key)) else {
            return Ok(());
        };
        let mut owner: Option<&str> = def.is_unique_constraint().then_some(&*def.name);
        for e in &t.exclusions {
            if e.index == def.name {
                owner = Some(&e.name);
            }
        }
        let Some(owner) = owner else {
            return self.check_index_fk_dependents(target, t, targets);
        };
        Err(EngineError::new(
            SqlState::DependentObjectsStillExist,
            format!(
                "cannot drop index {} because constraint {owner} on table {} requires it",
                def.name, t.name
            ),
        )
        .hinted(&error_hint::drop_owner_instead(owner, &t.name)))
    }

    /// Refuse a `DROP INDEX` of a bare unique index that is the LAST unique key covering a
    /// FOREIGN KEY's referenced column set (constraints.md §5.5 / §6.2 step 4): the FK's existence
    /// probe walks that key, so dropping it would leave the constraint unenforceable (the
    /// `fk_probe` invariant). 2BP01 in the DROP TABLE message shape, naming the first dependent FK
    /// in table-key byte order then definition order. jed resolves the referenced set against ANY
    /// unique key of the parent, so the drop is refused only when neither the primary key nor
    /// another unique index still covers the same set — a documented divergence from PostgreSQL,
    /// which binds the FK to one index and refuses dropping that one even when a twin exists
    /// (§5.5). An FK never crosses domains (temp-tables.md §8), so only the index's own domain is
    /// scanned. An index the same statement drops (`targets`) covers nothing.
    fn check_index_fk_dependents(
        &self,
        target: &DropIndexTarget,
        t: &Table,
        targets: &[DropIndexTarget],
    ) -> Result<()> {
        let def = &target.def;
        let Some(cols) = def.column_ordinals() else {
            return Ok(());
        };
        if !def.unique {
            return Ok(());
        }
        let set = sorted_unique(&cols);
        if !t.pk.is_empty() && sorted_unique(&t.pk) == set {
            return Ok(());
        }
        for ix in &t.indexes {
            let dropped = targets
                .iter()
                .any(|o| o.scope == target.scope && o.def.name == ix.name);
            if dropped || !ix.unique {
                continue;
            }
            if ix
                .column_ordinals()
                .is_some_and(|c| sorted_unique(&c) == set)
            {
                return Ok(());
            }
        }
        let snap = self
            .snap_for_scope(&target.scope)
            .expect("the index's own database resolved");
        let mut tkeys: Vec<&String> = snap.tables.keys().collect();
        tkeys.sort();
        for tk in tkeys {
            let child = &snap.tables[tk];
            for fk in &child.foreign_keys {
                if fk.ref_table == t.name && sorted_unique(&fk.ref_columns) == set {
                    return Err(EngineError::new(
                        SqlState::DependentObjectsStillExist,
                        format!(
                            "cannot drop index {} because other objects depend on it: constraint {} on table {}",
                            def.name, fk.name, child.name
                        ),
                    )
                    .with_detail(self.dependents_detail(&[DepObject::Index {
                        name: def.name.to_string(),
                        table: t.name.clone(),
                        columns: cols.clone(),
                    }])));
                }
            }
        }
        Ok(())
    }

    /// Analyze and run a CREATE TYPE (spec/design/composite.md): reject a duplicate type name
    /// (42710), resolve each field's type (a built-in scalar, or a *previously-defined* composite
    /// — 42704 if unknown; no self- or forward-reference), reject a duplicate field name (42701),
    /// then register the composite type in the catalog. Named composites only.
    pub(crate) fn execute_create_type(&mut self, ct: CreateType) -> Result<Outcome> {
        check_reserved_name("type", &ct.name)?;
        // The type namespace is shared by composite and enum types (enum.md §1).
        if self.read_snap().type_name_taken(&ct.name) {
            return Err(EngineError::new(
                SqlState::DuplicateObject,
                format!("type {} already exists", ct.name),
            ));
        }
        if let Some(labels) = &ct.enum_labels {
            return self.execute_create_enum(&ct.name, labels);
        }
        let mut fields: Vec<CompositeField> = Vec::with_capacity(ct.fields.len());
        for f in &ct.fields {
            if fields.iter().any(|g| g.name == f.name) {
                return Err(EngineError::new(
                    SqlState::DuplicateColumn,
                    format!("attribute {} specified more than once", f.name),
                ));
            }
            // A domain-typed field is its erased base plus the domain use (domain.md §2).
            let erased = self.read_snap().erase_decl(&f.type_name, &f.type_mod)?;
            let erased_def;
            let f = match &erased {
                Some(e) => {
                    erased_def = crate::ast::TypeFieldDef {
                        type_name: e.type_name.clone(),
                        type_mod: e.type_mod.clone(),
                        ..f.clone()
                    };
                    &erased_def
                }
                None => f,
            };
            let mut ftemporal: Option<TemporalTypmod> = None;
            let (fty, fdecimal, fvarchar): (Type, Option<DecimalTypmod>, Option<u32>) =
                if let Some(base) = f.type_name.strip_suffix("[]") {
                    // An array-typed field (spec/design/array.md §12 — the mirror of an
                    // array-of-composite element). The element is a scalar or a *previously-defined*
                    // composite (`element_type_code` 14 + name on disk); a nested-array element
                    // stays deferred (0A000), exactly as for an array column. The declaration's
                    // typmod is the element's (array.md §13).
                    let elem = if let Some(t) = Type::builtin_named(base) {
                        t
                    } else if let Some(ut) = self.read_snap().user_type(base) {
                        ut
                    } else {
                        return Err(EngineError::new(
                            SqlState::UndefinedObject,
                            format!("type does not exist: {base}"),
                        ));
                    };
                    let (elem, tm) = decl_array_elem(elem, &f.type_mod)?;
                    ftemporal = tm.temporal;
                    (Type::Array(Box::new(elem)), tm.decimal, tm.varchar_len)
                } else if Type::builtin_named(&f.type_name).is_some() {
                    let (t, tm) = resolve_builtin_decl(&f.type_name, &f.type_mod)?;
                    ftemporal = tm.temporal;
                    (t, tm.decimal, tm.varchar_len)
                } else if let Some(rdesc) = crate::range::range_by_name(&f.type_name) {
                    // A range-typed field (spec/design/composite.md §3, format_version 41): the
                    // element is carried inline like a range column's, and a range takes no typmod.
                    if f.type_mod.is_some() {
                        return Err(EngineError::new(
                            SqlState::FeatureNotSupported,
                            "a type modifier on a range type is not supported".to_string(),
                        ));
                    }
                    let elem = crate::range::RangeElem::of(rdesc);
                    (Type::Range(Box::new(elem.ty().clone())), None, None)
                } else if let Some(ut) = self.read_snap().user_type(&f.type_name) {
                    // A composite or enum field (composite.md §3, enum.md §1); a host field's
                    // typmod is its typmod_in's (host-types.md §2.5).
                    if let Some(ht) = host_decl_type(&ut, &f.type_mod)? {
                        (ht, None, None)
                    } else {
                        if f.type_mod.is_some() {
                            return Err(EngineError::new(
                                SqlState::FeatureNotSupported,
                                format!(
                                    "a type modifier is not supported for type {}",
                                    f.type_name
                                ),
                            ));
                        }
                        (ut, None, None)
                    }
                } else {
                    return Err(EngineError::new(
                        SqlState::UndefinedObject,
                        format!("type does not exist: {}", f.type_name),
                    ));
                };
            fields.push(CompositeField {
                name: f.name.clone(),
                ty: fty,
                decimal: fdecimal,
                varchar_len: fvarchar,
                temporal: ftemporal,
                not_null: f.not_null,
                domain: erased.map(|e| e.domain),
            });
        }
        // Bound composite-type nesting depth (CLAUDE.md §13; cost.md §7b). A chain of CREATE TYPEs
        // each nesting the previous (`a`, `b AS (x a)`, …) builds unbounded depth across many cheap
        // statements — invisible to the per-statement input-size cap and the parser nesting counter —
        // and every derived recursive walk (codec, comparator, record_out/in, resolve_col_type)
        // recurses to this depth. Reject at the producer so no over-deep type enters the catalog and
        // every downstream walk stays stack-safe. Fields reference only existing types (each already
        // ≤ MAX_COMPOSITE_DEPTH), so this depth computation's recursion is itself bounded.
        let mut cache: HashMap<String, usize> = HashMap::new();
        let mut max_field = 0;
        for f in &fields {
            max_field = max_field.max(self.read_snap().composite_type_depth(&f.ty, &mut cache));
        }
        let depth = 1 + max_field;
        if depth > MAX_COMPOSITE_DEPTH {
            return Err(EngineError::new(
                SqlState::StatementTooComplex,
                format!(
                    "composite type {} nesting depth {depth} exceeds the maximum of {MAX_COMPOSITE_DEPTH}",
                    ct.name
                ),
            ));
        }
        self.working_mut().put_type(CompositeType {
            name: ct.name.clone(),
            fields,
        });
        Ok(Outcome::Statement {
            cost: 0,
            rows_affected: None,
        })
    }

    /// `CREATE TYPE name AS ENUM (labels…)` (spec/design/enum.md §1): each label is at most 63 bytes
    /// (`42602`) and appears once (`42710`, checked in declaration order); the labels take the sort
    /// keys `[0x80]`, `after(…)`, … (§3).
    fn execute_create_enum(&mut self, name: &str, labels: &[String]) -> Result<Outcome> {
        let mut seen: HashSet<&str> = HashSet::with_capacity(labels.len());
        for l in labels {
            check_enum_label(l)?;
            if !seen.insert(l.as_str()) {
                return Err(EngineError::new(
                    SqlState::DuplicateObject,
                    format!("enum label \"{l}\" already exists"),
                ));
            }
        }
        self.working_mut()
            .put_enum(crate::catalog::EnumType::create(name.to_string(), labels));
        Ok(Outcome::Statement {
            cost: 0,
            rows_affected: None,
        })
    }

    /// `ALTER TYPE name ADD VALUE [IF NOT EXISTS] 'new' [BEFORE | AFTER 'existing']`
    /// (spec/design/enum.md §1.1), checked in PostgreSQL's order: the type (`42704` missing, `42809`
    /// not an enum), the label's length (`42602`), its existence (`42710`, or a silent no-op under
    /// `IF NOT EXISTS`), then the neighbor (`22023`). The new label's sort key lies strictly between
    /// its neighbors' (§3; `54000` past 255 bytes), so no stored row or key changes: only the type's
    /// catalog entry, and the resolved column types of the tables that use it.
    pub(crate) fn execute_alter_type(&mut self, at: crate::ast::AlterType) -> Result<Outcome> {
        let done = Outcome::Statement {
            cost: 0,
            rows_affected: None,
        };
        let et = match self.read_snap().user_type(&at.name) {
            None if self.read_snap().domain(&at.name).is_some() => {
                return Err(EngineError::new(
                    SqlState::WrongObjectType,
                    format!("\"{}\" is not an enum", at.name),
                ));
            }
            None => {
                return Err(EngineError::new(
                    SqlState::UndefinedObject,
                    format!("type \"{}\" does not exist", at.name),
                ));
            }
            Some(Type::Composite(_) | Type::Host(_)) => {
                return Err(EngineError::new(
                    SqlState::WrongObjectType,
                    format!("\"{}\" is not an enum", at.name),
                ));
            }
            Some(_) => std::sync::Arc::clone(
                self.read_snap()
                    .enum_type(&at.name)
                    .expect("a user type that is not a composite is an enum"),
            ),
        };
        check_enum_label(&at.label)?;
        if et.by_label(&at.label).is_some() {
            if at.if_not_exists {
                return Ok(done);
            }
            return Err(EngineError::new(
                SqlState::DuplicateObject,
                format!("enum label \"{}\" already exists", at.label),
            ));
        }
        let index = match &at.position {
            None => et.labels().len(),
            Some((before, neighbor)) => {
                let at_neighbor = et.position(neighbor).ok_or_else(|| {
                    EngineError::new(
                        SqlState::InvalidParameterValue,
                        format!("\"{neighbor}\" is not an existing enum label"),
                    )
                })?;
                if *before {
                    at_neighbor
                } else {
                    at_neighbor + 1
                }
            }
        };
        let updated = et.with_label(&at.label, index)?;
        let key = at.name.to_string();
        // A kernel that declares the enum's labels as its shape no longer matches it (D12 item 3).
        self.check_enum_shape_use(&at.name)?;
        self.working_mut().put_enum(updated);
        // Every table whose columns use the type — main and session temp — re-resolves its stored
        // column types against the new label table, so its codec knows the new label.
        let (types, enums) = {
            let main = self.read_snap();
            (main.types.clone(), main.enums.clone())
        };
        self.working_mut()
            .refresh_enum_columns(&key, &types, &enums);
        if self.temp_read_snap().table_count() > 0 {
            self.temp_working_mut()
                .refresh_enum_columns(&key, &types, &enums);
        }
        Ok(done)
    }

    /// Analyze and run a DROP TYPE (spec/design/composite.md §7). RESTRICT (the only behavior
    /// this slice): a missing type is 42704 unless `IF EXISTS`; if any table column or composite
    /// field still references the type, 2BP01; otherwise remove it from the catalog.
    pub(crate) fn execute_drop_type(&mut self, dt: DropType) -> Result<Outcome> {
        // DROP TYPE drops a domain too (PostgreSQL; domain.md §6).
        if self.read_snap().domain(&dt.name).is_some() {
            return self.execute_drop_domain(crate::ast::DropDomain {
                names: vec![dt.name],
                if_exists: dt.if_exists,
                cascade: dt.cascade,
            });
        }
        let ut = self.read_snap().user_type(&dt.name);
        if ut.as_ref().is_some_and(Type::is_host) {
            // A host type belongs to the environment, not the database (host-types.md §2).
            return Err(EngineError::new(
                SqlState::DependentObjectsStillExist,
                format!(
                    "cannot drop type {} because it is registered by the host",
                    dt.name
                ),
            ));
        }
        if ut.is_none() {
            if dt.if_exists {
                return Ok(Outcome::Statement {
                    cost: 0,
                    rows_affected: None,
                });
            }
            return Err(EngineError::new(
                SqlState::UndefinedObject,
                format!("type does not exist: {}", dt.name),
            ));
        }
        if let Some(dep) = self.composite_dependent_any(&dt.name) {
            // PostgreSQL's CASCADE would drop the column or field too: not supported
            // (composite.md §7). CASCADE drops only dependent views (views.md §6.1).
            if dt.cascade {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    format!(
                        "DROP TYPE ... CASCADE of a type a column or field uses is not supported: {dep}"
                    ),
                ));
            }
            return Err(EngineError::new(
                SqlState::DependentObjectsStillExist,
                format!(
                    "cannot drop type {} because other objects depend on it: {}",
                    dt.name, dep
                ),
            )
            .with_detail(self.dependents_detail(&[DepObject::Type(dt.name.clone())])));
        }
        // A stored expression that names the type in a cast or typed literal depends on it
        // (composite.md §7). CASCADE would drop the default, constraint, index, or column: 0A000.
        if let Some(dep) = self.stored_expr_type_dependent(&dt.name, &[]) {
            if dt.cascade {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    format!(
                        "DROP TYPE ... CASCADE of a type a stored expression uses is not supported: {dep}"
                    ),
                ));
            }
            return Err(EngineError::new(
                SqlState::DependentObjectsStillExist,
                format!(
                    "cannot drop type {} because other objects depend on it: {dep}",
                    dt.name
                ),
            )
            .with_detail(self.dependents_detail(&[DepObject::Type(dt.name.clone())])));
        }
        // A function definition naming the type depends on it (builtin-registration.md D12 item
        // 3): 2BP01, or dropped with its users under CASCADE.
        self.drop_type_functions(&dt.name, dt.cascade)?;
        // A view that depends on the type blocks the drop under RESTRICT (2BP01); CASCADE drops it,
        // with every view that depends on it (views.md §6.1).
        let views = self.drop_dependent_views(
            &[(ViewDepKind::Type, dt.name.clone())],
            dt.cascade,
            &[DepObject::Type(dt.name.clone())],
            |d| format!("type {}", d.name),
        )?;
        for name in &views {
            self.remove_view_scoped(name);
        }
        let key = dt.name.to_string();
        if self.read_snap().enum_type(&key).is_some() {
            self.working_mut().remove_enum(&key);
        } else {
            self.working_mut().remove_type(&key);
        }
        Ok(Outcome::Statement {
            cost: 0,
            rows_affected: None,
        })
    }

    /// Analyze and run a CREATE SEQUENCE (spec/design/sequences.md). Resolve the option overrides
    /// against the INCREMENT sign's type defaults, validate the set (22023), reject a relation-
    /// namespace collision (42P07 unless `IF NOT EXISTS`), and register the sequence.
    pub(crate) fn execute_create_sequence(&mut self, cs: CreateSequence) -> Result<Outcome> {
        // The reservation is not a collision, so IF NOT EXISTS does not suppress it
        // (spec/design/introspection.md §4).
        check_reserved_name("sequence", &cs.name)?;
        if self.relation_exists(&cs.name) {
            if cs.if_not_exists {
                return Ok(Outcome::Statement {
                    cost: 0,
                    rows_affected: None,
                });
            }
            return Err(EngineError::new(
                SqlState::DuplicateTable,
                format!("relation already exists: {}", cs.name),
            ));
        }
        if cs.options.sequence_name.is_some() {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "invalid sequence option SEQUENCE NAME".to_string(),
            ));
        }
        let def = build_sequence_def(&cs.name, &cs.options, None)?;
        self.working_mut().put_sequence(def);
        Ok(Outcome::Statement {
            cost: 0,
            rows_affected: None,
        })
    }

    /// Analyze and run a DROP SEQUENCE (spec/design/sequences.md §1). A missing sequence is 42P01
    /// unless `IF EXISTS`; an owning identity or serial column, a column DEFAULT that names the
    /// sequence, or (under RESTRICT) a view blocks the drop with 2BP01. Every name resolves before
    /// any dependency is checked, and an identity column's sequence is refused before any other
    /// dependency, PostgreSQL's order; then the names are dropped left to right.
    pub(crate) fn execute_drop_sequence(&mut self, ds: DropSequence) -> Result<Outcome> {
        // A missing name is 42P01 even after a name the drop would refuse (PostgreSQL resolves the
        // whole list first, `RemoveRelations`).
        for name in &ds.names {
            if self.sequence(name).is_none() && !ds.if_exists {
                return Err(EngineError::new(
                    SqlState::UndefinedTable,
                    format!("sequence does not exist: {name}"),
                ));
            }
        }
        for name in &ds.names {
            if let Some(err) = self.identity_sequence_drop_error(name) {
                return Err(err);
            }
        }
        for name in &ds.names {
            // Missing → 42P01 (unless IF EXISTS; a name listed twice is gone the second time). An
            // OWNED (serial) sequence has a dependent — its column's default — so RESTRICT (the
            // only mode this slice; CASCADE 0A000) is 2BP01 (spec/design/sequences.md §12). Clone
            // the owner ref out so the snapshot borrow ends before the working-snapshot mutation.
            let owner = match self.sequence(name) {
                None => {
                    if ds.if_exists {
                        continue;
                    }
                    return Err(EngineError::new(
                        SqlState::UndefinedTable,
                        format!("sequence does not exist: {name}"),
                    ));
                }
                Some(s) => s
                    .owned_by
                    .as_ref()
                    .map(|o| (s.name.clone(), o.table.clone(), o.column)),
            };
            if let Some((seq_name, owner_table, owner_col)) = owner {
                if ds.cascade {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!(
                            "DROP SEQUENCE ... CASCADE of the owned sequence {seq_name} is not supported"
                        ),
                    ));
                }
                // The owning table is always present (its own DROP TABLE would auto-drop this
                // sequence first), so the column name for the detail resolves. The scope-aware
                // `table` funnel finds an owned TEMP sequence's temp owner (temp-tables.md §8).
                let (col_name, table_name) = self
                    .table(&owner_table)
                    .map(|t| {
                        (
                            t.columns
                                .get(owner_col as usize)
                                .map_or_else(String::new, |c| c.name.clone()),
                            t.name.clone(),
                        )
                    })
                    .unwrap_or_else(|| (String::new(), owner_table.clone()));
                return Err(EngineError::new(
                    SqlState::DependentObjectsStillExist,
                    format!(
                        "cannot drop sequence {seq_name} because other objects depend on it: default value for column {col_name} of table {table_name} depends on sequence {seq_name}"
                    ),
                )
                .with_detail(self.dependents_detail(&[DepObject::Sequence(seq_name.clone())])));
            }
            // A column DEFAULT that names the sequence depends on it (sequences.md §1): 2BP01, as in
            // PostgreSQL. Its CASCADE would drop the default too: not supported.
            let seq_name = self.sequence(name).map(|s| s.name.clone()).unwrap();
            let dep = self
                .read_snap()
                .sequence_default_dependent(&seq_name)
                .or_else(|| self.temp_read_snap().sequence_default_dependent(&seq_name));
            if let Some(dep) = dep {
                if ds.cascade {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!(
                            "DROP SEQUENCE ... CASCADE of a sequence a column default uses is not supported: {dep}"
                        ),
                    ));
                }
                return Err(EngineError::new(
                    SqlState::DependentObjectsStillExist,
                    format!(
                        "cannot drop sequence {seq_name} because other objects depend on it: {dep} depends on sequence {seq_name}"
                    ),
                )
                .with_detail(self.dependents_detail(&[DepObject::Sequence(seq_name.clone())])));
            }
            // A view that depends on the sequence blocks the drop under RESTRICT (2BP01); CASCADE
            // drops it, with every view that depends on it (views.md §6.1).
            let views = self.drop_dependent_views(
                &[(ViewDepKind::Sequence, name.clone())],
                ds.cascade,
                &[DepObject::Sequence(name.clone())],
                |d| format!("sequence {}", d.name),
            )?;
            for view in &views {
                self.remove_view_scoped(view);
            }
            // Not owned: remove from whichever scope owns it (a temp sequence is always owned, so this
            // routed path is reached only for a plain persistent sequence — temp-tables.md §8).
            self.remove_sequence_routed(name);
        }
        Ok(Outcome::Statement {
            cost: 0,
            rows_affected: None,
        })
    }

    /// The 2BP01 for dropping `name` when it is an identity column's sequence, else `None`. The
    /// sequence is internal to its column, so PostgreSQL refuses the drop as soon as it finds it,
    /// even under CASCADE: *cannot drop sequence s because column c of table t requires it*, with
    /// the Hint *You can drop column c of table t instead.* and no Detail (`findDependentObjects`;
    /// error-fields.md §11.9).
    fn identity_sequence_drop_error(&self, name: &str) -> Option<EngineError> {
        let seq = self.sequence(name)?;
        let owner = seq.owned_by.as_ref()?;
        // The scope-aware `table` funnel finds an owned TEMP sequence's temp owner (temp-tables.md
        // §8).
        let table = self.table(&owner.table)?;
        let column = table.columns.get(owner.column as usize)?;
        column.identity.as_ref()?;
        let seq_desc = self.describe_dep(&DepObject::Sequence(seq.name.clone()));
        let column_desc = self.describe_dep(&DepObject::Column {
            table: table.name.clone(),
            column: column.name.clone(),
        });
        Some(
            EngineError::new(
                SqlState::DependentObjectsStillExist,
                format!("cannot drop {seq_desc} because {column_desc} requires it"),
            )
            .hinted(&error_hint::drop_column_instead(&column_desc)),
        )
    }

    /// Analyze and run an `ALTER SEQUENCE [IF EXISTS] s <action>` (spec/design/sequences.md §4/§15).
    /// A missing sequence is 42P01 unless `IF EXISTS` (then a no-op). The option form re-edits the
    /// definition (PG `init_params`, `isInit = false` — only written options change, the counter is
    /// preserved unless `RESTART`); `RENAME TO` moves the catalog key. Touches no session state
    /// (`currval`/`lastval` unchanged). A catalog write (the write path, transactional, §5).
    pub(crate) fn execute_alter_sequence(&mut self, als: AlterSequence) -> Result<Outcome> {
        let existing = match self.sequence(&als.name) {
            Some(d) => d.clone(),
            None => {
                if als.if_exists {
                    return Ok(Outcome::Statement {
                        cost: 0,
                        rows_affected: None,
                    });
                }
                return Err(EngineError::new(
                    SqlState::UndefinedTable,
                    format!("relation does not exist: {}", als.name),
                ));
            }
        };
        match als.action {
            AlterSeqAction::SetOptions { options, restart } => {
                // `AS type` on ALTER is 0A000 — the value type is not persisted (sequences.md §14.4),
                // so the original type for re-deriving a default bound is gone.
                if options.data_type.is_some() {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        "ALTER SEQUENCE ... AS type is not supported".to_string(),
                    ));
                }
                if options.sequence_name.is_some() {
                    return Err(EngineError::new(
                        SqlState::SyntaxError,
                        "invalid sequence option SEQUENCE NAME".to_string(),
                    ));
                }
                let new_def = apply_seq_alter(&existing, &options, restart, SeqDataType::BigInt)?;
                self.put_sequence_routed(new_def);
            }
            AlterSeqAction::Rename(new_name) => {
                self.alter_sequence_rename(&existing, &new_name)?;
            }
        }
        Ok(Outcome::Statement {
            cost: 0,
            rows_affected: None,
        })
    }

    /// `ALTER SEQUENCE s RENAME TO s2` (spec/design/sequences.md §15.3): a collision with any
    /// relation — including `s` itself — is 42P07; otherwise move the entry to the new key. For an
    /// **owned** sequence, the owning column's `DEFAULT nextval('s')` text is rewritten to
    /// `nextval('s2')` so a later INSERT still advances the renamed sequence (jed resolves the
    /// sequence by name, unlike PG's OID reference).
    pub(crate) fn alter_sequence_rename(
        &mut self,
        existing: &SequenceDef,
        new_name: &str,
    ) -> Result<()> {
        check_reserved_name("sequence", new_name)?;
        if self.relation_exists(new_name) {
            return Err(EngineError::new(
                SqlState::DuplicateTable,
                format!("relation already exists: {new_name}"),
            ));
        }
        // Rewrite the owning column's nextval default in place (an owned sequence only) — the rows
        // and store must survive, so this mutates the catalog column, not via `put_table`. The owner
        // table is always present (its DROP TABLE would have auto-dropped this sequence first).
        if let Some(owner) = &existing.owned_by {
            let expr_text = nextval_default_text(new_name);
            let expr = crate::parser::parse_expression(&expr_text)?;
            // Route to the owner's scope so a renamed owned TEMP sequence rewrites its column default
            // in the temp snapshot (temp-tables.md §8).
            self.set_column_default_expr_routed(
                &owner.table.to_string(),
                owner.column as usize,
                DefaultExpr {
                    expr_text,
                    expr,
                    unparsed: false,
                    host_deps: Vec::new(),
                },
            );
        }
        // The views that name the sequence keep naming it (views.md §7.2).
        self.rename_sequence_in_views(&existing.name, new_name)?;
        // So do the table and view column defaults that name it (sequences.md §15.3).
        self.rename_sequence_in_defaults(&existing.name, new_name);
        // Capture the owning scope BEFORE the remove: after dropping the old key the new name is in no
        // scope, so a post-remove route would wrongly default to the main image (temp-tables.md §8).
        let is_temp = self.is_temp_sequence(&existing.name);
        let old_key = existing.name.to_string();
        let mut def = existing.clone();
        def.name = new_name.to_string();
        let w = if is_temp {
            self.temp_working_mut()
        } else {
            self.working_mut()
        };
        w.remove_sequence(&old_key);
        w.put_sequence(def);
        Ok(())
    }

    /// Rewrite every table and view column `DEFAULT`, persistent and session temporary, that names
    /// sequence `old` in a constant `nextval` / `currval` / `setval` argument to name `new`
    /// ([`rename_sequence_in_default`]).
    fn rename_sequence_in_defaults(&mut self, old: &str, new: &str) {
        use super::snapshot::rename_sequence_in_default;
        for temp in [false, true] {
            let snap = if temp {
                self.temp_read_snap()
            } else {
                self.read_snap()
            };
            let mut table_keys: Vec<&String> = snap.tables.keys().collect();
            table_keys.sort();
            let mut column_updates = Vec::new();
            for tk in table_keys {
                for (i, c) in snap.tables[tk].columns.iter().enumerate() {
                    if let Some(de) = rename_sequence_in_default(c.default_expr.as_ref(), old, new)
                    {
                        column_updates.push((tk.clone(), i, de));
                    }
                }
            }
            let mut view_keys: Vec<&String> = snap.views.keys().collect();
            view_keys.sort();
            let mut view_updates = Vec::new();
            for vk in view_keys {
                let view = &snap.views[vk];
                let mut defaults: Option<Vec<_>> = None;
                for (i, d) in view.defaults.iter().enumerate() {
                    if let Some(de) = rename_sequence_in_default(d.as_ref(), old, new) {
                        defaults.get_or_insert_with(|| view.defaults.clone())[i] = Some(de);
                    }
                }
                if let Some(defaults) = defaults {
                    let mut updated = view.clone();
                    updated.defaults = defaults;
                    view_updates.push(updated);
                }
            }
            for (tk, i, de) in column_updates {
                self.set_column_default_expr_routed(&tk, i, de);
            }
            for view in view_updates {
                self.put_view_scoped(view, temp);
            }
        }
    }
}

#[cfg(test)]
mod expr_index_tests {
    //! Expression-index behaviors the shared corpus cannot express (a PG divergence — jed's
    //! text-key collation is C, not the oracle's; on-disk byte round-trip; catalog introspection).
    //! The PG-agreeing behavior (23505, error codes, planner rows) lives in the corpus.
    use crate::{Engine, Outcome, execute};

    fn rows(db: &mut Engine, sql: &str) -> Vec<Vec<crate::Value>> {
        match execute(db, sql).expect(sql) {
            Outcome::Query { rows, .. } => rows,
            other => panic!("expected a query, got {other:?} for {sql}"),
        }
    }

    // A UNIQUE expression index enforces `lower(email)` uniqueness across INSERTs, and survives a
    // serialize→load round trip (format_version 26): the reloaded index still enforces + accelerates.
    #[test]
    fn unique_lower_email_enforced_and_persisted() {
        let mut db = Engine::new();
        execute(&mut db, "CREATE TABLE u (id i32 PRIMARY KEY, email text)").unwrap();
        execute(&mut db, "CREATE UNIQUE INDEX ON u (lower(email))").unwrap();
        execute(&mut db, "INSERT INTO u VALUES (1, 'Alice@X')").unwrap();
        // A case-different duplicate collides on lower(email) (23505).
        let e = execute(&mut db, "INSERT INTO u VALUES (2, 'ALICE@x')").unwrap_err();
        assert_eq!(e.code(), "23505", "case-insensitive uniqueness");
        // A distinct value inserts fine.
        execute(&mut db, "INSERT INTO u VALUES (2, 'bob@x')").unwrap();

        // Round-trip: the v26 catalog re-parses the index expression, and it still enforces.
        let image = db.to_image(256, 1).unwrap();
        let mut re = Engine::from_image(&image).unwrap();
        let dup = execute(&mut re, "INSERT INTO u VALUES (3, 'aLICE@x')").unwrap_err();
        assert_eq!(dup.code(), "23505", "uniqueness survives reload");
        // And the accelerated lookup returns the row.
        let r = rows(&mut re, "SELECT id FROM u WHERE lower(email) = 'alice@x'");
        assert_eq!(r.len(), 1, "one row matches lower(email)='alice@x'");
    }

    // A plain expression index is used by the planner (EXPLAIN names it) and updated across
    // INSERT/UPDATE/DELETE so the accelerated query stays correct.
    #[test]
    fn plain_expr_index_planner_and_maintenance() {
        let mut db = Engine::new();
        execute(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, b i32)").unwrap();
        execute(&mut db, "CREATE INDEX ON t ((a + b))").unwrap();
        // ids 2 and 3 both have a+b = 10 (4+6, 5+5); id 1 has a+b = 5.
        execute(
            &mut db,
            "INSERT INTO t VALUES (1, 2, 3), (2, 4, 6), (3, 5, 5)",
        )
        .unwrap();
        // Filler (a+b ≥ 200) so the index bound's point fetches beat a full scan
        // (cost.md §3 "index_fetch"); a three-row table full-scans.
        execute(
            &mut db,
            "INSERT INTO t SELECT g, g, g FROM generate_series(100, 160) AS g",
        )
        .unwrap();
        // The access-predicate bound names the auto-named expression index (a+b → `t_expr_idx`).
        // The EXPLAIN plan's `detail` column (r[2]) carries "Index bound: using <name>".
        let plan = match execute(&mut db, "EXPLAIN SELECT id FROM t WHERE a + b = 10").unwrap() {
            Outcome::Query { rows, .. } => rows
                .iter()
                .map(|r| format!("{:?}", r[2]))
                .collect::<Vec<_>>()
                .join("\n"),
            _ => unreachable!(),
        };
        assert!(
            plan.contains("t_expr_idx"),
            "plan should name the expr index:\n{plan}"
        );
        // The query returns the two rows whose a+b = 10 (ids 2 and 3), regardless of pushdown.
        let mut ids: Vec<i64> = rows(&mut db, "SELECT id FROM t WHERE a + b = 10")
            .iter()
            .map(|r| match r[0] {
                crate::Value::Int(n) => n,
                _ => panic!(),
            })
            .collect();
        ids.sort_unstable();
        assert_eq!(ids, vec![2, 3]);
        // UPDATE moves an entry; DELETE removes one — the index stays consistent.
        execute(&mut db, "UPDATE t SET a = 100 WHERE id = 2").unwrap(); // a+b now 110
        execute(&mut db, "DELETE FROM t WHERE id = 3").unwrap();
        let after = rows(&mut db, "SELECT id FROM t WHERE a + b = 10");
        assert!(after.is_empty(), "no rows with a+b=10 after update/delete");
    }

    // Non-immutable / non-indexable expression keys are rejected at CREATE INDEX (the exact codes
    // are corpus-checked against PG; here we pin the jed-specific 42P17 immutability rule).
    #[test]
    fn nonimmutable_expression_rejected() {
        let mut db = Engine::new();
        execute(
            &mut db,
            "CREATE TABLE t (id i32 PRIMARY KEY, ts timestamptz, a i32)",
        )
        .unwrap();
        let e = execute(&mut db, "CREATE INDEX ON t ((uuidv4()))").unwrap_err();
        assert_eq!(e.code(), "42P17", "seam function rejected");
        // A cast that consults the session timezone is nonimmutable (index-dependencies.md).
        let e2 = execute(&mut db, "CREATE INDEX ON t ((ts::date))").unwrap_err();
        assert_eq!(e2.code(), "42P17", "timestamptz expression rejected");
        // A bare `(ts)` normalizes to a plain column key — a timestamptz COLUMN is indexable.
        execute(&mut db, "CREATE INDEX ON t ((ts))").expect("bare (ts) is a column key");
    }

    // jed_indexes shows an expression key as its canonical text in the `columns` array.
    #[test]
    fn introspection_shows_expression_text() {
        let mut db = Engine::new();
        execute(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, email text)").unwrap();
        execute(&mut db, "CREATE INDEX ix ON t (lower(email))").unwrap();
        let r = rows(&mut db, "SELECT columns FROM jed_indexes WHERE name = 'ix'");
        assert_eq!(r.len(), 1);
        // columns is text[] = {'lower ( email )'} (the canonical Check-expression text form).
        let s = format!("{:?}", r[0][0]);
        assert!(
            s.contains("lower"),
            "columns should carry the expression text: {s}"
        );
    }
}

#[cfg(test)]
mod partial_index_tests {
    //! Partial-index behaviors the shared corpus cannot express (a PG divergence — jed's syntactic
    //! implication; on-disk byte round-trip; catalog introspection). The
    //! PG-agreeing behavior (23505 among qualifying rows, error codes, planner rows) lives in the
    //! corpus (spec/conformance/suites/ddl/partial_index.test).
    use crate::{Engine, Outcome, execute};

    fn rows(db: &mut Engine, sql: &str) -> Vec<Vec<crate::Value>> {
        match execute(db, sql).expect(sql) {
            Outcome::Query { rows, .. } => rows,
            other => panic!("expected a query, got {other:?} for {sql}"),
        }
    }

    // A UNIQUE partial index constrains ONLY its qualifying rows (indexes.md §9): two `active` rows
    // may not share `amt`, but an `inactive` row may duplicate an `active` one. Survives reload (v27).
    #[test]
    fn partial_unique_constrains_only_qualifying_and_persists() {
        let mut db = Engine::new();
        execute(
            &mut db,
            "CREATE TABLE pt (id i32 PRIMARY KEY, status text, amt i32)",
        )
        .unwrap();
        execute(&mut db, "INSERT INTO pt VALUES (1, 'active', 10)").unwrap();
        execute(
            &mut db,
            "CREATE UNIQUE INDEX pt_uact ON pt (amt) WHERE status = 'active'",
        )
        .unwrap();
        // An inactive row may duplicate the active amt=10 (it is not in the index).
        execute(&mut db, "INSERT INTO pt VALUES (2, 'inactive', 10)").unwrap();
        // A second active amt=10 collides (23505 names the partial index).
        let e = execute(&mut db, "INSERT INTO pt VALUES (3, 'active', 10)").unwrap_err();
        assert_eq!(e.code(), "23505", "two active rows may not share amt");
        // Round-trip: the v27 catalog re-parses the predicate, and it still enforces + exempts.
        let image = db.to_image(256, 1).unwrap();
        let mut re = Engine::from_image(&image).unwrap();
        execute(&mut re, "INSERT INTO pt VALUES (4, 'inactive', 10)")
            .expect("inactive dup still allowed after reload");
        let dup = execute(&mut re, "INSERT INTO pt VALUES (5, 'active', 10)").unwrap_err();
        assert_eq!(dup.code(), "23505", "partial uniqueness survives reload");
    }

    // The planner uses a partial index ONLY when the WHERE contains the predicate conjunct
    // (indexes.md §9) — the syntactic implication gate. EXPLAIN names it when gated, not otherwise.
    #[test]
    fn planner_gates_on_predicate_conjunct() {
        let mut db = Engine::new();
        execute(
            &mut db,
            "CREATE TABLE pt (id i32 PRIMARY KEY, status text, amt i32)",
        )
        .unwrap();
        execute(
            &mut db,
            "INSERT INTO pt VALUES (1,'active',10),(2,'inactive',10),(3,'active',30)",
        )
        .unwrap();
        // Filler (amt ≥ 100) so the index bound's point fetches beat a full scan
        // (cost.md §3 "index_fetch"); a three-row table full-scans.
        execute(
            &mut db,
            "INSERT INTO pt SELECT g, 'active', g FROM generate_series(100, 160) AS g",
        )
        .unwrap();
        execute(
            &mut db,
            "CREATE INDEX pt_amt_active ON pt (amt) WHERE status = 'active'",
        )
        .unwrap();
        let plan = |db: &mut Engine, sql: &str| match execute(db, sql).unwrap() {
            Outcome::Query { rows, .. } => rows
                .iter()
                .map(|r| format!("{:?}", r[2]))
                .collect::<Vec<_>>()
                .join("\n"),
            _ => unreachable!(),
        };
        // Gated: the WHERE contains `status = 'active'` (the predicate), so the index is used.
        let gated = plan(
            &mut db,
            "EXPLAIN SELECT id FROM pt WHERE status = 'active' AND amt = 10",
        );
        assert!(
            gated.contains("pt_amt_active"),
            "gated plan should use the partial index:\n{gated}"
        );
        // Ungated: no predicate conjunct → full scan (the index is NOT named).
        let ungated = plan(&mut db, "EXPLAIN SELECT id FROM pt WHERE amt = 10");
        assert!(
            !ungated.contains("pt_amt_active"),
            "ungated plan must NOT use the partial index:\n{ungated}"
        );
        // Rows are correct either way (the residual filter re-applies the full WHERE).
        let ids: Vec<i64> = rows(
            &mut db,
            "SELECT id FROM pt WHERE status = 'active' AND amt = 10",
        )
        .iter()
        .map(|r| match r[0] {
            crate::Value::Int(n) => n,
            _ => panic!(),
        })
        .collect();
        assert_eq!(ids, vec![1], "only the active amt=10 row");
    }

    // A session-dependent timestamptz-to-date cast is 42P17; a non-boolean predicate is
    // 42804; a partial GIN index is 0A000.
    #[test]
    fn predicate_rejections() {
        let mut db = Engine::new();
        execute(
            &mut db,
            "CREATE TABLE t (id i32 PRIMARY KEY, ts timestamptz, a i32, arr i32[])",
        )
        .unwrap();
        let tz = execute(&mut db, "CREATE INDEX ON t (a) WHERE ts::date IS NULL").unwrap_err();
        assert_eq!(tz.code(), "42P17", "timestamptz predicate rejected");
        let nb = execute(&mut db, "CREATE INDEX ON t (a) WHERE a").unwrap_err();
        assert_eq!(nb.code(), "42804", "non-boolean predicate rejected");
        let gin = execute(&mut db, "CREATE INDEX ON t USING gin (arr) WHERE a > 0").unwrap_err();
        assert_eq!(gin.code(), "0A000", "partial gin index rejected");
    }

    // jed_indexes surfaces a partial index's predicate canonical text; NULL for a non-partial index.
    #[test]
    fn introspection_shows_predicate() {
        let mut db = Engine::new();
        execute(
            &mut db,
            "CREATE TABLE t (id i32 PRIMARY KEY, s text, a i32)",
        )
        .unwrap();
        execute(&mut db, "CREATE INDEX ipart ON t (a) WHERE s = 'x'").unwrap();
        execute(&mut db, "CREATE INDEX ifull ON t (a)").unwrap();
        let r = rows(
            &mut db,
            "SELECT predicate FROM jed_indexes WHERE name = 'ipart'",
        );
        assert_eq!(r.len(), 1);
        let s = format!("{:?}", r[0][0]);
        assert!(s.contains('x'), "predicate should carry the text: {s}");
        let f = rows(
            &mut db,
            "SELECT predicate FROM jed_indexes WHERE name = 'ifull'",
        );
        assert!(
            matches!(f[0][0], crate::Value::Null),
            "a non-partial index has NULL predicate"
        );
    }
}

/// The canonical expression text of an owned sequence's generated `DEFAULT nextval('<seq>')`
/// (space-joined tokens, constraints.md §2). The sequence name is written by grammar.md §3's
/// quoting rule inside the string — bare when a plain lowercase identifier, else `"…"` — so the
/// regclass-style text parse resolves it exactly; the string literal then doubles any `'`.
pub(crate) fn nextval_default_text(seqname: &str) -> String {
    format!(
        "nextval ( '{}' )",
        crate::parser::quote_identifier(seqname).replace('\'', "''")
    )
}

/// The DEFAULT `cast ( default as type )` (alter.md §3.3): the text is the canonical token rendering
/// of the cast (format.md "Check-expression text"), as a DEFAULT written that way stores it.
fn default_as(
    default: DefaultExpr,
    type_name: &str,
    type_mod: Option<TypeMod>,
) -> Result<DefaultExpr> {
    let cast_text = format!(
        "CAST ( {} AS {} )",
        default.expr_text,
        crate::parser::type_name_sql(type_name, type_mod.as_ref()),
    );
    let cast_tokens = crate::lexer::lex(&cast_text)?;
    Ok(DefaultExpr {
        // Every token but the closing `Eof`.
        expr_text: crate::parser::render_tokens(&cast_tokens[..cast_tokens.len() - 1]),
        expr: Expr::Cast {
            inner: Box::new(default.expr),
            type_name: type_name.to_string(),
            type_mod,
            pos: SrcPos::NONE,
            cast_pos: SrcPos::NONE,
            type_pos: SrcPos::NONE,
            noop: Default::default(),
        },
        unparsed: false,
        host_deps: Vec::new(),
    })
}

/// Whether a column DEFAULT is the bare `NULL` literal: on a column whose default is always an
/// expression default it is the same as no default (PostgreSQL's `AddRelationNewConstraints` stores
/// no default for a NULL constant), so it records nothing (constraints.md §2).
fn is_bare_null_default(def: &DefaultDef) -> bool {
    matches!(def.expr, Expr::Literal(Literal::Null, _))
}

/// An enum label is at most 63 bytes (PostgreSQL's `NAMEDATALEN − 1`): `42602` beyond
/// (spec/design/enum.md §1).
fn check_enum_label(label: &str) -> Result<()> {
    if label.len() > crate::enum_type::MAX_LABEL_BYTES {
        return Err(EngineError::new(
            SqlState::InvalidName,
            format!("invalid enum label \"{label}\""),
        )
        .with_detail(Some("Labels must be 63 bytes or less.".to_string())));
    }
    Ok(())
}

/// Apply `rewrite` to the text of every stored expression of `table`, passing it the table's column
/// names.
fn rewrite_stored_expressions(
    table: &mut Table,
    rewrite: impl Fn(&str, &[String]) -> Result<(String, Expr)>,
) -> Result<()> {
    // A rewrite needs every expression's tokens to parse
    // (spec/design/unparsable-definitions.md §3.2–§3.4).
    table.unparsed_error(true)?;
    let columns: Vec<String> = table.columns.iter().map(|c| c.name.clone()).collect();
    let rewrite_text = |text: &str| rewrite(text, &columns);
    for c in &mut table.checks {
        let (text, expr) = rewrite_text(&c.expr_text)?;
        c.expr_text = text;
        c.expr = expr;
    }
    for c in &mut table.columns {
        if let Some(d) = &mut c.default_expr {
            let (text, expr) = rewrite_text(&d.expr_text)?;
            d.expr_text = text;
            d.expr = expr;
        }
        if let Some(g) = &mut c.generated {
            let (text, expr) = rewrite_text(&g.expr_text)?;
            g.expr_text = text;
            g.expr = expr;
        }
    }
    for i in &mut table.indexes {
        for k in &mut i.keys {
            if let IndexKey::Expr(e) = k {
                let (text, expr) = rewrite_text(&e.expr_text)?;
                e.expr_text = text;
                e.expr = expr;
            }
        }
        if let Some(p) = &mut i.predicate {
            let (text, expr) = rewrite_text(&p.expr_text)?;
            p.expr_text = text;
            p.expr = expr;
        }
    }
    Ok(())
}
