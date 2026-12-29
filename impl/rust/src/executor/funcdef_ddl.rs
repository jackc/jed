//! CREATE / DROP / ALTER FUNCTION … LANGUAGE internal (builtin-registration.md D12 item 2, step
//! D12a). The checks run in this order: the session's allow_host_kernels for a host kernel (42501),
//! the name's kind (42723), the types (42704), the signature's uniqueness (42723) or OR REPLACE's
//! rules (42P13), the result and parameter list (42P13), the kernel (42883), the contract (22023),
//! the restated facts (22023) and the defaults. Mirrors impl/go/funcdef_ddl.go.

use super::*;
use crate::ast::{AlterFunction, CreateFunction, DropFunction, FuncRef};
use crate::extension::{HostFunction, Volatility};
use crate::host_type::DeclaredType;
use crate::kernel_registry::{KernelSlotKind, kernel_component};
use crate::parser::quote_identifier;
use std::collections::HashSet;
use std::sync::Arc;

fn done() -> Result<Outcome> {
    Ok(Outcome::Statement {
        cost: 0,
        rows_affected: None,
    })
}

/// An object that uses a function definition.
struct FuncUse {
    desc: String,
    /// A view (dropped by CASCADE).
    view: Option<String>,
    /// A definition whose DEFAULT calls the function (dropped by CASCADE). Neither: a stored
    /// expression (0A000 under CASCADE).
    def: Option<Arc<FuncDef>>,
    /// An operator, aggregate or cast whose function this is (opdef.rs), dropped by CASCADE.
    set: DefSet,
}

/// Whether a stored expression calls a function named `name` (stored text this binary cannot parse
/// falls back to the identifier-token scan).
fn expr_calls_name(text: &str, expr: &Expr, unparsed: bool, name: &str) -> bool {
    if unparsed {
        return crate::parser::text_names_identifier(text, name);
    }
    let mut req = PrivReq::default();
    collect_expr_privs(expr, &mut req, &HashSet::new());
    req.functions.iter().any(|f| f == name)
}

/// DROP or ALTER FUNCTION naming an aggregate (PostgreSQL's 42809).
fn aggregate_not_function(name: &str) -> EngineError {
    EngineError::new(
        SqlState::WrongObjectType,
        format!("\"{name}\" is an aggregate function"),
    )
    .hinted("Use DROP AGGREGATE to drop aggregate functions.")
}

/// A volatility's SQL keyword.
fn volatility_keyword(v: Volatility) -> &'static str {
    match v {
        Volatility::Immutable => "IMMUTABLE",
        Volatility::Stable => "STABLE",
        Volatility::Volatile => "VOLATILE",
    }
}

/// Compare the facts a definition restates with its kernel's (22023): a definition's facts are its
/// kernel's (D12 item 2), so a clause is a check.
fn check_restated_facts(cf: &CreateFunction, k: &FuncKernel) -> Result<()> {
    let facts = k.facts();
    let mismatch = |fact: &str, kernel: String, declared: String| {
        EngineError::new(
            SqlState::InvalidParameterValue,
            format!(
                "function {}: kernel {} is {kernel}; the definition declares {declared}",
                cf.name, cf.kernel
            ),
        )
        .with_detail(Some(format!(
            "A function's {fact} is its kernel's: a definition may restate it, not change it."
        )))
    };
    if let Some(v) = cf.volatility
        && v != facts.volatility
    {
        return Err(mismatch(
            "volatility",
            volatility_keyword(facts.volatility).to_string(),
            volatility_keyword(v).to_string(),
        ));
    }
    let strict_word = |b: bool| if b { "STRICT" } else { "CALLED ON NULL INPUT" };
    if let Some(s) = cf.strict
        && s != facts.strict
    {
        return Err(mismatch(
            "strictness",
            strict_word(facts.strict).to_string(),
            strict_word(s).to_string(),
        ));
    }
    let leak_word = |lp: bool| if lp { "LEAKPROOF" } else { "NOT LEAKPROOF" };
    if let Some(lp) = cf.leakproof
        && lp != !facts.traps
    {
        return Err(mismatch(
            "leakproofness",
            leak_word(!facts.traps).to_string(),
            leak_word(lp).to_string(),
        ));
    }
    if let Some(c) = cf.cost
        && c != facts.cost
    {
        return Err(mismatch(
            "cost",
            format!("COST {}", facts.cost),
            format!("COST {c}"),
        ));
    }
    if let Some(r) = cf.rows
        && let FuncKernel::Host(h) = k
        && r != h.rows
    {
        return Err(mismatch(
            "row estimate",
            format!("ROWS {}", h.rows),
            format!("ROWS {r}"),
        ));
    }
    Ok(())
}

