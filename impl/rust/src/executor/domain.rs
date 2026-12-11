//! Domains (spec/design/domain.md): erasing a domain-typed declaration to its base type, the
//! per-use **check plan** (§3), and its application at the assignment sites (§4). The DDL that
//! creates, alters, and drops domains is in `domain_ddl.rs`.

use super::*;
use crate::catalog::{DomainType, DomainUse, OnCommit};
use crate::executor::ddl::stale_host_call;
use std::sync::Arc;

/// How deeply domain check expressions may nest while a plan is built — a domain whose check casts
/// to another domain compiles that domain's checks inside its own, so checks that cast to each
/// other in a cycle would otherwise recurse forever; past this depth the build is `54001`, the bound
/// composites use (cost.md §7b, domain.md §3). Only check compiles count: a plan's walk over a
/// type's composites, arrays and domain chain is bounded by the composite depth gate.
pub(crate) const MAX_DOMAIN_PLAN_DEPTH: usize = MAX_COMPOSITE_DEPTH;

/// A declared type name with its domain erased (spec/design/domain.md §2): the base type's name
/// and modifier as the ordinary type resolution reads them, the domain use the declaration
/// records, and the domain's collation (`Some("C")` explicit).
pub(crate) struct ErasedDecl {
    pub(crate) type_name: String,
    pub(crate) type_mod: Option<TypeMod>,
    pub(crate) domain: DomainUse,
    pub(crate) collation: Option<String>,
}

/// The type name + modifier naming a resolved type with its typmods — the spelling the type
/// resolution of a column, field, or cast reads back to the same type.
pub(crate) fn type_target(
    ty: &Type,
    decimal: Option<DecimalTypmod>,
    varchar_len: Option<u32>,
    temporal: Option<TemporalTypmod>,
) -> (String, Option<TypeMod>) {
    let type_mod = match (decimal, varchar_len, temporal) {
        (Some(t), _, _) if t.precision > 0 => Some(TypeMod {
            precision: Some(i64::from(t.precision)),
            scale: Some(i64::from(t.scale)),
            interval_fields: 0,
            host_typmod: None,
        }),
        (_, Some(n), _) => Some(TypeMod {
            precision: Some(i64::from(n)),
            scale: None,
            interval_fields: 0,
            host_typmod: None,
        }),
        (_, _, Some(t)) => Some(TypeMod {
            precision: t.precision.map(i64::from),
            scale: None,
            interval_fields: t.fields,
            host_typmod: None,
        }),
        // A host typmod is spelled back as read: typmod_in cannot be run backwards
        // (host-types.md §2.5).
        _ => host_typmod_of(ty).map(|h| TypeMod {
            precision: None,
            scale: None,
            interval_fields: 0,
            host_typmod: Some(h),
        }),
    };
    (ty.canonical_name(), type_mod)
}

/// Whether a type name is a built-in (scalar, range, or serial pseudo-type) — a name that resolves
/// before any user-defined type does (domain.md §1).
fn is_builtin_type_name(name: &str) -> bool {
    Type::builtin_named(name).is_some() || crate::range::range_by_name(name).is_some()
}

