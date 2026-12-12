//! `CREATE DOMAIN`, `ALTER DOMAIN`, `DROP DOMAIN` (spec/design/domain.md §1, §5, §6).

use super::*;
use crate::ast::{AlterDomain, AlterDomainAction, CheckDef, CreateDomain, DropDomain};
use crate::catalog::{DomainCheck, DomainType, DomainUse};
use crate::executor::ddl::collect_check_host_deps;

fn done(cost: i64) -> Result<Outcome> {
    Ok(Outcome::Statement {
        cost,
        rows_affected: None,
    })
}

fn duplicate_constraint(c: &str, d: &str) -> EngineError {
    EngineError::new(
        SqlState::DuplicateObject,
        format!("constraint \"{c}\" for domain \"{d}\" already exists"),
    )
}

fn missing_constraint(c: &str, d: &str) -> EngineError {
    EngineError::new(
        SqlState::UndefinedObject,
        format!("constraint \"{c}\" of domain \"{d}\" does not exist"),
    )
}

/// The resolved base of a domain declaration: the erased type and typmods, plus the base domain
/// use and what the new domain inherits from it (collation, default — domain.md §1).
struct DomainBase {
    ty: Type,
    decimal: Option<DecimalTypmod>,
    varchar_len: Option<u32>,
    temporal: Option<TemporalTypmod>,
    base_domain: Option<DomainUse>,
    collation: Option<String>,
    default: Option<DefaultExpr>,
}