/// Check a parameter list as PostgreSQL does (42P13): a VARIADIC parameter is the last; a parameter
/// after one with a default has one; a name is used once.
fn check_func_params(d: &FuncDef) -> Result<()> {
    let invalid = |msg: String| EngineError::new(SqlState::InvalidFunctionDefinition, msg);
    let mut seen_default = false;
    for (i, p) in d.params.iter().enumerate() {
        if p.variadic && i != d.params.len() - 1 {
            return Err(invalid(
                "VARIADIC parameter must be the last input parameter".to_string(),
            ));
        }
        if p.default.is_some() {
            seen_default = true;
        } else if seen_default {
            return Err(invalid(
                "input parameters after one with a default value must also have defaults"
                    .to_string(),
            ));
        }
        if !p.name.is_empty() && d.params[..i].iter().any(|q| q.name == p.name) {
            return Err(invalid(format!(
                "parameter name \"{}\" used more than once",
                p.name
            )));
        }
    }
    Ok(())
}

/// Apply OR REPLACE's rules (PostgreSQL's ProcedureCreate): the result type, the input parameters'
/// names and their defaults stay (42P13).
fn check_replaceable(old: &FuncDef, d: &FuncDef) -> Result<()> {
    let hint = format!("Use DROP FUNCTION {} first.", old.display());
    let invalid =
        |msg: String| EngineError::new(SqlState::InvalidFunctionDefinition, msg).hinted(&hint);
    if old.window != d.window {
        let detail = if old.window {
            "is a window function."
        } else {
            "is a function."
        };
        return Err(
            EngineError::new(SqlState::WrongObjectType, "cannot change routine kind")
                .with_detail(Some(format!("\"{}\" {detail}", old.name))),
        );
    }
    if old.set != d.set || old.return_type() != d.return_type() {
        return Err(invalid(
            "cannot change return type of existing function".to_string(),
        ));
    }
    if old.return_type() == "record" && old.returns() != d.returns() {
        // A row type of two or more columns keeps its names and types (PostgreSQL's equalRowTypes).
        return Err(
            invalid("cannot change return type of existing function".to_string()).with_detail(
                Some("Row type defined by OUT parameters is different.".to_string()),
            ),
        );
    }
    for (i, p) in old.params.iter().enumerate() {
        if !p.name.is_empty() && p.name != d.params[i].name {
            return Err(invalid(format!(
                "cannot change name of input parameter \"{}\"",
                p.name
            )));
        }
    }
    let count = |f: &FuncDef| f.params.iter().filter(|p| p.default.is_some()).count();
    if count(d) < count(old) {
        return Err(invalid(
            "cannot remove parameter defaults from existing function".to_string(),
        ));
    }
    Ok(())
}

/// The 42723 of a name a built-in function of another kind than `want` holds (D10): the kind the
/// registry's reserved tier `tier` fixed for it.
fn check_builtin_kind(tier: &ReservedTier, name: &str, want: FuncKind) -> Result<()> {
    if let Some(k) = tier.kind(name)
        && k != want
    {
        return Err(EngineError::new(
            SqlState::DuplicateFunction,
            format!("function {name}: a built-in {} has this name", k.describe()),
        ));
    }
    Ok(())
}