impl Snapshot {
    /// Erase a declared type name naming a domain, or an array of one (spec/design/domain.md §2).
    /// `None` when the name is no domain. A modifier on a domain is `42601`; `d[]` of a domain
    /// whose base is an array is `0A000`, and of one whose base carries a modifier takes it as the
    /// array's element typmod (array.md §13).
    pub(crate) fn erase_decl(
        &self,
        type_name: &str,
        type_mod: &Option<TypeMod>,
    ) -> Result<Option<ErasedDecl>> {
        let (base, element) = match type_name.strip_suffix("[]") {
            Some(b) => (b, true),
            None => (type_name, false),
        };
        if is_builtin_type_name(base) {
            return Ok(None);
        }
        let Some(d) = self.domain(base) else {
            return Ok(None);
        };
        if element {
            if type_mod.is_some() {
                return Err(EngineError::new(
                    SqlState::SyntaxError,
                    format!("type modifier is not allowed for type \"{}\"", d.name),
                ));
            }
            if d.ty.is_array() {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    format!(
                        "an array of domain {} is not supported (its base is an array)",
                        d.name
                    ),
                ));
            }
            let (name, tm) = type_target(&d.ty, d.decimal, d.varchar_len, d.temporal);
            return Ok(Some(ErasedDecl {
                type_name: format!("{name}[]"),
                type_mod: tm,
                domain: DomainUse {
                    name: d.name.clone(),
                    element: true,
                },
                collation: d.collation.clone(),
            }));
        }
        if type_mod.is_some() {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                format!("type modifier is not allowed for type \"{}\"", d.name),
            ));
        }
        let (name, tm) = type_target(&d.ty, d.decimal, d.varchar_len, d.temporal);
        Ok(Some(ErasedDecl {
            type_name: name,
            type_mod: tm,
            domain: DomainUse {
                name: d.name.clone(),
                element: false,
            },
            collation: d.collation.clone(),
        }))
    }

    /// Whether the domain `name` is `target` or has `target` in its chain of domain bases.
    pub(crate) fn domain_reaches(&self, name: &str, target: &str) -> bool {
        let mut cur = name;
        for _ in 0..=self.domain_map().len() {
            if cur == target {
                return true;
            }
            match self.domain(cur).and_then(|d| d.base_domain.as_ref()) {
                Some(DomainUse {
                    name,
                    element: false,
                }) => cur = name,
                _ => return false,
            }
        }
        false
    }

    /// Whether the declaration (`ty`, `du`) holds the domain `target` anywhere **inside** a container
    /// — an array element use, a composite field (at any depth), or a domain whose base does
    /// (spec/design/domain.md §5): the uses an `ALTER DOMAIN` scan cannot reach.
    pub(crate) fn decl_contains_domain(
        &self,
        ty: &Type,
        du: Option<&DomainUse>,
        target: &str,
        depth: usize,
    ) -> bool {
        if depth > MAX_COMPOSITE_DEPTH {
            return false;
        }
        if let Some(u) = du {
            if u.element {
                return self.domain_reaches(&u.name, target)
                    || self.domain_contains(&u.name, target, depth + 1);
            }
            return self.domain_contains(&u.name, target, depth + 1);
        }
        match ty {
            Type::Composite(r) => self.composite_type(&r.name).is_some_and(|ct| {
                ct.fields.iter().any(|f| {
                    f.domain
                        .as_ref()
                        .is_some_and(|u| self.domain_reaches(&u.name, target))
                        || self.decl_contains_domain(&f.ty, f.domain.as_ref(), target, depth + 1)
                })
            }),
            Type::Array(elem) => self.decl_contains_domain(elem, None, target, depth + 1),
            _ => false,
        }
    }

    /// Whether the domain `name`'s erased base holds `target` inside a container (its chain's
    /// innermost base: an element use, or a composite with such a field).
    fn domain_contains(&self, name: &str, target: &str, depth: usize) -> bool {
        let Some(d) = self.domain(name) else {
            return false;
        };
        match &d.base_domain {
            Some(u) if !u.element => self.domain_contains(&u.name, target, depth + 1),
            Some(u) => self.decl_contains_domain(&d.ty, Some(u), target, depth + 1),
            None => self.decl_contains_domain(&d.ty, None, target, depth + 1),
        }
    }
}

/// A compiled domain **check plan** (spec/design/domain.md §3): what assigning a value to one
/// domain use checks.
pub(crate) enum DomainPlan {
    /// A `Direct` use of a domain chain: the base structure's plan first, then NOT NULL (any level),
    /// then the checks innermost level first, each level in name order. `name` is the outermost
    /// domain, the one the errors name.
    Domain {
        name: String,
        not_null: bool,
        checks: Vec<(String, RExpr)>,
        base: Option<Box<DomainPlan>>,
    },
    /// Each element of a non-NULL array.
    Elements(Box<DomainPlan>),
    /// The listed fields of a non-NULL composite, in field order.
    Fields(Vec<(usize, DomainPlan)>),
}