impl Engine {
    /// Resolve a declared (non-domain) type name and modifier to its type and typmods, as a column
    /// definition does: a scalar with its modifier, an array of a scalar / composite / enum, a
    /// range, a composite or enum. An unknown name is `42704`.
    fn resolve_plain_type(
        &self,
        name: &str,
        type_mod: &Option<TypeMod>,
        pos: SrcPos,
    ) -> Result<(Type, Typmod)> {
        let missing = |n: &str| {
            EngineError::new(
                SqlState::UndefinedObject,
                format!("type \"{n}\" does not exist"),
            )
            .with_position(pos.0)
        };
        if let Some(base) = name.strip_suffix("[]") {
            let elem = match Type::builtin_named(base) {
                Some(t) => t,
                None => self
                    .read_snap()
                    .user_type(base)
                    .ok_or_else(|| missing(name))?,
            };
            // The declaration's typmod is the element's (array.md §13).
            let (elem, tm) = decl_array_elem(elem, type_mod)?;
            return Ok((Type::Array(Box::new(elem)), tm));
        }
        if let Some(rdesc) = crate::range::range_by_name(name) {
            if type_mod.is_some() {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "a type modifier on a range type is not supported",
                ));
            }
            let elem = crate::range::RangeElem::of(rdesc);
            return Ok((Type::Range(Box::new(elem.ty().clone())), Typmod::NONE));
        }
        if Type::builtin_named(name).is_some() {
            return resolve_builtin_decl(name, type_mod);
        }
        match self.read_snap().user_type(name) {
            Some(ut) => {
                if type_mod.is_some()
                    && let Type::Host(h) = &ut
                    && h.entry.as_ref().is_some_and(|e| e.has_typmod())
                {
                    // A host type that registers a typmod takes it as a domain base
                    // (host-types.md §2.5).
                    let ht = host_decl_type(&ut, type_mod)?.unwrap_or(ut);
                    return Ok((ht, Typmod::NONE));
                }
                if type_mod.is_some() {
                    return Err(EngineError::new(
                        SqlState::SyntaxError,
                        format!("type modifier is not allowed for type \"{name}\""),
                    ));
                }
                Ok((ut, Typmod::NONE))
            }
            None => Err(missing(name)),
        }
    }

    fn resolve_domain_base(&self, cd: &CreateDomain) -> Result<DomainBase> {
        let erased = self.read_snap().erase_decl(&cd.type_name, &cd.type_mod)?;
        let (name, tm) = match &erased {
            Some(e) => (e.type_name.clone(), e.type_mod.clone()),
            None => (cd.type_name.clone(), cd.type_mod.clone()),
        };
        let (ty, typmod) = self.resolve_plain_type(&name, &tm, cd.type_pos)?;
        let (collation, default) = match &erased {
            Some(e) => {
                let base = self.read_snap().domain(&e.domain.name);
                (
                    e.collation.clone(),
                    base.filter(|_| !e.domain.element)
                        .and_then(|b| b.default.clone()),
                )
            }
            None => (None, None),
        };
        Ok(DomainBase {
            ty,
            decimal: typmod.decimal,
            varchar_len: typmod.varchar_len,
            temporal: typmod.temporal,
            base_domain: erased.map(|e| e.domain),
            collation,
            default,
        })
    }

    /// Validate one domain `CHECK` (domain.md §1) against the domain being defined: the structural
    /// rejections a table check has, resolution in the `value` scope and a boolean result. Returns
    /// its host-function dependencies: a table `CHECK`'s rule (extensibility.md §7.1.2,
    /// builtin-registration.md §7 step 7a) — each host function declares a component identity
    /// (`42P17`), with no volatility gate.
    fn validate_domain_check(&self, d: &DomainType, def: &CheckDef) -> Result<Vec<HostFuncDep>> {
        reject_check_structure(&def.expr, self.host_registry())?;
        let table = domain_value_table(d, self.read_snap().default_collation());
        let scope = Scope::single(self, &table);
        let (node, ty) = resolve(
            &scope,
            &def.expr,
            None,
            &mut AggCtx::Forbidden,
            &mut ParamTypes::default(),
        )?;
        if !matches!(ty, ResolvedType::Bool | ResolvedType::Null) {
            return Err(type_error(format!(
                "argument of CHECK must be type boolean, not type {}",
                ty.type_name()
            ))
            .with_position(def.expr.location().0));
        }
        collect_check_host_deps(&node, self.host_registry())
    }

    /// The DEFAULT of a domain (domain.md §1): a column expression default over the erased base. A
    /// host function in it takes a column `DEFAULT`'s rule (extensibility.md §7.1.1): admitted,
    /// nothing recorded, resolved only by a write that applies it.
    fn domain_default_of(
        &self,
        d: &DomainType,
        def: &crate::ast::DefaultDef,
    ) -> Result<Option<DefaultExpr>> {
        self.build_domain_default(&d.ty, &d.name, def)
    }

    /// Run `CREATE DOMAIN` (spec/design/domain.md §1).
    pub(crate) fn execute_create_domain(&mut self, cd: CreateDomain) -> Result<Outcome> {
        check_reserved_name("type", &cd.name)?;
        if self.read_snap().type_name_taken(&cd.name) {
            return Err(EngineError::new(
                SqlState::DuplicateObject,
                format!("type \"{}\" already exists", cd.name),
            ));
        }
        let base = self.resolve_domain_base(&cd)?;
        let mut d = DomainType {
            name: cd.name.clone(),
            ty: base.ty,
            decimal: base.decimal,
            varchar_len: base.varchar_len,
            temporal: base.temporal,
            base_domain: base.base_domain,
            collation: base.collation,
            not_null: None,
            default: base.default,
            checks: Vec::new(),
        };
        if let Some(c) = &cd.collation {
            if !d.ty.is_collatable() {
                return Err(type_error(format!(
                    "collations are not supported by type {}",
                    d.ty.canonical_name()
                )));
            }
            resolve_collation_name(self, c)?;
            d.collation = Some(c.clone());
        }
        if let Some(def) = &cd.default {
            d.default = self.domain_default_of(&d, def)?;
        }
        let mut check_deps = Vec::with_capacity(cd.checks.len());
        for def in &cd.checks {
            check_deps.push(self.validate_domain_check(&d, def)?);
        }
        // Naming (domain.md §1): the NOT NULL first, then the checks in declaration order; an
        // explicit name taken already is 42710, a derived one walks past every taken name.
        let explicit: Vec<&str> = cd.checks.iter().filter_map(|c| c.name.as_deref()).collect();
        if let Some(nn) = &cd.not_null {
            d.not_null = Some(match nn {
                Some(n) => n.clone(),
                None => choose_object_name(&cd.name, None, "not_null", |n| explicit.contains(&n)),
            });
        }
        for (def, host_deps) in cd.checks.iter().zip(check_deps) {
            let name = match &def.name {
                Some(n) => {
                    if d.has_constraint(n) {
                        return Err(duplicate_constraint(n, &cd.name));
                    }
                    n.clone()
                }
                None => choose_object_name(&cd.name, None, "check", |n| {
                    d.has_constraint(n) || explicit.contains(&n)
                }),
            };
            d.checks.push(DomainCheck {
                name,
                expr_text: def.text.clone(),
                expr: def.expr.clone(),
                unparsed: false,
                not_valid: false,
                host_deps,
            });
        }
        d.checks.sort_by(|a, b| a.name.cmp(&b.name));
        self.working_mut().put_domain(d);
        done(0)
    }

    /// The domain `name` for `ALTER DOMAIN` / `DROP DOMAIN`: `42704` when no type has the name,
    /// `42809` when a composite or enum does.
    fn domain_for_alter(&self, name: &str, quoted: bool) -> Result<DomainType> {
        if let Some(d) = self.read_snap().domain(name) {
            return Ok(d.clone());
        }
        if self.read_snap().type_name_taken(name) {
            return Err(EngineError::new(
                SqlState::WrongObjectType,
                if quoted {
                    format!("\"{name}\" is not a domain")
                } else {
                    format!("{name} is not a domain")
                },
            ));
        }
        Err(EngineError::new(
            SqlState::UndefinedObject,
            format!("type \"{name}\" does not exist"),
        ))
    }

    /// The tables (main, then session-temporary) to scan for an `ALTER DOMAIN` (domain.md §5), each
    /// with the scope it lives in.
    fn domain_scan_tables(&self) -> Vec<(Option<&'static str>, Table)> {
        let mut out: Vec<(Option<&'static str>, Table)> = self
            .read_snap()
            .tables_sorted()
            .into_iter()
            .map(|t| (Some("main"), t.clone()))
            .collect();
        out.extend(
            self.temp_read_snap()
                .tables_sorted()
                .into_iter()
                .map(|t| (Some("temp"), t.clone())),
        );
        out
    }

    /// `0A000` when a table column holds the domain inside an array or a composite — the values an
    /// `ALTER DOMAIN` scan cannot reach (domain.md §5).
    fn refuse_domain_containers(&self, name: &str) -> Result<()> {
        let snap = self.read_snap();
        for (_, t) in self.domain_scan_tables() {
            for c in &t.columns {
                if snap.decl_contains_domain(&c.ty, c.domain.as_ref(), name, 0) {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!(
                            "cannot alter type \"{name}\" because column \"{}.{}\" uses it",
                            t.name, c.name
                        ),
                    ));
                }
            }
        }
        Ok(())
    }

    /// Scan every stored value of the domain `name` (a column whose `Direct` use reaches it), in
    /// table, column, and row order, calling `bad` on each; the first `true` is the error `fail`
    /// builds from the table and column names (domain.md §5).
    fn scan_domain_values(
        &self,
        name: &str,
        meter: &mut Meter,
        mut bad: impl FnMut(&Value, &mut Meter) -> Result<bool>,
        fail: impl Fn(&str, &str) -> EngineError,
    ) -> Result<()> {
        for (scope, t) in self.domain_scan_tables() {
            let cols: Vec<usize> = t
                .columns
                .iter()
                .enumerate()
                .filter(|(_, c)| {
                    c.domain.as_ref().is_some_and(|u| {
                        !u.element && self.read_snap().domain_reaches(&u.name, name)
                    })
                })
                .map(|(i, _)| i)
                .collect();
            if cols.is_empty() {
                continue;
            }
            let store = self.store_scoped(scope, &t.name);
            let mut mask = vec![false; t.columns.len()];
            for &i in &cols {
                mask[i] = true;
            }
            let (rows, pages, slabs) = store.scan_with_units(&mask)?;
            meter.charge_block(pages, slabs);
            for &i in &cols {
                for (_, row) in &rows {
                    meter.checkpoint()?;
                    meter.charge(COSTS.storage_row_read);
                    let mut row = row.clone();
                    store.resolve_inline_columns(&mut row)?;
                    if bad(&row[i], meter)? {
                        return Err(fail(&t.name, &t.columns[i].name));
                    }
                }
            }
        }
        Ok(())
    }

    /// Validate the domain's check `c` over every stored value (domain.md §5): `23514` on a FALSE.
    /// Every value is checked under the current registry, so `c`'s host-function dependencies are
    /// recorded anew from this resolution rather than verified (extensibility.md §7.1.2's
    /// re-collection; `ADD CONSTRAINT` and `VALIDATE CONSTRAINT`, builtin-registration.md §7 step 7a).
    fn validate_domain_check_rows(
        &self,
        d: &DomainType,
        c: &mut DomainCheck,
        meter: &mut Meter,
    ) -> Result<()> {
        self.refuse_domain_containers(&d.name)?;
        let rx = self.resolve_domain_check(d, c, &mut ParamTypes::default(), false)?;
        c.host_deps = collect_check_host_deps(&rx, self.host_registry())?;
        let rng = self.session.statement_rng();
        let env = EvalEnv {
            exec: self,
            params: &[],
            outer: &[],
            rng: &rng,
            ctes: CteCtx::empty(),
            host_batch: None,
        };
        self.scan_domain_values(
            &d.name,
            meter,
            |v, m| Ok(matches!(rx.eval(std::slice::from_ref(v), &env, m)?, Value::Bool(false))),
            |t, col| {
                EngineError::new(
                    SqlState::CheckViolation,
                    format!(
                        "column \"{col}\" of table \"{t}\" contains values that violate the new constraint"
                    ),
                )
                .with_table(t)
                .with_column(col)
            },
        )
    }

    /// Run `ALTER DOMAIN` (spec/design/domain.md §5).
    pub(crate) fn execute_alter_domain(&mut self, ad: AlterDomain) -> Result<Outcome> {
        let mut d = self.domain_for_alter(&ad.name, false)?;
        let mut meter = self.session.new_meter();
        match ad.action {
            AlterDomainAction::SetDefault(def) => {
                d.default = self.domain_default_of(&d, &def)?;
            }
            AlterDomainAction::DropDefault => {
                if d.default.is_none() {
                    return done(0);
                }
                d.default = None;
            }
            AlterDomainAction::DropNotNull => {
                if d.not_null.is_none() {
                    return done(0);
                }
                d.not_null = None;
            }
            AlterDomainAction::SetNotNull
            | AlterDomainAction::AddNotNull {
                name: _,
                not_valid: _,
            } => {
                let (name, not_valid) = match &ad.action {
                    AlterDomainAction::AddNotNull { name, not_valid } => (name.clone(), *not_valid),
                    _ => (None, false),
                };
                if not_valid {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        "NOT NULL constraints cannot be marked NOT VALID",
                    ));
                }
                if d.not_null.is_some() {
                    return done(0);
                }
                if let Some(n) = &name
                    && d.has_constraint(n)
                {
                    return Err(duplicate_constraint(n, &d.name));
                }
                self.refuse_domain_containers(&d.name)?;
                self.scan_domain_values(
                    &d.name,
                    &mut meter,
                    |v, _| Ok(matches!(v, Value::Null)),
                    |t, col| {
                        EngineError::new(
                            SqlState::NotNullViolation,
                            format!("column \"{col}\" of table \"{t}\" contains null values"),
                        )
                        .with_table(t)
                        .with_column(col)
                    },
                )?;
                d.not_null = Some(match name {
                    Some(n) => n,
                    None => choose_object_name(&d.name, None, "not_null", |n| d.has_constraint(n)),
                });
            }
            AlterDomainAction::AddCheck { check, not_valid } => {
                let host_deps = self.validate_domain_check(&d, &check)?;
                let name = match &check.name {
                    Some(n) => {
                        if d.has_constraint(n) {
                            return Err(duplicate_constraint(n, &d.name));
                        }
                        n.clone()
                    }
                    None => choose_object_name(&d.name, None, "check", |n| d.has_constraint(n)),
                };
                let mut c = DomainCheck {
                    name,
                    expr_text: check.text.clone(),
                    expr: check.expr.clone(),
                    unparsed: false,
                    not_valid,
                    host_deps,
                };
                if !not_valid {
                    self.validate_domain_check_rows(&d, &mut c, &mut meter)?;
                }
                d.checks.push(c);
                d.checks.sort_by(|a, b| a.name.cmp(&b.name));
            }
            AlterDomainAction::DropConstraint { name, if_exists } => {
                if d.not_null.as_deref() == Some(name.as_str()) {
                    d.not_null = None;
                } else if let Some(i) = d.checks.iter().position(|c| c.name == name) {
                    d.checks.remove(i);
                } else if if_exists {
                    return done(0);
                } else {
                    return Err(missing_constraint(&name, &d.name));
                }
            }
            AlterDomainAction::ValidateConstraint(name) => {
                let Some(i) = d.checks.iter().position(|c| c.name == name) else {
                    if d.not_null.as_deref() == Some(name.as_str()) {
                        return Err(EngineError::new(
                            SqlState::WrongObjectType,
                            format!(
                                "constraint \"{name}\" of domain \"{}\" is not a check constraint",
                                d.name
                            ),
                        ));
                    }
                    return Err(missing_constraint(&name, &d.name));
                };
                if !d.checks[i].not_valid {
                    return done(0);
                }
                let mut c = d.checks[i].clone();
                self.validate_domain_check_rows(&d, &mut c, &mut meter)?;
                d.checks[i].not_valid = false;
                d.checks[i].host_deps = c.host_deps;
            }
            AlterDomainAction::RenameConstraint { from, to } => {
                if !d.has_constraint(&from) {
                    return Err(missing_constraint(&from, &d.name));
                }
                if from != to && d.has_constraint(&to) {
                    return Err(duplicate_constraint(&to, &d.name));
                }
                if d.not_null.as_deref() == Some(from.as_str()) {
                    d.not_null = Some(to);
                } else if let Some(c) = d.checks.iter_mut().find(|c| c.name == from) {
                    c.name = to;
                }
                d.checks.sort_by(|a, b| a.name.cmp(&b.name));
            }
            AlterDomainAction::RenameTo(new) => {
                return self.rename_domain(d, new);
            }
        }
        self.working_mut().put_domain(d);
        done(meter.accrued)
    }

    /// `ALTER DOMAIN d RENAME TO new` (domain.md §5): every by-name reference follows; `0A000` while
    /// a view or a stored expression names the domain.
    fn rename_domain(&mut self, mut d: DomainType, new: String) -> Result<Outcome> {
        check_reserved_name("type", &new)?;
        if self.read_snap().type_name_taken(&new) {
            return Err(EngineError::new(
                SqlState::DuplicateObject,
                format!("type \"{new}\" already exists"),
            ));
        }
        let old = d.name.clone();
        if !self
            .views_depending_on_set(&[(ViewDepKind::Type, old.clone())])
            .is_empty()
        {
            return Err(rename_blocked(&old, "a view depends on it"));
        }
        if let Some(what) = self.stored_expr_type_dependent(&old, &[]) {
            return Err(rename_blocked(
                &old,
                &format!("{what} names it in its stored expression text"),
            ));
        }
        if let Some(d) = self.read_snap().functions_naming_type(&old).first() {
            return Err(rename_blocked(
                &old,
                &format!("function {} names it in its signature", d.display()),
            ));
        }
        let rename_use = |u: &mut Option<DomainUse>| {
            if let Some(u) = u
                && u.name == old
            {
                u.name = new.clone();
            }
        };
        // Other domains' bases, composite fields, and table columns (main and temporary).
        let others: Vec<DomainType> = self
            .read_snap()
            .domains_sorted()
            .into_iter()
            .filter(|o| o.name != old)
            .cloned()
            .collect();
        for mut o in others {
            if o.base_domain.as_ref().is_some_and(|u| u.name == old) {
                rename_use(&mut o.base_domain);
                self.working_mut().put_domain(o);
            }
        }
        let comps: Vec<CompositeType> = self
            .read_snap()
            .composite_types_sorted()
            .into_iter()
            .cloned()
            .collect();
        for mut ct in comps {
            if ct
                .fields
                .iter()
                .any(|f| f.domain.as_ref().is_some_and(|u| u.name == old))
            {
                for f in &mut ct.fields {
                    rename_use(&mut f.domain);
                }
                self.working_mut().put_type(ct);
            }
        }
        for temp in [false, true] {
            let tables: Vec<Table> = if temp {
                self.temp_read_snap()
                    .tables_sorted()
                    .into_iter()
                    .cloned()
                    .collect()
            } else {
                self.read_snap()
                    .tables_sorted()
                    .into_iter()
                    .cloned()
                    .collect()
            };
            for mut t in tables {
                if !t
                    .columns
                    .iter()
                    .any(|c| c.domain.as_ref().is_some_and(|u| u.name == old))
                {
                    continue;
                }
                for c in &mut t.columns {
                    rename_use(&mut c.domain);
                }
                if temp {
                    self.temp_working_mut().replace_table_def(t);
                } else {
                    self.working_mut().replace_table_def(t);
                }
            }
        }
        self.working_mut().remove_domain(&old);
        d.name = new;
        self.working_mut().put_domain(d);
        done(0)
    }

    /// The first stored expression that names the user-defined type `name` as a type — a cast target
    /// or a typed literal ([`expr_names_type`]) — described as PostgreSQL's `2BP01` detail names the
    /// dependent (composite.md §7). Scanned in a fixed order (CLAUDE.md §8): the main then the
    /// session-temporary tables in name byte order, each table's columns in ordinal order (`DEFAULT`,
    /// then generation expression), its `CHECK`s in stored order, its indexes' key expressions and
    /// predicates in index-name order; then the domains in name order (default, then checks),
    /// skipping the domains in `dropping`. Stored text this binary cannot parse falls back to the
    /// conservative identifier-token scan.
    pub(crate) fn stored_expr_type_dependent(
        &self,
        name: &str,
        dropping: &[String],
    ) -> Option<String> {
        let names = |text: &str, expr: &crate::ast::Expr, unparsed: bool| {
            if unparsed {
                crate::parser::text_names_identifier(text, name)
            } else {
                super::generated::expr_names_type(expr, name)
            }
        };
        for snap in [self.read_snap(), self.temp_read_snap()] {
            for t in snap.tables_sorted() {
                for c in &t.columns {
                    if let Some(de) = &c.default_expr
                        && names(&de.expr_text, &de.expr, de.unparsed)
                    {
                        return Some(format!(
                            "default value for column {} of table {}",
                            c.name, t.name
                        ));
                    }
                    if let Some(de) = &c.generated
                        && names(&de.expr_text, &de.expr, de.unparsed)
                    {
                        return Some(format!("column {} of table {}", c.name, t.name));
                    }
                }
                for ck in &t.checks {
                    if names(&ck.expr_text, &ck.expr, ck.unparsed) {
                        return Some(format!("constraint {} on table {}", ck.name, t.name));
                    }
                }
                let mut indexes: Vec<&crate::catalog::IndexDef> = t.indexes.iter().collect();
                indexes.sort_by(|a, b| a.name.cmp(&b.name));
                for ix in indexes {
                    let keys = ix.keys.iter().filter_map(|k| match k {
                        crate::catalog::IndexKey::Expr(e) => Some(e),
                        crate::catalog::IndexKey::Column(_) => None,
                    });
                    if keys
                        .chain(ix.predicate.as_ref())
                        .any(|e| names(&e.expr_text, &e.expr, e.unparsed))
                    {
                        return Some(format!("index {}", ix.name));
                    }
                }
            }
        }
        for d in self.read_snap().domains_sorted() {
            if dropping.contains(&d.name) {
                continue;
            }
            if let Some(de) = &d.default
                && names(&de.expr_text, &de.expr, de.unparsed)
            {
                return Some(format!("type {}", d.name));
            }
            for ck in &d.checks {
                if names(&ck.expr_text, &ck.expr, ck.unparsed) {
                    return Some(format!("constraint {}", ck.name));
                }
            }
        }
        None
    }

    /// The dependents that block dropping the domain `name` (domain.md §6), ignoring any domain in
    /// `dropping`: a table column (main or temporary), a composite field, another domain's base.
    fn domain_dependent(&self, name: &str, dropping: &[String]) -> Option<String> {
        for snap in [self.read_snap(), self.temp_read_snap()] {
            for t in snap.tables_sorted() {
                for c in &t.columns {
                    if c.domain.as_ref().is_some_and(|u| u.name == name) {
                        return Some(format!("column {} of table {}", c.name, t.name));
                    }
                }
            }
        }
        for ct in self.read_snap().composite_types_sorted() {
            for f in &ct.fields {
                if f.domain.as_ref().is_some_and(|u| u.name == name) {
                    return Some(format!("field {} of type {}", f.name, ct.name));
                }
            }
        }
        for o in self.read_snap().domains_sorted() {
            if !dropping.contains(&o.name) && o.base_domain.as_ref().is_some_and(|u| u.name == name)
            {
                return Some(format!("type {}", o.name));
            }
        }
        None
    }

    /// Run `DROP DOMAIN` (spec/design/domain.md §6); `DROP TYPE` of a domain comes here too.
    pub(crate) fn execute_drop_domain(&mut self, dd: DropDomain) -> Result<Outcome> {
        let mut names: Vec<String> = Vec::new();
        for n in &dd.names {
            if self.read_snap().domain(n).is_none() {
                if self.read_snap().type_name_taken(n) {
                    return Err(EngineError::new(
                        SqlState::WrongObjectType,
                        format!("\"{n}\" is not a domain"),
                    ));
                }
                if dd.if_exists {
                    continue;
                }
                return Err(EngineError::new(
                    SqlState::UndefinedObject,
                    format!("type \"{n}\" does not exist"),
                ));
            }
            if !names.contains(n) {
                names.push(n.clone());
            }
        }
        let roots: Vec<DepObject> = names.iter().cloned().map(DepObject::Type).collect();
        for n in &names {
            if let Some(dep) = self.domain_dependent(n, &names) {
                if dd.cascade {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!(
                            "DROP DOMAIN ... CASCADE of a domain a column, field, or domain uses is not supported: {dep}"
                        ),
                    ));
                }
                return Err(EngineError::new(
                    SqlState::DependentObjectsStillExist,
                    format!("cannot drop type {n} because other objects depend on it: {dep}"),
                )
                .with_detail(self.dependents_detail(&roots)));
            }
        }
        // A stored expression that names a domain in a cast or typed literal depends on it
        // (composite.md §7). CASCADE would drop the default, constraint, index, or column: 0A000.
        for n in &names {
            if let Some(dep) = self.stored_expr_type_dependent(n, &names) {
                if dd.cascade {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!(
                            "DROP DOMAIN ... CASCADE of a domain a stored expression uses is not supported: {dep}"
                        ),
                    ));
                }
                return Err(EngineError::new(
                    SqlState::DependentObjectsStillExist,
                    format!("cannot drop type {n} because other objects depend on it: {dep}"),
                )
                .with_detail(self.dependents_detail(&roots)));
            }
        }
        // A function definition naming a domain depends on it (builtin-registration.md D12 item 3).
        for n in &names {
            self.drop_type_functions(n, dd.cascade)?;
        }
        let deps: Vec<(ViewDepKind, String)> = names
            .iter()
            .map(|n| (ViewDepKind::Type, n.clone()))
            .collect();
        let views =
            self.drop_dependent_views(&deps, dd.cascade, &roots, |d| format!("type {}", d.name))?;
        for v in &views {
            self.remove_view_scoped(v);
        }
        for n in &names {
            self.working_mut().remove_domain(n);
        }
        done(0)
    }
}

fn rename_blocked(name: &str, why: &str) -> EngineError {
    EngineError::new(
        SqlState::FeatureNotSupported,
        format!("cannot rename domain {name}: {why}"),
    )
}