/// Set definition `d`'s result from CREATE FUNCTION's RETURNS: a type, SETOF a type (record
/// included), or TABLE(name type, …), whose names are distinct (42P13). A set of a composite or
/// table row type, which PostgreSQL expands into its fields, and a TABLE column of a pseudo-type are
/// 0A000.
fn define_result(snap: &Snapshot, cf: &CreateFunction, d: &mut FuncDef) -> Result<()> {
    d.set = cf.set;
    if let Some(cols) = &cf.columns {
        let mut out = Vec::with_capacity(cols.len());
        for (i, c) in cols.iter().enumerate() {
            if cols[..i].iter().any(|p| p.name == c.name) {
                return Err(EngineError::new(
                    SqlState::InvalidFunctionDefinition,
                    format!("parameter name \"{}\" used more than once", c.name),
                )
                .with_position(c.type_pos.0));
            }
            let t = snap
                .func_type_spelling(&c.type_name, c.array)
                .map_err(|e| e.with_position(c.type_pos.0))?;
            if snap.func_type(&t).is_ok_and(|bt| bt.pseudo.is_some()) {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    format!("a RETURNS TABLE column of type {t} is not supported"),
                )
                .with_position(c.type_pos.0));
            }
            out.push(FuncParam {
                name: c.name.clone(),
                ty: t,
                variadic: false,
                default: None,
            });
        }
        d.columns = Some(out);
        return Ok(());
    }
    if cf.set && cf.result == "record" && !cf.result_array {
        d.result = "record".to_string();
        return Ok(());
    }
    let res = snap
        .func_type_spelling(&cf.result, cf.result_array)
        .map_err(|e| e.with_position(cf.result_pos.0))?;
    if cf.set
        && snap
            .func_type(&res)
            .is_ok_and(|bt| bt.pseudo.is_none() && matches!(bt.rt, ResolvedType::Composite(_)))
    {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            format!("RETURNS SETOF {res} is not supported: declare its columns with RETURNS TABLE"),
        )
        .with_position(cf.result_pos.0));
    }
    d.result = res;
    Ok(())
}

impl Engine {
    /// Apply D10 among a name's registrations: a set-returning definition beside a preloaded or
    /// defined scalar function of its name, or the reverse, is 42723 (the definition it replaces
    /// aside).
    fn check_definition_kind(&self, d: &FuncDef, want: FuncKind) -> Result<()> {
        let base = self.session.env.functions();
        for &id in base.functions_named(&d.name) {
            let f = base.function(id);
            if id < base.file_base && f.func_kind() != want {
                return Err(EngineError::new(
                    SqlState::DuplicateFunction,
                    format!(
                        "function {}: a host {} has this name",
                        d.name,
                        f.func_kind().describe()
                    ),
                ));
            }
        }
        let key = d.key();
        for o in self.read_snap().functions_named(&d.name) {
            if o.key() == key {
                continue;
            }
            let k = o.kind();
            if k != want {
                return Err(EngineError::new(
                    SqlState::DuplicateFunction,
                    format!("function {}: a {} has this name", d.name, k.describe()),
                ));
            }
        }
        Ok(())
    }