/// Whether a type has a composite anywhere in it (directly or as an array element) — the only
/// non-domain declarations that can hold a domain.
fn type_has_composite(ty: &Type) -> bool {
    match ty {
        Type::Composite(_) => true,
        Type::Array(e) => type_has_composite(e),
        _ => false,
    }
}

/// The one-column relation a domain check resolves against: the checked value, named `value`, of
/// the domain's erased base type (spec/design/domain.md §1). The label is not a writable name, so
/// `d.value` finds no relation (42P01).
pub(crate) fn domain_value_table(d: &DomainType, default_collation: Option<&str>) -> Table {
    let collation = match d.collation.as_deref() {
        Some("C") => None,
        Some(c) => Some(c.to_string()),
        None if d.ty.is_collatable() => default_collation.map(str::to_string),
        None => None,
    };
    Table {
        name: "\u{0}domain".to_string(),
        columns: vec![Column {
            name: "value".to_string(),
            ty: d.ty.clone(),
            decimal: d.decimal,
            varchar_len: d.varchar_len,
            temporal: d.temporal,
            primary_key: false,
            not_null: false,
            default: None,
            default_expr: None,
            identity: None,
            generated: None,
            generated_virtual: false,
            collation,
            no_collation: false,
            collation_conflict: false,
            domain: None,
        }],
        pk: Vec::new(),
        checks: Vec::new(),
        indexes: Vec::new(),
        foreign_keys: Vec::new(),
        exclusions: Vec::new(),
        on_commit: OnCommit::default(),
        scalar_func: false,
    }
}

/// 23502 for a NULL assigned to a NOT NULL domain.
pub(crate) fn domain_not_null_error(domain: &str) -> EngineError {
    EngineError::new(
        SqlState::NotNullViolation,
        format!("domain {domain} does not allow null values"),
    )
    .with_data_type(domain)
}

/// 23514 for a value failing a domain check.
pub(crate) fn domain_check_error(domain: &str, constraint: &str) -> EngineError {
    EngineError::new(
        SqlState::CheckViolation,
        format!("value for domain {domain} violates check constraint \"{constraint}\""),
    )
    .with_data_type(domain)
    .with_constraint(constraint)
}

/// The statement-scoped cache of column check plans (spec/design/domain.md §3): keyed by the
/// column's declared type and domain use, valid for one catalog generation.
#[derive(Default)]
pub(crate) struct DomainPlanCache {
    cat_gen: u64,
    entries: Vec<(Type, Option<DomainUse>, Option<Arc<DomainPlan>>)>,
}

impl DomainPlanCache {
    pub(crate) fn clear(&mut self) {
        self.entries.clear();
    }
}

impl Engine {
    /// Resolve one domain check expression against its domain's `value` scope, to be applied: every
    /// host call must match a dependency recorded with the check, else `XX002`
    /// (builtin-registration.md §7 step 7a). Its volatility and cacheability flow into `params` (a
    /// domain cast is immutable when its checks are).
    pub(crate) fn compile_domain_check(
        &self,
        d: &DomainType,
        c: &crate::catalog::DomainCheck,
        params: &mut ParamTypes,
    ) -> Result<RExpr> {
        let node = self.resolve_domain_check(d, c, params)?;
        if let Some(call) = stale_host_call(&node, self.host_registry(), &c.host_deps) {
            return Err(EngineError::new(
                SqlState::CollationVersionMismatch,
                format!(
                    "check constraint {} of domain {} depends on host function {call} whose \
                     registered component/version no longer matches the file; the constraint \
                     must be re-added",
                    c.name, d.name
                ),
            ));
        }
        Ok(node)
    }

