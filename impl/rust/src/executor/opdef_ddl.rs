//! CREATE / DROP OPERATOR, AGGREGATE and CAST (builtin-registration.md D12 item 7, step D12b). The
//! checks follow PostgreSQL's DefineOperator, DefineAggregate and CreateCast where they have them,
//! and `register_operator`, `register_aggregate` and `register_cast` (the preloaded tier's) where
//! jed is stricter. A definition needs allow_ddl only: the functions it names already passed the
//! kernel gate at CREATE FUNCTION, or are the environment's own preloaded functions. Mirrors
//! impl/go/opdef_ddl.go.

use super::*;
use crate::ast::{
    CreateAggregate, CreateCast, CreateOperator, DropAggregate, DropCast, DropOperator,
};
use crate::host_type::Selectivity;
use crate::parser::quote_identifier;
use std::collections::HashMap;
use std::sync::Arc;

/// The selectivity class RESTRICT names.
fn selectivity_named(name: &str) -> Option<Selectivity> {
    match name.to_ascii_lowercase().as_str() {
        "opaque" => Some(Selectivity::Opaque),
        "match" => Some(Selectivity::Match),
        "matching" => Some(Selectivity::Matching),
        _ => None,
    }
}

/// A partner's link in a view, or the one its definition declares when that names an operator not
/// created yet (PostgreSQL's shell).
fn effective_link(
    linked: &Option<String>,
    d: &Option<Arc<OperDef>>,
    commutator: bool,
) -> Option<String> {
    if linked.is_some() {
        return linked.clone();
    }
    let d = d.as_ref()?;
    let s = if commutator {
        &d.commutator
    } else {
        &d.negator
    };
    if s.is_empty() { None } else { Some(s.clone()) }
}

/// Whether the 42704 of a type that does not exist.
fn is_missing_type(e: &EngineError) -> bool {
    e.state() == SqlState::UndefinedObject
}

/// A set of operator, aggregate and cast definitions dropped together.
#[derive(Default, Clone)]
pub(crate) struct DefSet {
    pub(crate) ops: Vec<Arc<OperDef>>,
    pub(crate) aggs: Vec<Arc<AggDef>>,
    pub(crate) casts: Vec<Arc<CastDef>>,
}

fn push_unique<T: PartialEq>(out: &mut Vec<Arc<T>>, d: Arc<T>) {
    if !out.iter().any(|x| **x == *d) {
        out.push(d);
    }
}

impl DefSet {
    pub(crate) fn is_empty(&self) -> bool {
        self.ops.is_empty() && self.aggs.is_empty() && self.casts.is_empty()
    }

    /// Add `o`'s definitions, keeping first occurrences.
    pub(crate) fn extend(&mut self, o: DefSet) {
        for d in o.ops {
            push_unique(&mut self.ops, d);
        }
        for d in o.aggs {
            push_unique(&mut self.aggs, d);
        }
        for d in o.casts {
            push_unique(&mut self.casts, d);
        }
    }

    /// The set's "… depends on type T" detail lines (PostgreSQL's).
    pub(crate) fn dependency_lines(&self, type_name: &str) -> Vec<String> {
        let mut out = Vec::new();
        for d in &self.ops {
            out.push(format!(
                "operator {} depends on type {type_name}",
                d.display()
            ));
        }
        for d in &self.aggs {
            out.push(format!(
                "function {} depends on type {type_name}",
                d.display()
            ));
        }
        for d in &self.casts {
            out.push(format!("{} depends on type {type_name}", d.display()));
        }
        out
    }

    /// The set's first object as a dependency message names it.
    pub(crate) fn first_desc(&self) -> String {
        if let Some(d) = self.ops.first() {
            return format!("operator {}", d.display());
        }
        if let Some(d) = self.aggs.first() {
            return format!("function {}", d.display());
        }
        if let Some(d) = self.casts.first() {
            return d.display();
        }
        String::new()
    }

    fn remove(&self, w: &mut Snapshot) {
        for d in &self.ops {
            w.remove_operator(&d.key());
        }
        for d in &self.aggs {
            w.remove_aggregate(&d.key());
        }
        for d in &self.casts {
            w.remove_cast(&d.key());
        }
    }

    fn restore(&self, w: &mut Snapshot) {
        for d in &self.ops {
            w.put_operator((**d).clone());
        }
        for d in &self.aggs {
            w.put_aggregate((**d).clone());
        }
        for d in &self.casts {
            w.put_cast((**d).clone());
        }
    }
}

impl Snapshot {
    /// The operators, aggregates and casts whose own signature names type `name` (or an array of
    /// it): an operand, argument, state, source or target type (D12b).
    pub(crate) fn definitions_naming_type(&self, name: &str) -> DefSet {
        let names = |ts: &[&str]| ts.iter().any(|t| cut_array_suffix(t).0 == name);
        let mut set = DefSet::default();
        for d in self.operators_sorted() {
            if names(&[&d.left, &d.right]) {
                set.ops.push(Arc::clone(d));
            }
        }
        for d in self.aggregates_sorted() {
            let mut ts: Vec<&str> = vec![&d.stype];
            ts.extend(d.args.iter().map(String::as_str));
            if names(&ts) || (!d.mstype.is_empty() && names(&[&d.mstype])) {
                set.aggs.push(Arc::clone(d));
            }
        }
        for d in self.casts_sorted() {
            if names(&[&d.source, &d.target]) {
                set.casts.push(Arc::clone(d));
            }
        }
        set
    }

    /// [`definitions_naming_type`](Self::definitions_naming_type) for table `name`'s row type, when
    /// no type or domain of the name shadows the table (`table_row_type_functions`).
    pub(crate) fn table_row_type_definitions(&self, name: &str) -> DefSet {
        if self.table(name).is_none()
            || self.domain(name).is_some()
            || self.user_type(name).is_some()
        {
            return DefSet::default();
        }
        self.definitions_naming_type(name)
    }

    /// The operators, aggregates and casts whose function is definition `f` (by name and the
    /// signature each implies).
    pub(crate) fn definitions_using(&self, f: &FuncDef) -> DefSet {
        let types: Vec<String> = f.params.iter().map(|p| p.ty.clone()).collect();
        let names = |name: &str, want: &[String]| name == f.name && want == types.as_slice();
        let mut out = DefSet::default();
        for d in self.operators_sorted() {
            if names(&d.function, &d.arg_types()) {
                out.ops.push(Arc::clone(d));
            }
        }
        for d in self.aggregates_sorted() {
            // The signatures the aggregate binds its functions with: an ordered-set step takes only
            // the aggregated arguments; the final takes the direct ones, or every one with
            // FINALFUNC_EXTRA.
            let mut step = vec![d.stype.clone()];
            step.extend(d.args[d.num_direct..].iter().cloned());
            let mut fin = vec![d.stype.clone()];
            if d.final_extra {
                fin.extend(d.args.iter().cloned());
            } else if d.ordered_set {
                fin.extend(d.args[..d.num_direct].iter().cloned());
            }
            let mut mstep = vec![d.mstype.clone()];
            mstep.extend(d.args.iter().cloned());
            if names(&d.sfunc, &step)
                || (!d.finalfunc.is_empty() && names(&d.finalfunc, &fin))
                || (!d.msfunc.is_empty()
                    && (names(&d.msfunc, &mstep)
                        || names(&d.minvfunc, &mstep)
                        || (!d.mfinalfunc.is_empty()
                            && names(&d.mfinalfunc, std::slice::from_ref(&d.mstype)))))
                || (!d.combinefunc.is_empty()
                    && names(&d.combinefunc, &[d.stype.clone(), d.stype.clone()]))
            {
                out.aggs.push(Arc::clone(d));
            }
        }
        for d in self.casts_sorted() {
            if names(&d.function, std::slice::from_ref(&d.source)) {
                out.casts.push(Arc::clone(d));
            }
        }
        out
    }
}