    /// Run CREATE [OR REPLACE] FUNCTION.
    pub(crate) fn execute_create_function(&mut self, cf: CreateFunction) -> Result<Outcome> {
        check_reserved_name("function", &cf.name)?;
        let base = Arc::clone(self.session.env.functions_arc());
        if !kernel_component(&cf.kernel).is_empty() && !self.session.allow_host_kernels() {
            return Err(EngineError::new(
                SqlState::InsufficientPrivilege,
                format!(
                    "permission denied: binding host kernel {} is not permitted in this session",
                    cf.kernel
                ),
            ));
        }
        // One kind per name (D10): a built-in or preloaded aggregate, window, or set-returning name
        // for a scalar definition (a scalar name for a set-returning one).
        let want = match (cf.window, cf.set) {
            // PostgreSQL accepts the definition and fails its every call (42P13); no kernel could
            // return a set of rows per window row, so jed refuses it here.
            (true, true) => {
                return Err(EngineError::new(
                    SqlState::InvalidFunctionDefinition,
                    "window functions cannot return sets",
                ));
            }
            (false, true) => FuncKind::SetReturning,
            (true, false) => FuncKind::Window,
            (false, false) => FuncKind::Scalar,
        };
        check_builtin_kind(base.reserved_tier(), &cf.name, want)?;
        if base.is_aggregate(&cf.name) {
            return Err(EngineError::new(
                SqlState::DuplicateFunction,
                format!("function {}: a host aggregate has this name", cf.name),
            ));
        }
        if self.read_snap().aggregate_named(&cf.name) {
            return Err(EngineError::new(
                SqlState::DuplicateFunction,
                format!("function {}: an aggregate has this name", cf.name),
            ));
        }
        let snap = self.read_snap();
        let mut d = FuncDef {
            name: cf.name.clone(),
            params: Vec::with_capacity(cf.params.len()),
            result: String::new(),
            set: false,
            columns: None,
            window: cf.window,
            kernel: String::new(),
            version: 0,
        };
        for p in &cf.params {
            let t = snap
                .func_type_spelling(&p.type_name, p.array)
                .map_err(|e| e.with_position(p.type_pos.0))?;
            d.params.push(FuncParam {
                name: p.name.clone(),
                ty: t,
                variadic: p.variadic,
                default: p.default.clone(),
            });
        }
        define_result(snap, &cf, &mut d)?;
        let (args, result) = snap.bound_signature(&d)?;
        self.check_definition_kind(&d, want)?;
        // ROWS (PostgreSQL's compute_function_attributes, then CreateFunction): positive, and only
        // on a set-returning definition (22023).
        if let Some(r) = cf.rows {
            if r < 1 {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    "ROWS must be positive",
                ));
            }
            if !d.set {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    "ROWS is not applicable when function does not return a set",
                ));
            }
        }
        // The signature's uniqueness, or OR REPLACE's rules, before the kernel, as PostgreSQL's
        // ProcedureCreate runs before the language's validator.
        if let Some(old) = snap.function_def(&d.key()) {
            if !cf.or_replace {
                return Err(EngineError::new(
                    SqlState::DuplicateFunction,
                    format!(
                        "function {} already exists with same argument types",
                        old.display()
                    ),
                ));
            }
            check_replaceable(old, &d)?;
        }
        // A polymorphic result needs a polymorphic argument (42P13), checked before the kernel as
        // PostgreSQL's ProcedureCreate does.
        if result.pseudo.is_some() {
            let slots: Vec<GenSlot> = args.iter().map(FuncBoundType::slot).collect();
            parse_host_result(
                &base.hosts,
                &d.name,
                &DeclaredType::Named(result.text.clone()),
                &slots,
            )?;
        }
        check_func_params(&d)?;
        let k = lookup_kernel(&base, &cf.kernel);
        if matches!(k, FuncKernel::Missing) {
            if kernel_component(&cf.kernel).is_empty()
                && let Some(ek) = crate::engine_kernel::engine_kernel_named(&cf.kernel)
                && !ek.host
            {
                return Err(crate::engine_kernel::not_offered(
                    ek,
                    &format!("function {}", d.name),
                ));
            }
            let msg = if kernel_component(&cf.kernel).is_empty() {
                format!("there is no built-in function named \"{}\"", cf.kernel)
            } else {
                format!("there is no kernel named \"{}\"", cf.kernel)
            };
            return Err(EngineError::new(SqlState::UndefinedFunction, msg));
        }
        d.kernel = cf.kernel.clone();
        d.version = k.version();
        k.check_contract(&d.name, &args, &result, d.window)?;
        check_restated_facts(&cf, &k)?;
        let d = Arc::new(d);
        let entry = func_entry_of(&base, &d, &args, &result, &k, None)?;
        // OR REPLACE keeps what an aggregate or cast needs of its function (opdef.rs).
        if let Some(old) = snap.function_def(&d.key()) {
            let deps = snap.definitions_using(old);
            let mut why = None;
            if !deps.aggs.is_empty() {
                why = agg_function_usable(&entry);
            }
            if why.is_none() && !deps.casts.is_empty() {
                why = cast_function_usable(&entry);
            }
            if let Some(why) = why {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    format!(
                        "cannot replace function {}: an aggregate or cast uses it, and {why}",
                        old.display()
                    ),
                ));
            }
        }
        for (i, p) in d.params.iter().enumerate() {
            if p.default.is_some() {
                self.check_func_default(&entry, i, &args[i])?;
            }
        }
        // A new call form can redirect a stored call to another overload
        // already used in the same expression (extensibility.md §8.0).
        if let Some(old) = snap.function_def(&d.key())
            && old.params.iter().zip(&d.params).any(|(a, b)| {
                a.name != b.name
                    || a.variadic != b.variadic
                    || a.default.as_ref().map(|d| &d.text) != b.default.as_ref().map(|d| &d.text)
            })
            && !self.stored_func_uses(old, false).is_empty()
        {
            return Err(EngineError::new(
                SqlState::DependentObjectsStillExist,
                format!(
                    "cannot change call forms of function {} because stored expressions depend on it",
                    old.display()
                ),
            ));
        }
        let d = Arc::unwrap_or_clone(d);
        self.working_mut().put_function(d);
        done()
    }

    /// Validate parameter `i`'s DEFAULT (D12 item 2): the structural rules of a column default (no
    /// column, subquery, aggregate or parameter), a polymorphic parameter takes none (0A000, as a
    /// preloaded function's), and the expression converts to the parameter's type by assignment
    /// (42804).
    fn check_func_default(&self, entry: &HostFunction, i: usize, t: &FuncBoundType) -> Result<()> {
        let fdef = entry.def.as_ref().expect("a definition's entry");
        let def = fdef.params[i]
            .default
            .as_ref()
            .expect("a parameter with a default");
        reject_default_structure(&def.expr, self.host_registry())?;
        if t.pseudo.is_some() {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!(
                    "function {}: a default for parameter {} of type {} is not supported (a call decides its type)",
                    fdef.name,
                    i + 1,
                    t.text
                ),
            ));
        }
        let s = Scope::empty(self);
        let (_, rt) = resolve(
            &s,
            &def.expr,
            None,
            &mut AggCtx::Forbidden,
            &mut ParamTypes::default(),
        )?;
        if let Some(st) = resolved_to_scalar(&t.rt)
            && !matches!(t.rt, ResolvedType::Host(_))
            && rt != ResolvedType::Null
            && !rt.assignable_to(st)
        {
            return Err(EngineError::new(
                SqlState::DatatypeMismatch,
                format!(
                    "argument of DEFAULT must be type {}, not type {}",
                    t.text,
                    rt.type_name()
                ),
            ));
        }
        resolve_func_default(&s, entry, i, def, &mut ParamTypes::default())?;
        Ok(())
    }

    /// Find the definition a DROP or ALTER names: by its argument types, or by name alone when it
    /// has one definition (42725 for several).
    fn resolve_func_ref(&self, r: &FuncRef) -> Result<Arc<FuncDef>> {
        let snap = self.read_snap();
        if let Some(args) = &r.args {
            let mut types = Vec::with_capacity(args.len());
            for a in args {
                types.push(
                    snap.func_type_spelling(&a.type_name, a.array)
                        .map_err(|e| e.with_position(a.type_pos.0))?,
                );
            }
            if let Some(d) = snap.function_def(&func_def_key(&r.name, &types)) {
                return Ok(Arc::clone(d));
            }
            if snap.aggregate_def(&func_def_key(&r.name, &types)).is_some() {
                return Err(aggregate_not_function(&r.name));
            }
            return Err(EngineError::new(
                SqlState::UndefinedFunction,
                format!("function {}({}) does not exist", r.name, types.join(", ")),
            ));
        }
        let defs = snap.functions_named(&r.name);
        match defs.len() {
            0 if snap.aggregate_named(&r.name) => Err(aggregate_not_function(&r.name)),
            0 => Err(EngineError::new(
                SqlState::UndefinedFunction,
                format!("could not find a function named \"{}\"", r.name),
            )),
            1 => Ok(Arc::clone(defs[0])),
            _ => Err(EngineError::new(
                SqlState::AmbiguousFunction,
                format!("function name \"{}\" is not unique", r.name),
            )
            .hinted("Specify the argument list to select the function unambiguously.")),
        }
    }

    /// Run DROP FUNCTION. A function some object uses is 2BP01 unless CASCADE, which drops the views
    /// and function definitions that use it; a CHECK, index, default or generated column using it
    /// is 0A000 under CASCADE, as DROP TYPE's (composite.md §7).
    pub(crate) fn execute_drop_function(&mut self, df: DropFunction) -> Result<Outcome> {
        let mut drop: Vec<Arc<FuncDef>> = Vec::new();
        for r in &df.funcs {
            match self.resolve_func_ref(r) {
                Ok(d) => {
                    if !drop.iter().any(|x| x.key() == d.key()) {
                        drop.push(d);
                    }
                }
                Err(e)
                    if df.if_exists
                        && matches!(
                            e.state(),
                            SqlState::UndefinedFunction | SqlState::UndefinedObject
                        ) => {}
                Err(e) => return Err(e),
            }
        }
        self.drop_functions(drop, df.cascade)?;
        done()
    }

    /// Stored scalar bindings identify the definition by its exact declared
    /// signature, including uses through operators, casts and omitted arguments.
    /// Column and domain defaults remain late-bound and depend on the name.
    fn stored_func_uses(&self, d: &FuncDef, include_defaults: bool) -> Vec<FuncUse> {
        let name = d.name.as_str();
        let uses = |deps: &[HostFuncDep]| deps.iter().any(|dep| dep_names_definition(dep, d));
        let mut out = Vec::new();
        let stored = |desc: String| FuncUse {
            desc,
            view: None,
            def: None,
            set: DefSet::default(),
        };
        for snap in [self.read_snap(), self.temp_read_snap()] {
            for t in snap.tables_sorted() {
                for c in &t.columns {
                    if include_defaults
                        && let Some(de) = &c.default_expr
                        && expr_calls_name(&de.expr_text, &de.expr, de.unparsed, name)
                    {
                        out.push(stored(format!(
                            "default value for column {} of table {}",
                            c.name,
                            quote_identifier(&t.name)
                        )));
                    }
                    if c.generated.as_ref().is_some_and(|ge| uses(&ge.host_deps)) {
                        out.push(stored(format!(
                            "column {} of table {}",
                            c.name,
                            quote_identifier(&t.name)
                        )));
                    }
                }
                for ck in &t.checks {
                    if uses(&ck.host_deps) {
                        out.push(stored(format!(
                            "constraint {} on table {}",
                            ck.name,
                            quote_identifier(&t.name)
                        )));
                    }
                }
                for ix in &t.indexes {
                    if uses(&ix.host_deps) {
                        out.push(stored(format!("index {}", quote_identifier(&ix.name))));
                    }
                }
            }
        }
        for dm in self.read_snap().domains_sorted() {
            if include_defaults
                && let Some(de) = &dm.default
                && expr_calls_name(&de.expr_text, &de.expr, de.unparsed, name)
            {
                out.push(stored(format!("type {}", dm.name)));
            }
            for ck in &dm.checks {
                if uses(&ck.host_deps) {
                    out.push(stored(format!(
                        "constraint {} on type {}",
                        ck.name, dm.name
                    )));
                }
            }
        }
        out
    }

    /// Collect stored uses, views, other definitions and parameter defaults.
    fn func_uses(&self, d: &FuncDef, dropping: &[Arc<FuncDef>]) -> Vec<FuncUse> {
        let name = d.name.as_str();
        let mut out = self.stored_func_uses(d, true);
        for (v, _) in self.session_views() {
            let hit = match &v.body {
                Some(body) => {
                    if !dropping.is_empty()
                        && let Ok((_, trace)) = self.trace_view_body(body)
                    {
                        trace.calls.contains(&format!("function {}", d.key()))
                    } else {
                        // Keep the conservative name check for RENAME and a body that cannot plan.
                        let mut req = PrivReq::default();
                        collect_query_privs(body, &mut req, &HashSet::new());
                        req.functions.iter().any(|f| f == name)
                    }
                }
                None => crate::parser::text_names_identifier(&v.definition, name),
            };
            if hit {
                out.push(FuncUse {
                    desc: format!(
                        "{} {}",
                        self.view_kind_word(&v.name),
                        quote_identifier(&v.name)
                    ),
                    view: Some(v.name.clone()),
                    def: None,
                    set: DefSet::default(),
                });
            }
        }
        // The operators, aggregates and casts this definition computes (by its exact signature).
        let deps = self.read_snap().definitions_using(d);
        for o in deps.ops {
            out.push(FuncUse {
                desc: format!("operator {}", o.display()),
                view: None,
                def: None,
                set: DefSet {
                    ops: vec![o],
                    ..DefSet::default()
                },
            });
        }
        for a in deps.aggs {
            out.push(FuncUse {
                desc: format!("function {}", a.display()),
                view: None,
                def: None,
                set: DefSet {
                    aggs: vec![a],
                    ..DefSet::default()
                },
            });
        }
        for c in deps.casts {
            out.push(FuncUse {
                desc: c.display(),
                view: None,
                def: None,
                set: DefSet {
                    casts: vec![c],
                    ..DefSet::default()
                },
            });
        }
        let key = d.key();
        for o in self.read_snap().functions_sorted() {
            if o.key() == key || dropping.iter().any(|x| x.key() == o.key()) {
                continue;
            }
            let calls = o.params.iter().any(|p| {
                p.default
                    .as_ref()
                    .is_some_and(|df| expr_calls_name(&df.text, &df.expr, false, name))
            });
            if calls {
                out.push(FuncUse {
                    desc: format!("function {}", o.display()),
                    view: None,
                    def: Some(Arc::clone(o)),
                    set: DefSet::default(),
                });
            }
        }
        out
    }

    /// Drop definitions, with their users under CASCADE.
    pub(crate) fn drop_functions(
        &mut self,
        mut drop: Vec<Arc<FuncDef>>,
        cascade: bool,
    ) -> Result<()> {
        let mut views: Vec<String> = Vec::new();
        let mut defs = DefSet::default();
        let mut seen: HashSet<String> = HashSet::new();
        let mut i = 0;
        while i < drop.len() {
            let d = Arc::clone(&drop[i]);
            i += 1;
            if !seen.insert(d.key()) {
                continue;
            }
            let uses = self.func_uses(&d, &drop);
            if uses.is_empty() {
                continue;
            }
            if !cascade {
                let mut lines: Vec<String> = uses
                    .iter()
                    .map(|u| format!("{} depends on function {}", u.desc, d.display()))
                    .collect();
                lines.sort();
                return Err(EngineError::new(
                    SqlState::DependentObjectsStillExist,
                    format!(
                        "cannot drop function {} because other objects depend on it",
                        d.display()
                    ),
                )
                .with_detail(Some(lines.join("\n")))
                .hinted(error_hint::DROP_CASCADE));
            }
            for u in uses {
                if let Some(v) = u.view {
                    views.push(v);
                } else if let Some(od) = u.def {
                    drop.push(od);
                } else if !u.set.is_empty() {
                    defs.extend(u.set);
                } else {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!(
                            "DROP FUNCTION ... CASCADE of a function a stored expression uses is not supported: {}",
                            u.desc
                        ),
                    ));
                }
            }
        }
        if !defs.is_empty() {
            // The operators, aggregates and casts go first, with their own users (CASCADE).
            self.drop_definitions(defs, true)?;
        }
        if !views.is_empty() {
            let closure = self.view_drop_closure_any(views);
            for v in closure {
                self.remove_view_scoped(&v);
            }
        }
        let mut removed: HashSet<String> = HashSet::new();
        for d in &drop {
            if removed.insert(d.key()) {
                self.working_mut().remove_function(&d.key());
            }
        }
        Ok(())
    }

    /// Handle the function definitions naming a type a DROP TYPE or DROP DOMAIN drops: 2BP01 under
    /// RESTRICT, dropped with their users under CASCADE (D12 item 3).
    pub(crate) fn drop_type_functions(&mut self, type_name: &str, cascade: bool) -> Result<()> {
        let defs: Vec<Arc<FuncDef>> = self
            .read_snap()
            .functions_naming_type(type_name)
            .into_iter()
            .cloned()
            .collect();
        let set = self.read_snap().definitions_naming_type(type_name);
        if defs.is_empty() && set.is_empty() {
            return Ok(());
        }
        if !cascade {
            let mut lines: Vec<String> = defs
                .iter()
                .map(|d| format!("function {} depends on type {type_name}", d.display()))
                .collect();
            lines.extend(set.dependency_lines(type_name));
            return Err(EngineError::new(
                SqlState::DependentObjectsStillExist,
                format!("cannot drop type {type_name} because other objects depend on it"),
            )
            .with_detail(Some(lines.join("\n")))
            .hinted(error_hint::DROP_CASCADE));
        }
        // The operators, aggregates and casts naming the type (D12b), then the functions with what
        // uses them.
        self.drop_definitions(set, true)?;
        if defs.is_empty() {
            return Ok(());
        }
        self.drop_functions(defs, true)
    }

    /// Handle the definitions naming the row type of a table DROP TABLE drops: 2BP01 under
    /// RESTRICT, dropped with their users under CASCADE (PostgreSQL: "function f(t) depends on type
    /// t").
    pub(crate) fn drop_table_functions(&mut self, tables: &[String], cascade: bool) -> Result<()> {
        let mut defs: Vec<Arc<FuncDef>> = Vec::new();
        let mut lines: Vec<String> = Vec::new();
        let mut first = String::new();
        let mut seen: HashSet<String> = HashSet::new();
        let mut set = DefSet::default();
        for name in tables {
            let ts = self.read_snap().table_row_type_definitions(name);
            if !ts.is_empty() && first.is_empty() {
                first = name.clone();
            }
            lines.extend(ts.dependency_lines(name));
            set.extend(ts);
            for d in self.read_snap().table_row_type_functions(name) {
                if !seen.insert(d.key()) {
                    continue;
                }
                if first.is_empty() {
                    first = name.clone();
                }
                lines.push(format!("function {} depends on type {name}", d.display()));
                defs.push(Arc::clone(d));
            }
        }
        if defs.is_empty() && set.is_empty() {
            return Ok(());
        }
        if !cascade {
            return Err(EngineError::new(
                SqlState::DependentObjectsStillExist,
                format!("cannot drop table {first} because other objects depend on it"),
            )
            .with_detail(Some(lines.join("\n")))
            .hinted(error_hint::DROP_CASCADE));
        }
        self.drop_definitions(set, true)?;
        if defs.is_empty() {
            return Ok(());
        }
        self.drop_functions(defs, true)
    }

    /// Refuse (2BP01) an ALTER TABLE that leaves table `name`'s row type no longer meeting the
    /// contract of a definition's kernel naming it — a composite shape whose fields the table's
    /// columns no longer are (D12 item 3: an ALTER that breaks a declared shape). A definition
    /// whose kernel takes the row type through a polymorphic slot, or whose kernel the environment
    /// lacks, does not constrain the table.
    pub(crate) fn check_table_shape_use(&self, name: &str) -> Result<()> {
        let snap = self.read_snap();
        let base = self.session.env.functions();
        for d in snap.table_row_type_functions(name) {
            let k = lookup_kernel(base, &d.kernel);
            if !matches!(k, FuncKernel::Host(_)) {
                continue;
            }
            let ok = match snap.bound_signature(d) {
                Ok((args, result)) => k
                    .check_contract(&d.kernel, &args, &result, d.window)
                    .is_ok(),
                Err(_) => false,
            };
            if !ok {
                return Err(EngineError::new(
                    SqlState::DependentObjectsStillExist,
                    format!(
                        "cannot alter table {name} because function {} depends on its row type",
                        d.display()
                    ),
                )
                .with_detail(Some(format!(
                    "Kernel {} declares the fields of the composite it takes.",
                    d.kernel
                ))));
            }
        }
        Ok(())
    }

    /// Refuse (2BP01) a change to enum `type_name`'s labels while a definition's kernel declares
    /// the enum's labels as its shape (D12 item 3: an ALTER that breaks a declared shape).
    pub(crate) fn check_enum_shape_use(&self, type_name: &str) -> Result<()> {
        let base = self.session.env.functions();
        for d in self.read_snap().functions_naming_type(type_name) {
            let FuncKernel::Host(h) = lookup_kernel(base, &d.kernel) else {
                continue;
            };
            let mut shaped = h.result.kind == KernelSlotKind::Enum
                && d.result.strip_suffix("[]").unwrap_or(&d.result) == type_name;
            for (i, p) in d.params.iter().enumerate() {
                if i < h.args.len() && h.args[i].kind == KernelSlotKind::Enum && p.ty == type_name {
                    shaped = true;
                }
            }
            if shaped {
                return Err(EngineError::new(
                    SqlState::DependentObjectsStillExist,
                    format!(
                        "cannot alter type {type_name} because function {} depends on its labels",
                        d.display()
                    ),
                )
                .with_detail(Some(format!(
                    "Kernel {} declares the labels of the enum it takes.",
                    d.kernel
                ))));
            }
        }
        Ok(())
    }

    /// Run ALTER FUNCTION … RENAME TO. A use of a function names it, so renaming one a stored
    /// expression, view or other definition uses is 0A000, as renaming a domain such a use names is
    /// (domain.md §5).
    pub(crate) fn execute_alter_function(&mut self, af: AlterFunction) -> Result<Outcome> {
        let d = self.resolve_func_ref(&af.func)?;
        check_reserved_name("function", &af.new_name)?;
        let want = d.kind();
        check_builtin_kind(
            self.session.env.functions().reserved_tier(),
            &af.new_name,
            want,
        )?;
        if self.read_snap().aggregate_named(&af.new_name)
            || self.session.env.functions().is_aggregate(&af.new_name)
        {
            return Err(EngineError::new(
                SqlState::DuplicateFunction,
                format!("function {}: an aggregate has this name", af.new_name),
            ));
        }
        let mut nd = (*d).clone();
        nd.name = af.new_name.clone();
        if self.read_snap().function_def(&nd.key()).is_some() {
            return Err(EngineError::new(
                SqlState::DuplicateFunction,
                format!("function {} already exists", nd.display()),
            ));
        }
        self.check_definition_kind(&nd, want)?;
        let uses = self.func_uses(&d, &[]);
        if let Some(u) = uses.first() {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!(
                    "renaming function {} is not supported while {} uses it",
                    d.display(),
                    u.desc
                ),
            ));
        }
        let w = self.working_mut();
        w.remove_function(&d.key());
        w.put_function(nd);
        done()
    }
}