    /// Resolve one domain check expression against its domain's `value` scope, with no dependency
    /// verification ([`compile_domain_check`](Self::compile_domain_check)'s, and
    /// `validate_domain_check_rows`' before it re-records).
    pub(crate) fn resolve_domain_check(
        &self,
        d: &DomainType,
        c: &crate::catalog::DomainCheck,
        params: &mut ParamTypes,
    ) -> Result<RExpr> {
        if c.unparsed {
            return Err(crate::catalog::unparsable_error(format!(
                "check constraint \"{}\" of domain \"{}\"",
                c.name, d.name
            )));
        }
        let depth = self.domain_plan_depth.get();
        if depth >= MAX_DOMAIN_PLAN_DEPTH {
            return Err(EngineError::new(
                SqlState::StatementTooComplex,
                format!("domain check plans nest more than {MAX_DOMAIN_PLAN_DEPTH} levels deep"),
            ));
        }
        let table = domain_value_table(d, self.read_snap().default_collation());
        let scope = Scope::single(self, &table);
        let mut sub = ParamTypes::default();
        self.domain_plan_depth.set(depth + 1);
        let resolved = resolve(&scope, &c.expr, None, &mut AggCtx::Forbidden, &mut sub);
        self.domain_plan_depth.set(depth);
        let (node, _) = resolved?;
        params.nonimmutable |= sub.nonimmutable;
        params.uncacheable |= sub.uncacheable;
        Ok(node)
    }

    /// Build the check plan of a declaration — a type and its domain use (spec/design/domain.md §3).
    /// `None` when nothing in it is a domain. A `Direct` or element use reads its chain from the
    /// main catalog; with no use, a composite or an array of one plans its domain-typed fields.
    pub(crate) fn domain_plan(
        &self,
        ty: &Type,
        du: Option<&DomainUse>,
        params: &mut ParamTypes,
    ) -> Result<Option<DomainPlan>> {
        self.domain_plan_inner(ty, du, params)
    }

    fn domain_plan_inner(
        &self,
        ty: &Type,
        du: Option<&DomainUse>,
        params: &mut ParamTypes,
    ) -> Result<Option<DomainPlan>> {
        let snap = self.read_snap();
        match du {
            Some(u) if u.element => {
                let direct = DomainUse {
                    name: u.name.clone(),
                    element: false,
                };
                Ok(self
                    .domain_plan(ty, Some(&direct), params)?
                    .map(|p| DomainPlan::Elements(Box::new(p))))
            }
            Some(u) => {
                let mut chain: Vec<&DomainType> = Vec::new();
                let mut cur = u.name.as_str();
                loop {
                    let d = snap.domain(cur).ok_or_else(|| {
                        EngineError::new(
                            SqlState::UndefinedObject,
                            format!("type \"{cur}\" does not exist"),
                        )
                    })?;
                    chain.push(d);
                    if chain.len() > snap.domain_map().len() {
                        return Err(EngineError::new(
                            SqlState::DataCorrupted,
                            format!("domain {} has a cyclic base", u.name),
                        ));
                    }
                    match &d.base_domain {
                        Some(b) if !b.element => cur = b.name.as_str(),
                        _ => break,
                    }
                }
                let innermost = *chain.last().expect("a chain has its domain");
                let base = match &innermost.base_domain {
                    Some(b) => self.domain_plan(&innermost.ty, Some(b), params)?,
                    None => self.domain_plan(&innermost.ty, None, params)?,
                };
                let not_null = chain.iter().any(|d| d.not_null.is_some());
                let mut checks = Vec::new();
                for d in chain.iter().rev() {
                    for c in &d.checks {
                        checks.push((c.name.clone(), self.compile_domain_check(d, c, params)?));
                    }
                }
                Ok(Some(DomainPlan::Domain {
                    name: chain[0].name.clone(),
                    not_null,
                    checks,
                    base: base.map(Box::new),
                }))
            }
            None => match ty {
                Type::Composite(r) => {
                    let Some(ct) = snap.composite_type(&r.name) else {
                        return Ok(None);
                    };
                    let mut fields = Vec::new();
                    for (i, f) in ct.fields.iter().enumerate() {
                        if let Some(p) = self.domain_plan(&f.ty, f.domain.as_ref(), params)? {
                            fields.push((i, p));
                        }
                    }
                    Ok((!fields.is_empty()).then_some(DomainPlan::Fields(fields)))
                }
                Type::Array(elem) if type_has_composite(elem) => Ok(self
                    .domain_plan(elem, None, params)?
                    .map(|p| DomainPlan::Elements(Box::new(p)))),
                _ => Ok(None),
            },
        }
    }