/// A persisted use of a definition: a stored expression (desc only), a view (dropped by CASCADE),
/// or a function definition whose DEFAULT uses it (dropped by CASCADE). `print` is how the use
/// resolves: its resolved expressions, or its body's verbose plan, as EXPLAIN renders them, or the
/// error it fails with.
struct DefUse {
    desc: String,
    view: Option<String>,
    def: Option<Arc<FuncDef>>,
    print: String,
}

/// A resolution's outcome for [`Engine::use_resolutions`]: the rendered expressions, or the
/// error's SQLSTATE.
fn fingerprint<'a>(r: std::result::Result<Vec<Option<&'a RExpr>>, &EngineError>) -> String {
    match r {
        Err(e) => format!("!{}", e.code()),
        Ok(exprs) => {
            let mut b = String::new();
            for e in exprs.into_iter().flatten() {
                b.push_str(&render_rexpr(e));
                b.push('\0');
            }
            b
        }
    }
}

/// A plan row's value as the fingerprint spells it.
fn plan_cell(v: &Value) -> String {
    match v {
        Value::Text(s) => s.clone(),
        Value::Int(n) => n.to_string(),
        Value::Null => "NULL".to_string(),
        other => format!("{other:?}"),
    }
}

/// Whether a built-in operator of symbol `sym` accepts operands of types `l` and `r` (CREATE
/// OPERATOR's 42723): the built-in resolution's answer over signature types; an array's `||`
/// (array concatenation); nothing else over a database type, an array or a range.
fn builtin_operator_accepts_def(sym: &str, l: &DefType, r: &DefType) -> bool {
    if let (Some(ls), Some(rs)) = (l.sig(), r.sig()) {
        return builtin_operator_accepts(None, sym, &GenSlot::exact(ls), &GenSlot::exact(rs));
    }
    sym == "||"
        && (matches!(l.rt(), ResolvedType::Array(_)) || matches!(r.rt(), ResolvedType::Array(_)))
}

/// Whether a type is made only of built-in types (a built-in scalar, or an array or range of one):
/// jed owns it, so no database registers a cast between two of them (D1, 42501).
pub(crate) fn builtin_cast_type(t: &DefType) -> bool {
    if let Some(sig) = t.sig() {
        return crate::cast_registry::is_builtin_cast_sig(&sig);
    }
    if t.b.domain.is_some() || t.b.table.is_some() {
        return false;
    }
    let mut rt = t.rt();
    while let ResolvedType::Array(e) = rt {
        rt = e;
    }
    if matches!(rt, ResolvedType::Range(_)) {
        return true;
    }
    sig_of_resolved(rt).is_some_and(|s| crate::cast_registry::is_builtin_cast_sig(&s))
}

impl Engine {
    /// Run an operator, aggregate or cast definition statement.
    pub(crate) fn execute_definition_stmt(&mut self, stmt: Statement) -> Result<Outcome> {
        match stmt {
            Statement::CreateOperator(co) => self.execute_create_operator(co)?,
            Statement::DropOperator(d) => self.execute_drop_operator(d)?,
            Statement::CreateAggregate(ca) => self.execute_create_aggregate(ca)?,
            Statement::DropAggregate(d) => self.execute_drop_aggregate(d)?,
            Statement::CreateCast(cc) => self.execute_create_cast(cc)?,
            Statement::DropCast(d) => self.execute_drop_cast(d)?,
            _ => unreachable!("a definition statement"),
        }
        Ok(Outcome::Statement {
            cost: 0,
            rows_affected: None,
        })
    }

    // ---- CREATE OPERATOR ------------------------------------------------------------------------