    /// The check plan of a declaration, from the statement-scoped cache (built on first use). The
    /// fast path — no domain use and no composite in the type — answers without the cache.
    pub(crate) fn decl_domain_plan(
        &self,
        ty: &Type,
        du: Option<&DomainUse>,
    ) -> Result<Option<Arc<DomainPlan>>> {
        if du.is_none() && !type_has_composite(ty) {
            return Ok(None);
        }
        let generation = self.read_snap().cat_gen;
        {
            let mut cache = self.domain_plans.borrow_mut();
            if cache.cat_gen != generation {
                cache.entries.clear();
                cache.cat_gen = generation;
            }
            if let Some((_, _, p)) = cache
                .entries
                .iter()
                .find(|(t, u, _)| t == ty && u.as_ref() == du)
            {
                return Ok(p.clone());
            }
        }
        let plan = self
            .domain_plan(ty, du, &mut ParamTypes::default())?
            .map(Arc::new);
        self.domain_plans
            .borrow_mut()
            .entries
            .push((ty.clone(), du.cloned(), plan.clone()));
        Ok(plan)
    }

    /// The default a column with none of its own takes from its domain (domain.md §4): a `Direct`
    /// use's domain default, if any.
    pub(crate) fn column_domain_default(
        &self,
        col: &Column,
    ) -> Option<crate::catalog::DefaultExpr> {
        match &col.domain {
            Some(u) if !u.element => self
                .read_snap()
                .domain(&u.name)
                .and_then(|d| d.default.clone()),
            _ => None,
        }
    }

    /// The check plan of a table column (its declared type and domain use).
    pub(crate) fn column_domain_plan(&self, col: &Column) -> Result<Option<Arc<DomainPlan>>> {
        self.decl_domain_plan(&col.ty, col.domain.as_ref())
    }

    /// Check one column's assigned value against its domain plan, if any — the assignment sites of
    /// spec/design/domain.md §4. `rng` is the statement's seam state.
    pub(crate) fn enforce_column_domain(
        &self,
        col: &Column,
        v: &Value,
        rng: &crate::seam::StmtRng,
        meter: &mut Meter,
    ) -> Result<()> {
        let Some(plan) = self.column_domain_plan(col)? else {
            return Ok(());
        };
        let env = EvalEnv {
            exec: self,
            params: &[],
            outer: &[],
            rng,
            ctes: CteCtx::empty(),
            host_batch: None,
        };
        self.apply_domain_plan(&plan, v, &env, meter)
    }

    /// Apply a check plan to a value (spec/design/domain.md §3). Charges only the check
    /// expressions' own evaluation.
    pub(crate) fn apply_domain_plan(
        &self,
        plan: &DomainPlan,
        v: &Value,
        env: &EvalEnv,
        m: &mut Meter,
    ) -> Result<()> {
        match plan {
            DomainPlan::Domain {
                name,
                not_null,
                checks,
                base,
            } => {
                if let Some(b) = base
                    && !matches!(v, Value::Null)
                {
                    self.apply_domain_plan(b, v, env, m)?;
                }
                if *not_null && matches!(v, Value::Null) {
                    return Err(domain_not_null_error(name));
                }
                if checks.is_empty() {
                    return Ok(());
                }
                let check_env = EvalEnv {
                    exec: self,
                    params: &[],
                    outer: &[],
                    rng: env.rng,
                    ctes: CteCtx::empty(),
                    host_batch: None,
                };
                let row = [v.clone()];
                for (cname, rx) in checks {
                    if matches!(rx.eval(&row, &check_env, m)?, Value::Bool(false)) {
                        return Err(domain_check_error(name, cname));
                    }
                }
                Ok(())
            }
            DomainPlan::Elements(p) => {
                if let Value::Array(a) = v {
                    for e in &a.elements {
                        self.apply_domain_plan(p, e, env, m)?;
                    }
                }
                Ok(())
            }
            DomainPlan::Fields(fs) => {
                if let Value::Composite(vals) = v {
                    for (i, p) in fs {
                        if let Some(fv) = vals.get(*i) {
                            self.apply_domain_plan(p, fv, env, m)?;
                        }
                    }
                }
                Ok(())
            }
        }
    }
}