    fn execute_create_operator(&mut self, co: CreateOperator) -> Result<()> {
        let invalid = |msg: String| EngineError::new(SqlState::InvalidFunctionDefinition, msg);
        let sym = co.name.clone();
        if !crate::lexer::is_operator_symbol(&sym) {
            return Err(EngineError::new(
                SqlState::SyntaxError,
                format!("\"{sym}\" is not an operator"),
            ));
        }
        if co.left.is_some() && !crate::host_type::overloadable_symbol(&sym) {
            // Binary comparison and pattern operators are closed (D8); their prefix forms are not
            // those operators (builtin-registration.md §3.4 item 2).
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!("operator {sym} cannot be overloaded"),
            ));
        }
        if !co.has_function {
            return Err(invalid("operator function must be specified".into()));
        }
        let Some(right_decl) = &co.right else {
            if co.left.is_some() {
                return Err(
                    invalid("operator right argument type must be specified".into())
                        .with_detail(Some("Postfix operators are not supported.".into())),
                );
            }
            return Err(invalid("operator argument types must be specified".into()));
        };
        let prefix = co.left.is_none();
        if prefix && !crate::host_type::prefix_symbol(&sym) {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!(
                    "a prefix operator {sym} is not supported: the grammar parses no prefix form of {sym}"
                ),
            ));
        }
        let snap = self.read_snap();
        let mut d = OperDef {
            name: sym.clone(),
            left: String::new(),
            right: String::new(),
            function: co.function.clone(),
            commutator: co.commutator.clone(),
            negator: co.negator.clone(),
            restrict: Selectivity::Opaque,
        };
        let lt = match &co.left {
            Some(l) => {
                let t = snap.declared_def_type("an operator", l)?;
                d.left = t.sp.clone();
                Some(t)
            }
            None => None,
        };
        let rt = snap.declared_def_type("an operator", right_decl)?;
        d.right = rt.sp.clone();
        let mut args = Vec::new();
        if let Some(l) = &lt {
            args.push(l.clone());
        }
        args.push(rt.clone());
        let reg = self.host_registry();
        let Some(func) = snap.def_function(reg, &co.function, &args) else {
            return Err(EngineError::new(
                SqlState::UndefinedFunction,
                format!(
                    "function {}({}) does not exist",
                    co.function,
                    def_types_display(&args)
                ),
            ));
        };
        let ops = &reg.hosts.operators;
        if snap.operator_def(&d.key()).is_some()
            || operator_index(ops, &sym, lt.as_ref(), &rt, prefix).is_some()
            || (!prefix && builtin_operator_accepts_def(&sym, lt.as_ref().unwrap(), &rt))
            || (prefix && crate::host_type::builtin_prefix_accepts(&sym, rt.rt()))
        {
            return Err(EngineError::new(
                SqlState::DuplicateFunction,
                format!("operator {sym} already exists"),
            ));
        }
        let boolean = snap.function_result(reg, reg.function(func)) == ResolvedType::Bool;
        if co.has_restrict {
            let Some(sel) = selectivity_named(&co.restrict) else {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    format!(
                        "operator {sym}: unknown selectivity class \"{}\" (RESTRICT takes match, matching or opaque)",
                        co.restrict
                    ),
                ));
            };
            if !boolean {
                return Err(invalid(
                    "only boolean operators can have restriction selectivity".into(),
                ));
            }
            d.restrict = sel;
        }
        if !d.negator.is_empty() && !boolean {
            return Err(invalid("only boolean operators can have negators".into()));
        }
        if !d.commutator.is_empty() && prefix {
            return Err(invalid("only binary operators can have commutators".into()));
        }
        if d.negator == sym {
            return Err(invalid("operator cannot be its own negator".into()));
        }
        // The partners: one that exists must not be linked to another operator (PostgreSQL's
        // OperatorUpd), and a negator must return boolean.
        if !d.commutator.is_empty() {
            let l = lt.as_ref().expect("a binary operator");
            if !(d.commutator == sym && l.same(&rt))
                && let Some(j) = operator_index(ops, &d.commutator, Some(&rt), l, false)
                && let Some(c) = effective_link(&ops[j].commutator, &ops[j].def, true)
                && c != sym
            {
                return Err(invalid(format!(
                    "commutator operator {} is already the commutator of operator {c}",
                    d.commutator
                )));
            }
        }
        if !d.negator.is_empty()
            && let Some(j) = operator_index(ops, &d.negator, lt.as_ref(), &rt, prefix)
        {
            if snap.function_result(reg, reg.function(ops[j].func)) != ResolvedType::Bool {
                return Err(invalid("only boolean operators can have negators".into()));
            }
            if let Some(n) = effective_link(&ops[j].negator, &ops[j].def, false)
                && n != sym
            {
                return Err(invalid(format!(
                    "negator operator {} is already the negator of operator {n}",
                    d.negator
                )));
            }
        }
        // A database operator that declared this one as its partner before it existed
        // (PostgreSQL's shell): the link fills in.
        for o in snap.operators_sorted() {
            if !prefix
                && !o.prefix()
                && o.commutator == sym
                && o.left == d.right
                && o.right == d.left
                && o.key() != d.key()
            {
                if d.commutator.is_empty() {
                    d.commutator = o.name.clone();
                } else if d.commutator != o.name {
                    return Err(invalid(format!(
                        "operator {sym} is already the commutator of operator {}",
                        o.name
                    )));
                }
            }
            if o.negator == sym && o.left == d.left && o.right == d.right {
                if d.negator.is_empty() {
                    d.negator = o.name.clone();
                } else if d.negator != o.name {
                    return Err(invalid(format!(
                        "operator {sym} is already the negator of operator {}",
                        o.name
                    )));
                }
            }
        }
        let (dkey, dcom, dneg, dleft, dright) = (
            d.key(),
            d.commutator.clone(),
            d.negator.clone(),
            d.left.clone(),
            d.right.clone(),
        );
        let w = self.working_mut();
        w.put_operator(d);
        // The later of a pair links both: a database partner records this operator as its own.
        if !dcom.is_empty() {
            let pk = oper_def_key(&dcom, &dright, &dleft);
            if pk != dkey
                && let Some(p) = w.operator_def(&pk)
                && p.commutator.is_empty()
            {
                let mut np = (**p).clone();
                np.commutator = sym.clone();
                w.put_operator(np);
            }
        }
        if !dneg.is_empty()
            && let Some(p) = w.operator_def(&oper_def_key(&dneg, &dleft, &dright))
            && p.negator.is_empty()
        {
            let mut np = (**p).clone();
            np.negator = sym.clone();
            w.put_operator(np);
        }
        Ok(())
    }

    // ---- DROP OPERATOR --------------------------------------------------------------------------

    fn execute_drop_operator(&mut self, dop: DropOperator) -> Result<()> {
        let mut set = DefSet::default();
        {
            let snap = self.read_snap();
            let base = self.session.env.functions();
            for r in &dop.ops {
                let mut left = String::new();
                let mut lt = None;
                if let Some(l) = &r.left {
                    match snap.func_type_spelling(&l.type_name, l.array) {
                        Ok(s) => left = s,
                        Err(e) if dop.if_exists && is_missing_type(&e) => continue,
                        Err(e) => return Err(e),
                    }
                    lt = snap.def_type_of(&left);
                }
                let right = match snap.func_type_spelling(&r.right.type_name, r.right.array) {
                    Ok(s) => s,
                    Err(e) if dop.if_exists && is_missing_type(&e) => continue,
                    Err(e) => return Err(e),
                };
                let rt = snap.def_type_of(&right);
                let Some(d) = snap.operator_def(&oper_def_key(&r.name, &left, &right)) else {
                    let prefix = r.left.is_none();
                    let system = match &rt {
                        Some(rt) => {
                            operator_index(&base.hosts.operators, &r.name, lt.as_ref(), rt, prefix)
                                .is_some()
                                || (!prefix
                                    && crate::host_type::overloadable_symbol(&r.name)
                                    && lt.as_ref().is_some_and(|l| {
                                        builtin_operator_accepts_def(&r.name, l, rt)
                                    }))
                        }
                        None => false,
                    };
                    if system {
                        return Err(EngineError::new(
                            SqlState::DependentObjectsStillExist,
                            format!(
                                "cannot drop operator {} because it is required by the database system",
                                r.name
                            ),
                        ));
                    }
                    if dop.if_exists {
                        continue;
                    }
                    if prefix {
                        return Err(EngineError::new(
                            SqlState::UndefinedFunction,
                            format!("operator does not exist: {} {right}", r.name),
                        ));
                    }
                    return Err(EngineError::new(
                        SqlState::UndefinedFunction,
                        format!("operator does not exist: {left} {} {right}", r.name),
                    ));
                };
                push_unique(&mut set.ops, Arc::clone(d));
            }
        }
        self.drop_definitions(set, dop.cascade)
    }

    // ---- CREATE AGGREGATE -----------------------------------------------------------------------

    fn execute_create_aggregate(&mut self, ca: CreateAggregate) -> Result<()> {
        check_reserved_name("function", &ca.name)?;
        // One kind per name (D10): a built-in or preloaded name of another kind, a function, or an
        // aggregate of the other kind (an ordered-set one beside a plain one, or the reverse —
        // PostgreSQL lets both overload a name).
        let kind = if ca.ordered_set {
            FuncKind::OrderedSet
        } else {
            FuncKind::Aggregate
        };
        if let Some(k) = self.session.env.functions().reserved_tier().kind(&ca.name)
            && k != kind
        {
            return Err(EngineError::new(
                SqlState::DuplicateFunction,
                format!(
                    "aggregate {}: a built-in {} has this name",
                    ca.name,
                    k.describe()
                ),
            ));
        }
        let reg = self.host_registry();
        if !reg.functions_named(&ca.name).is_empty() {
            return Err(EngineError::new(
                SqlState::DuplicateFunction,
                format!("aggregate {}: a function has this name", ca.name),
            ));
        }
        let other_kind = |k: FuncKind| {
            EngineError::new(
                SqlState::DuplicateFunction,
                format!("aggregate {}: an {} has this name", ca.name, k.describe()),
            )
        };
        if let Some(a) = reg
            .aggregates
            .iter()
            .find(|a| a.name == ca.name && a.kind() != kind)
        {
            return Err(other_kind(a.kind()));
        }
        if let Some(a) = self
            .read_snap()
            .aggregates_sorted()
            .into_iter()
            .find(|a| a.name == ca.name && a.ordered_set != ca.ordered_set)
        {
            return Err(other_kind(a.kind()));
        }
        if ca.kernel.is_some() {
            return self.execute_create_kernel_aggregate(ca);
        }
        let invalid = |msg: &str| EngineError::new(SqlState::InvalidFunctionDefinition, msg);
        if ca.hypothetical && !ca.ordered_set {
            return Err(invalid("only ordered-set aggregates can be hypothetical"));
        }
        if ca.ordered_set
            && (ca.mstype.is_some()
                || !ca.msfunc.is_empty()
                || !ca.minvfunc.is_empty()
                || !ca.mfinalfunc.is_empty()
                || ca.minitcond.is_some())
        {
            // PostgreSQL records and never uses one (an ordered-set aggregate is never a window
            // function).
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                "an ordered-set aggregate's moving-aggregate implementation is not supported",
            ));
        }
        let Some(stype) = &ca.stype else {
            return Err(invalid("aggregate stype must be specified"));
        };
        if ca.sfunc.is_empty() {
            return Err(invalid("aggregate sfunc must be specified"));
        }
        // The moving-aggregate attributes come together, by PostgreSQL's DefineAggregate checks.
        if ca.mstype.is_some() {
            if ca.msfunc.is_empty() {
                return Err(invalid(
                    "aggregate msfunc must be specified when mstype is specified",
                ));
            }
            if ca.minvfunc.is_empty() {
                return Err(invalid(
                    "aggregate minvfunc must be specified when mstype is specified",
                ));
            }
        } else {
            for (attr, set) in [
                ("msfunc", !ca.msfunc.is_empty()),
                ("minvfunc", !ca.minvfunc.is_empty()),
                ("mfinalfunc", !ca.mfinalfunc.is_empty()),
                ("minitcond", ca.minitcond.is_some()),
            ] {
                if set {
                    return Err(invalid(&format!(
                        "aggregate {attr} must not be specified without mstype"
                    )));
                }
            }
        }
        if ca.args.is_empty() && !ca.star {
            // PostgreSQL's grammar takes name() only as DROP's spelling; CREATE writes name(*).
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "syntax error at or near \")\"",
            ));
        }
        let snap = self.read_snap();
        let mut d = AggDef {
            name: ca.name.clone(),
            args: Vec::new(),
            sfunc: ca.sfunc.clone(),
            stype: String::new(),
            finalfunc: ca.finalfunc.clone(),
            initcond: ca.initcond.clone(),
            msfunc: ca.msfunc.clone(),
            minvfunc: ca.minvfunc.clone(),
            mstype: String::new(),
            mfinalfunc: ca.mfinalfunc.clone(),
            minitcond: ca.minitcond.clone(),
            combinefunc: ca.combinefunc.clone(),
            ordered_set: ca.ordered_set,
            num_direct: ca.num_direct,
            hypothetical: ca.hypothetical,
            final_extra: ca.final_extra,
            kernel: String::new(),
        };
        let mut args = Vec::with_capacity(ca.args.len());
        for a in &ca.args {
            let t = snap.declared_agg_type(a)?;
            d.args.push(t.sp.clone());
            args.push(t);
        }
        let nd = d.num_direct;
        if ca.hypothetical {
            // The hypothetical row: the last direct arguments, one per aggregated argument, of its
            // types (PostgreSQL's AggregateCreate).
            let nagg = args.len() - nd;
            let matches =
                nd >= nagg && (0..nagg).all(|i| same_def_type(&args[nd - nagg + i], &args[nd + i]));
            if !matches {
                return Err(invalid(
                    "a hypothetical-set aggregate must have direct arguments matching its aggregated arguments",
                ));
            }
        }
        let state = snap.declared_agg_type(stype)?;
        d.stype = state.sp.clone();
        // A polymorphic state or result needs an argument that determines it (PostgreSQL's
        // check_valid_polymorphic_signature, 42P13).
        let poly = any_poly(&args);
        let slots = def_slots(&args);
        let poly_rule = |t: &DefType, what: &str| -> Result<()> {
            if !t.poly() {
                return Ok(());
            }
            match crate::executor::parse_host_result(
                &reg.hosts,
                &ca.name,
                &crate::host_type::DeclaredType::Named(t.sp.clone()),
                &slots,
            ) {
                Ok(_) => Ok(()),
                Err(e) if e.state() == SqlState::InvalidFunctionDefinition => {
                    Err(invalid(&format!("cannot determine {what} data type")))
                }
                Err(e) => Err(e),
            }
        };
        poly_rule(&state, "transition")?;
        if poly && ca.mstype.is_some() {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                "a polymorphic aggregate has no moving-aggregate implementation",
            ));
        }
        // A transition function over (st, args…) — an ordered-set aggregate's aggregated arguments
        // only: it must return st and be usable.
        let transition = |name: &str, st: &DefType, what: &str| -> Result<usize> {
            let mut step_args = vec![st.clone()];
            step_args.extend(args[nd..].iter().cloned());
            let Some(f) = snap.def_function(reg, name, &step_args) else {
                return Err(EngineError::new(
                    SqlState::UndefinedFunction,
                    format!(
                        "function {name}({}) does not exist",
                        def_types_display(&step_args)
                    ),
                ));
            };
            let func = reg.function(f);
            if !snap.function_returns(reg, func, st) {
                return Err(EngineError::new(
                    SqlState::DatatypeMismatch,
                    format!("return type of {what} function {name} is not {}", st.sp),
                ));
            }
            if let Some(why) = agg_function_usable(func) {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    format!("function {name} cannot be an aggregate's {what} function: {why}"),
                ));
            }
            Ok(f)
        };
        // A strict transition without an initial state adopts the first (aggregated) argument as
        // the state, so the state must be of its type (PostgreSQL's 42P13). PostgreSQL checks the
        // first argument of all, a direct one for an ordered-set aggregate; jed checks that one and
        // the first aggregated one, which is the value adopted.
        let omitted = |f: usize, st: &DefType, init: &Option<String>| -> Result<()> {
            if reg.function(f).strict
                && init.is_none()
                && (args.len() == nd
                    || !same_def_type(&args[0], st)
                    || !same_def_type(&args[nd], st))
            {
                return Err(invalid(
                    "must not omit initial value when transition function is strict and transition type is not compatible with input type",
                ));
            }
            Ok(())
        };
        let sf = transition(&ca.sfunc, &state, "transition")?;
        omitted(sf, &state, &ca.initcond)?;
        // The plain implementation's result: the final function's, or the state.
        let (mut result, mut result_sp) = (state.rt().clone(), state.sp.clone());
        if !ca.finalfunc.is_empty() {
            let final_args = d.final_args(&state, &args);
            let Some(ff) = snap.def_function(reg, &ca.finalfunc, &final_args) else {
                return Err(EngineError::new(
                    SqlState::UndefinedFunction,
                    format!(
                        "function {}({}) does not exist",
                        ca.finalfunc,
                        def_types_display(&final_args)
                    ),
                ));
            };
            if let Some(why) = agg_function_usable(reg.function(ff)) {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    format!(
                        "function {} cannot be an aggregate's final function: {why}",
                        ca.finalfunc
                    ),
                ));
            }
            if ca.final_extra && reg.function(ff).strict {
                // The extra arguments are NULLs, which a strict function would never see.
                return Err(invalid(
                    "final function with extra arguments must not be declared STRICT",
                ));
            }
            (result, result_sp) = snap.function_result_sp(reg, reg.function(ff));
            if let Some(rt) = snap.agg_type_of(&snap.function_result_spelling(reg.function(ff))) {
                poly_rule(&rt, "result")?;
            }
        }
        if let Some(mstype) = &ca.mstype {
            let mstate = snap.declared_def_type("an aggregate", mstype)?;
            d.mstype = mstate.sp.clone();
            let mf = transition(&ca.msfunc, &mstate, "transition")?;
            omitted(mf, &mstate, &ca.minitcond)?;
            let inv = transition(&ca.minvfunc, &mstate, "inverse transition")?;
            if reg.function(mf).strict != reg.function(inv).strict {
                return Err(invalid(
                    "strictness of aggregate's forward and inverse transition functions must match",
                ));
            }
            let (mut mresult, mut mresult_sp) = (mstate.rt().clone(), mstate.sp.clone());
            if !ca.mfinalfunc.is_empty() {
                let Some(mff) =
                    snap.def_function(reg, &ca.mfinalfunc, std::slice::from_ref(&mstate))
                else {
                    return Err(EngineError::new(
                        SqlState::UndefinedFunction,
                        format!("function {}({}) does not exist", ca.mfinalfunc, mstate.sp),
                    ));
                };
                if let Some(why) = agg_function_usable(reg.function(mff)) {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!(
                            "function {} cannot be an aggregate's moving final function: {why}",
                            ca.mfinalfunc
                        ),
                    ));
                }
                (mresult, mresult_sp) = snap.function_result_sp(reg, reg.function(mff));
            }
            if mresult != result {
                return Err(invalid(&format!(
                    "moving-aggregate implementation returns type {mresult_sp}, but plain implementation returns type {result_sp}"
                )));
            }
            if let Some(ic) = &ca.minitcond {
                self.read_init_cond(&snap, &mstate, ic)?;
            }
        }
        if !ca.combinefunc.is_empty() {
            // Recorded, never called: jed combines no partial states (memory.md §6.6.1).
            let Some(cf) = snap.def_function(reg, &ca.combinefunc, &[state.clone(), state.clone()])
            else {
                return Err(EngineError::new(
                    SqlState::UndefinedFunction,
                    format!(
                        "function {}({}, {}) does not exist",
                        ca.combinefunc, state.sp, state.sp
                    ),
                ));
            };
            if !snap.function_returns(reg, reg.function(cf), &state) {
                return Err(EngineError::new(
                    SqlState::DatatypeMismatch,
                    format!(
                        "return type of combine function {} is not {}",
                        ca.combinefunc, state.sp
                    ),
                ));
            }
        }
        if let Some(ic) = &ca.initcond
            && !state.poly()
        {
            // A polymorphic state's initial condition is read at each call, as its bound type
            // (PostgreSQL reads it at run time).
            self.read_init_cond(&snap, &state, ic)?;
        }
        check_aggregate_unique(&snap, reg, &d, &args)?;
        self.working_mut().put_aggregate(d);
        Ok(())
    }

    /// CREATE AGGREGATE name(args) (KERNEL = 'k'), jed's spelling of an aggregate an engine
    /// aggregate kernel computes whole (builtin-registration.md §8 item 12 (a)): the SQL form of
    /// `HostAggregate::engine_kernel`, checked as it is, with its codes and messages. The name's
    /// kind was checked (42723). KERNEL is the whole aggregate, so every other attribute is 42P13
    /// beside it, as is an ordered-set argument list; name() is 42601. The argument types exist
    /// (42704); the kernel exists (42883), is offered to a registration (0A000) and is an aggregate
    /// kernel (22023); the arguments meet its contract (22023) — a type its slot admits, or exactly
    /// the pseudo-type a polymorphic slot names ("any" included); and the signature is new (42723).
    /// The result is the kernel's, a fixed type or one its polymorphic slot binds per call: no
    /// clause declares it. Mirrors impl/go/opdef_ddl.go's executeCreateKernelAggregate.
    fn execute_create_kernel_aggregate(&mut self, ca: CreateAggregate) -> Result<()> {
        let invalid = |msg: &str| EngineError::new(SqlState::InvalidFunctionDefinition, msg);
        for (attr, set) in [
            ("sfunc", !ca.sfunc.is_empty()),
            ("stype", ca.stype.is_some()),
            ("finalfunc", !ca.finalfunc.is_empty()),
            ("finalfunc_extra", ca.final_extra),
            ("initcond", ca.initcond.is_some()),
            ("combinefunc", !ca.combinefunc.is_empty()),
            ("msfunc", !ca.msfunc.is_empty()),
            ("minvfunc", !ca.minvfunc.is_empty()),
            ("mstype", ca.mstype.is_some()),
            ("mfinalfunc", !ca.mfinalfunc.is_empty()),
            ("minitcond", ca.minitcond.is_some()),
            ("hypothetical", ca.hypothetical),
        ] {
            if set {
                return Err(invalid(&format!(
                    "aggregate {attr} must not be specified with kernel"
                )));
            }
        }
        if ca.ordered_set {
            return Err(invalid(
                "an ordered-set aggregate cannot be computed by a kernel",
            ));
        }
        if ca.args.is_empty() && !ca.star {
            // PostgreSQL's grammar takes name() only as DROP's spelling; CREATE writes name(*).
            return Err(EngineError::new(
                SqlState::SyntaxError,
                "syntax error at or near \")\"",
            ));
        }
        let snap = self.read_snap();
        let mut d = AggDef {
            name: ca.name.clone(),
            kernel: ca.kernel.clone().unwrap_or_default(),
            ..AggDef::default()
        };
        let mut args = Vec::with_capacity(ca.args.len());
        let mut slots = Vec::with_capacity(ca.args.len());
        for a in &ca.args {
            let sp = snap
                .func_type_spelling(&a.type_name, a.array)
                .map_err(|e| e.with_position(a.type_pos.0))?;
            let Some(t) = snap.kernel_agg_type_of(&sp) else {
                return Err(EngineError::new(
                    SqlState::UndefinedObject,
                    format!("type {sp} does not exist"),
                )
                .with_position(a.type_pos.0));
            };
            slots.push(if t.poly() {
                Some(t.b.slot())
            } else {
                t.sig().map(crate::executor::GenSlot::exact)
            });
            d.args.push(sp);
            args.push(t);
        }
        let subject = format!("aggregate {}", d.name);
        let k = crate::host_aggregate::engine_aggregate_kernel(&subject, &d.kernel)?;
        crate::host_aggregate::check_engine_aggregate_args(&subject, k, &slots, &d.args)?;
        let reg = self.host_registry();
        check_aggregate_unique(&snap, reg, &d, &args)?;
        let d = Arc::new(d);
        assert!(
            snap.bind_aggregate(reg, &d).is_some(),
            "BUG: a kernel aggregate meeting its kernel's contract does not bind"
        );
        self.working_mut()
            .put_aggregate(Arc::try_unwrap(d).expect("the definition is not shared"));
        Ok(())
    }

    /// Read an aggregate's initial condition as state type `t` (22P02 for text it does not read),
    /// by a domain's input, its constraints included (23514), as PostgreSQL reads it.
    fn read_init_cond(&self, snap: &Snapshot, t: &DefType, text: &str) -> Result<Value> {
        let v = snap.parse_def_text(t, text)?;
        if let Some(dom) = &t.b.domain {
            let du = crate::catalog::DomainUse {
                name: dom.clone(),
                element: t.b.domain_array,
            };
            let dt = t.b.dt.clone().expect("a concrete type");
            if let Some(plan) = self.domain_plan(&dt, Some(&du), &mut ParamTypes::default())? {
                self.apply_domain_plan_for_check(&plan, &v)?;
            }
        }
        Ok(v)
    }

    // ---- DROP AGGREGATE -------------------------------------------------------------------------

    fn execute_drop_aggregate(&mut self, da: DropAggregate) -> Result<()> {
        let mut set = DefSet::default();
        {
            let snap = self.read_snap();
            let base = self.session.env.functions();
            'aggs: for r in &da.aggs {
                let mut types = Vec::new();
                for a in r.args.as_deref().unwrap_or(&[]) {
                    match snap.func_type_spelling(&a.type_name, a.array) {
                        Ok(t) => types.push(t),
                        Err(e) if da.if_exists && is_missing_type(&e) => continue 'aggs,
                        Err(e) => return Err(e.with_position(a.type_pos.0)),
                    }
                }
                let key = func_def_key(&r.name, &types);
                let Some(d) = snap.aggregate_def(&key) else {
                    if let Some(f) = snap.function_def(&key) {
                        return Err(EngineError::new(
                            SqlState::WrongObjectType,
                            format!("function {} is not an aggregate", f.display()),
                        ));
                    }
                    let system = || {
                        EngineError::new(
                            SqlState::DependentObjectsStillExist,
                            format!(
                                "cannot drop function {}({}) because it is required by the database system",
                                r.name,
                                types.join(", ")
                            ),
                        )
                    };
                    if base.reserved_tier().is_aggregate_name(&r.name) {
                        return Err(system());
                    }
                    if let Some(dts) = snap.def_types_of(&types) {
                        let want = def_rts(&dts);
                        if base.aggregates_named(&r.name).iter().any(|&id| {
                            let a = &base.aggregates[id];
                            a.gen_sig.is_none() && a.arg_resolved(base) == want
                        }) {
                            return Err(system());
                        }
                    }
                    if da.if_exists {
                        continue;
                    }
                    return Err(EngineError::new(
                        SqlState::UndefinedFunction,
                        format!("aggregate {}({}) does not exist", r.name, types.join(", ")),
                    ));
                };
                push_unique(&mut set.aggs, Arc::clone(d));
            }
        }
        self.drop_definitions(set, da.cascade)
    }

    // ---- CREATE CAST ----------------------------------------------------------------------------

    fn execute_create_cast(&mut self, cc: CreateCast) -> Result<()> {
        let unsupported = |msg: String| EngineError::new(SqlState::FeatureNotSupported, msg);
        let snap = self.read_snap();
        let src = snap.declared_def_type("a cast", &cc.source)?;
        let dst = snap.declared_def_type("a cast", &cc.target)?;
        if builtin_cast_type(&src) && builtin_cast_type(&dst) {
            // Cast ownership (builtin-registration.md D1): a cast is registered only by the
            // component owning its source or target, and jed's own types are no database's
            // (PostgreSQL's CREATE CAST rule).
            return Err(EngineError::new(
                SqlState::InsufficientPrivilege,
                format!("must be owner of type {} or type {}", src.sp, dst.sp),
            ));
        }
        if src.same(&dst) {
            return Err(EngineError::new(
                SqlState::InvalidObjectDefinition,
                "source data type and target data type are the same",
            ));
        }
        let reg = self.host_registry();
        let func = match &cc.func_args {
            Some(fa) => {
                if fa.len() != 1 {
                    return Err(unsupported(format!(
                        "a cast function taking {} arguments is not supported: it takes the source value alone",
                        fa.len()
                    )));
                }
                let t = snap.declared_def_type("a cast function", &fa[0])?;
                let Some(id) = snap.def_function(reg, &cc.function, std::slice::from_ref(&t))
                else {
                    // A window function of the signature is not a normal function (PostgreSQL's
                    // 42P17).
                    if snap
                        .def_function_where(reg, &cc.function, std::slice::from_ref(&t), |f| {
                            f.window.is_some()
                        })
                        .is_some()
                    {
                        return Err(EngineError::new(
                            SqlState::InvalidObjectDefinition,
                            "cast function must be a normal function",
                        ));
                    }
                    return Err(EngineError::new(
                        SqlState::UndefinedFunction,
                        format!("function {}({}) does not exist", cc.function, t.sp),
                    ));
                };
                id
            }
            None => {
                let ids: Vec<usize> = reg
                    .functions_named(&cc.function)
                    .iter()
                    .copied()
                    .filter(|&i| reg.function(i).scalar())
                    .collect();
                match ids.len() {
                    0 => {
                        return Err(EngineError::new(
                            SqlState::UndefinedFunction,
                            format!("could not find a function named \"{}\"", cc.function),
                        ));
                    }
                    1 => ids[0],
                    _ => {
                        return Err(EngineError::new(
                            SqlState::AmbiguousFunction,
                            format!("function name \"{}\" is not unique", cc.function),
                        )
                        .hinted(
                            "Specify the argument list to select the function unambiguously.",
                        ));
                    }
                }
            }
        };
        let f = reg.function(func);
        let args = snap.function_arg_types(reg, f);
        if args.len() != 1 || (f.generic.is_some() && f.def.is_none()) {
            return Err(unsupported(format!(
                "function {} cannot back a cast: it takes the source value alone, of a concrete type",
                cc.function
            )));
        }
        // PostgreSQL's rule: the argument matches the source or is binary-coercible from it (a
        // domain is from its base), and the result matches the target or is binary-coercible to it.
        if args[0] != *src.rt() {
            return Err(EngineError::new(
                SqlState::InvalidObjectDefinition,
                "argument of cast function must match or be binary-coercible from source data type",
            ));
        }
        if snap.function_result(reg, f) != *dst.rt() {
            return Err(EngineError::new(
                SqlState::InvalidObjectDefinition,
                "return data type of cast function must match or be binary-coercible to target data type",
            ));
        }
        if let Some(why) = cast_function_usable(f) {
            return Err(unsupported(format!(
                "function {} cannot back a cast: {why}",
                cc.function
            )));
        }
        let d = CastDef {
            source: src.sp.clone(),
            target: dst.sp.clone(),
            function: cc.function.clone(),
            context: cc.context,
        };
        let mut exists = snap.cast_def(&d.key()).is_some();
        if let (Some(ssig), Some(dsig)) = (src.sig(), dst.sig()) {
            exists = exists || reg.hosts.lookup_cast(&ssig, &dsig).is_some();
        }
        if exists {
            return Err(EngineError::new(
                SqlState::DuplicateObject,
                format!(
                    "cast from type {} to type {} already exists",
                    src.sp, dst.sp
                ),
            ));
        }
        // A cast to or from a domain is created and ignored, as in PostgreSQL ("cast will be
        // ignored because the source data type is a domain"): every cast applies to the domain's
        // base.
        self.working_mut().put_cast(d);
        Ok(())
    }

    // ---- DROP CAST ------------------------------------------------------------------------------

    fn execute_drop_cast(&mut self, dc: DropCast) -> Result<()> {
        let set = {
            let snap = self.read_snap();
            let src = match snap.func_type_spelling(&dc.source.type_name, dc.source.array) {
                Ok(s) => s,
                Err(e) if dc.if_exists && is_missing_type(&e) => return Ok(()),
                Err(e) => return Err(e),
            };
            let dst = match snap.func_type_spelling(&dc.target.type_name, dc.target.array) {
                Ok(s) => s,
                Err(e) if dc.if_exists && is_missing_type(&e) => return Ok(()),
                Err(e) => return Err(e),
            };
            let Some(d) = snap.cast_def(&cast_def_key(&src, &dst)) else {
                let st = snap.def_type_of(&src).and_then(|t| t.sig());
                let tt = snap.def_type_of(&dst).and_then(|t| t.sig());
                if let (Some(s), Some(t)) = (st, tt)
                    && self
                        .session
                        .env
                        .functions()
                        .hosts
                        .lookup_cast(&s, &t)
                        .is_some()
                {
                    return Err(EngineError::new(
                        SqlState::DependentObjectsStillExist,
                        format!(
                            "cannot drop cast from {src} to {dst} because it is required by the database system"
                        ),
                    ));
                }
                if dc.if_exists {
                    return Ok(());
                }
                return Err(EngineError::new(
                    SqlState::UndefinedObject,
                    format!("cast from type {src} to type {dst} does not exist"),
                ));
            };
            DefSet {
                casts: vec![Arc::clone(d)],
                ..DefSet::default()
            }
        };
        self.drop_definitions(set, dc.cascade)
    }

    // ---- dependencies ---------------------------------------------------------------------------

    /// Include the selected signatures. EXPLAIN can render two overloads identically.
    fn plan_print(&self, body: &QueryExpr) -> String {
        let (plan, mut trace) = match self.trace_view_body(body) {
            Ok(result) => result,
            Err(e) => return fingerprint(Err(&e)),
        };
        let mut r = ExplainRender::default();
        r.verbose = true;
        if let Err(e) = self.render_query_plan(&mut r, &plan, 0) {
            return fingerprint(Err(&e));
        }
        let mut b = String::new();
        trace.calls.sort();
        trace.calls.dedup();
        for key in trace.calls {
            b.push_str(&key);
            b.push('\0');
        }
        for row in &r.rows {
            for v in row.iter().take(3) {
                b.push_str(&plan_cell(v));
                b.push('\0');
            }
        }
        b
    }

    /// Re-resolve every persisted expression of the database — each table's CHECKs, column
    /// defaults, generation expressions and index keys and predicates, each domain's CHECKs, each
    /// view's body and each function definition's DEFAULTs — and render how each resolves. An
    /// operator, aggregate or cast is named by no text a use could be matched by (an implicit cast
    /// is named by none at all), so its uses are found by resolution: a use that resolves otherwise
    /// without it — failing, or through another function or cast — depends on it
    /// (builtin-registration.md D12 item 7).
    fn use_resolutions(&self) -> Vec<DefUse> {
        let mut out = Vec::new();
        let stored = |desc: String, print: String| DefUse {
            desc,
            view: None,
            def: None,
            print,
        };
        for snap in [self.read_snap(), self.temp_read_snap()] {
            for t in snap.tables_sorted() {
                for ck in &t.checks {
                    if ck.unparsed {
                        continue;
                    }
                    let r = self
                        .host_registry()
                        .for_bindings(&ck.host_deps)
                        .and_then(|bindings| {
                            resolve(
                                &Scope::single(self, t).with_bindings(&bindings),
                                &ck.expr,
                                None,
                                &mut AggCtx::Forbidden,
                                &mut ParamTypes::default(),
                            )
                        });
                    let print = match &r {
                        Ok((e, _)) => fingerprint(Ok(vec![Some(e)])),
                        Err(e) => fingerprint(Err(e)),
                    };
                    out.push(stored(
                        format!(
                            "constraint {} on table {}",
                            ck.name,
                            quote_identifier(&t.name)
                        ),
                        print,
                    ));
                }
                for (i, c) in t.columns.iter().enumerate() {
                    if c.generated.is_none() && c.default_expr.is_none() {
                        continue;
                    }
                    let mut need = vec![false; t.columns.len()];
                    need[i] = true;
                    let r =
                        self.resolve_default_exprs_for(t, Some(&need), &mut ParamTypes::default());
                    let print = match &r {
                        Ok(exprs) => fingerprint(Ok(exprs.iter().map(Option::as_ref).collect())),
                        Err(e) => fingerprint(Err(e)),
                    };
                    let desc = if c.generated.is_some() {
                        format!("column {} of table {}", c.name, quote_identifier(&t.name))
                    } else {
                        format!(
                            "default value for column {} of table {}",
                            c.name,
                            quote_identifier(&t.name)
                        )
                    };
                    out.push(stored(desc, print));
                }
                for ix in &t.indexes {
                    if ix.unparsed() {
                        continue;
                    }
                    let r = self.resolve_index(t, ix);
                    let print = match &r {
                        Ok(ri) => {
                            let mut exprs = vec![ri.predicate.as_ref()];
                            for k in &ri.keys {
                                if let ResolvedKey::Expr(e, _, _) = k {
                                    exprs.push(Some(e));
                                } else {
                                    exprs.push(None);
                                }
                            }
                            fingerprint(Ok(exprs))
                        }
                        Err(e) => fingerprint(Err(e)),
                    };
                    out.push(stored(
                        format!("index {}", quote_identifier(&ix.name)),
                        print,
                    ));
                }
            }
        }
        for dm in self.read_snap().domains_sorted() {
            for ck in &dm.checks {
                if ck.unparsed {
                    continue;
                }
                let r = self.compile_domain_check(dm, ck, &mut ParamTypes::default());
                let print = match &r {
                    Ok(e) => fingerprint(Ok(vec![Some(e)])),
                    Err(e) => fingerprint(Err(e)),
                };
                out.push(stored(
                    format!("constraint {} on type {}", ck.name, dm.name),
                    print,
                ));
            }
        }
        for (v, _) in self.session_views() {
            let Some(body) = &v.body else {
                continue;
            };
            out.push(DefUse {
                desc: format!(
                    "{} {}",
                    self.view_kind_word(&v.name),
                    quote_identifier(&v.name)
                ),
                view: Some(v.name.clone()),
                def: None,
                print: self.plan_print(body),
            });
        }
        for o in self.read_snap().functions_sorted() {
            let mut exprs: Vec<RExpr> = Vec::new();
            let mut err: Option<EngineError> = None;
            let mut any = false;
            for p in &o.params {
                let Some(df) = &p.default else {
                    continue;
                };
                any = true;
                if err.is_some() {
                    continue;
                }
                let (name, array) = cut_array_suffix(&p.ty);
                let type_name = if array {
                    format!("{name}[]")
                } else {
                    name.to_string()
                };
                let cast = Expr::Cast {
                    inner: Box::new(df.expr.clone()),
                    type_name,
                    type_mod: None,
                    pos: SrcPos::NONE,
                    cast_pos: SrcPos::NONE,
                    type_pos: SrcPos::NONE,
                    noop: Default::default(),
                };
                let scope = Scope::empty(self);
                match resolve(
                    &scope,
                    &cast,
                    None,
                    &mut AggCtx::Forbidden,
                    &mut ParamTypes::default(),
                ) {
                    Ok((r, _)) => exprs.push(r),
                    Err(e) => err = Some(e),
                }
            }
            if any {
                let print = match &err {
                    Some(e) => fingerprint(Err(e)),
                    None => fingerprint(Ok(exprs.iter().map(Some).collect())),
                };
                out.push(DefUse {
                    desc: format!("function {}", o.display()),
                    view: None,
                    def: Some(Arc::clone(o)),
                    print,
                });
            }
        }
        out
    }

    /// Drop a set of operators, aggregates and casts. Their uses (the objects
    /// [`use_resolutions`](Self::use_resolutions) resolves otherwise without them) make it 2BP01,
    /// or under CASCADE drop the views and function definitions among them; a stored expression is
    /// 0A000 under CASCADE (DROP FUNCTION's rule, D12a). A dropped operator's partners lose their
    /// link to it, as PostgreSQL's do.
    pub(crate) fn drop_definitions(&mut self, set: DefSet, cascade: bool) -> Result<()> {
        if set.is_empty() {
            return Ok(());
        }
        let before: HashMap<String, String> = self
            .use_resolutions()
            .into_iter()
            .map(|u| (u.desc, u.print))
            .collect();
        set.remove(self.working_mut());
        let uses: Vec<DefUse> = self
            .use_resolutions()
            .into_iter()
            .filter(|u| before.get(&u.desc).is_some_and(|p| *p != u.print))
            .collect();
        if !uses.is_empty() {
            let mut views = Vec::new();
            let mut defs: Vec<Arc<FuncDef>> = Vec::new();
            for u in &uses {
                if !cascade {
                    set.restore(self.working_mut());
                    let first = set.first_desc();
                    let mut lines: Vec<String> = uses
                        .iter()
                        .map(|u| format!("{} depends on {first}", u.desc))
                        .collect();
                    lines.sort();
                    return Err(EngineError::new(
                        SqlState::DependentObjectsStillExist,
                        format!("cannot drop {first} because other objects depend on it"),
                    )
                    .with_detail(Some(lines.join("\n")))
                    .hinted(error_hint::DROP_CASCADE));
                }
                if let Some(v) = &u.view {
                    views.push(v.clone());
                } else if let Some(d) = &u.def {
                    defs.push(Arc::clone(d));
                } else {
                    set.restore(self.working_mut());
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        format!(
                            "DROP ... CASCADE of {} is not supported while a stored expression uses it: {}",
                            set.first_desc(),
                            u.desc
                        ),
                    ));
                }
            }
            if !defs.is_empty()
                && let Err(e) = self.drop_functions(defs, true)
            {
                set.restore(self.working_mut());
                return Err(e);
            }
            if !views.is_empty() {
                for v in self.view_drop_closure_any(views) {
                    self.remove_view_scoped(&v);
                }
            }
        }
        // A partner of a dropped operator loses its link (PostgreSQL's OperatorUpd on delete).
        for gone in &set.ops {
            let changed: Vec<OperDef> = self
                .main_unpinned_snap()
                .operators_sorted()
                .into_iter()
                .filter_map(|o| {
                    let mut n = (**o).clone();
                    let mut changed = false;
                    if o.commutator == gone.name
                        && !o.prefix()
                        && o.left == gone.right
                        && o.right == gone.left
                    {
                        n.commutator.clear();
                        changed = true;
                    }
                    if o.negator == gone.name && o.left == gone.left && o.right == gone.right {
                        n.negator.clear();
                        changed = true;
                    }
                    changed.then_some(n)
                })
                .collect();
            for n in changed {
                self.working_mut().put_operator(n);
            }
        }
        Ok(())
    }
}

/// 42723 when the database or the environment has an aggregate of `d`'s name over the same argument
/// types (`args`, `d`'s bound): a polymorphic signature by its slots' spellings.
fn check_aggregate_unique(
    snap: &Snapshot,
    reg: &crate::extension::ExtensionRegistry,
    d: &AggDef,
    args: &[DefType],
) -> Result<()> {
    let poly = any_poly(args);
    let mut dup = snap.aggregate_def(&d.key()).is_some();
    let want = if poly { Vec::new() } else { def_rts(args) };
    for &id in reg.aggregates_named(&d.name) {
        let a = &reg.aggregates[id];
        if a.def.is_some() {
            continue;
        }
        if poly {
            if let Some(g) = &a.gen_sig
                && g.slots.len() == args.len()
                && g.slots
                    .iter()
                    .zip(args)
                    .all(|(sl, t)| sl.name() == t.b.slot().name())
            {
                dup = true;
            }
            continue;
        }
        if a.gen_sig.is_none() && a.arg_resolved(reg) == want {
            dup = true;
        }
    }
    if dup {
        return Err(EngineError::new(
            SqlState::DuplicateFunction,
            format!(
                "function \"{}\" already exists with same argument types",
                d.name
            ),
        ));
    }
    Ok(())
}
