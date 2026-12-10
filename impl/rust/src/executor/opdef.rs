//! Operator, aggregate and cast definitions (spec/design/builtin-registration.md D12 item 7, step
//! D12b): CREATE OPERATOR, CREATE AGGREGATE and CREATE CAST bind a database's operator, aggregate or
//! cast to functions — a database's function definitions (funcdef.rs) or the environment's preloaded
//! functions — as `register_operator`, `register_aggregate` and `register_cast` bind the preloaded
//! tier's. A definition is a catalog object written to the file (format.md *Operator entry*,
//! *Aggregate entry*, *Cast entry*). A database's view of the host registry
//! ([`Snapshot::func_registry`]) appends its operators, aggregates and casts after the preloaded
//! ones, bound to the functions they name; one whose function or types the environment does not
//! provide is left out, and SQL then finds no such operator, aggregate or cast. Mirrors
//! impl/go/opdef.go.

use super::*;
use crate::extension::{ExtensionRegistry, HostFunction, Volatility};
use crate::host_aggregate::HostAggregate;
use crate::host_type::{CastContext, HostCastEntry, HostOperatorEntry, Selectivity};
use std::sync::Arc;

/// An operator definition (CREATE OPERATOR).
#[derive(Clone, PartialEq, Eq, Debug)]
pub(crate) struct OperDef {
    /// The operator's symbol.
    pub(crate) name: String,
    /// The left operand's type spelling, empty for a prefix operator; `right` the right operand's.
    pub(crate) left: String,
    pub(crate) right: String,
    /// The function computing the operator, taking (left, right), or (right) for a prefix
    /// operator: its signature is implied, as PostgreSQL's CREATE OPERATOR implies it.
    pub(crate) function: String,
    /// The declared partner symbols (empty for none): the commutator is the operator of the symbol
    /// over (right, left), the negator the one over (left, right). A partner that does not exist
    /// yet is PostgreSQL's shell operator: the link holds once it is created.
    pub(crate) commutator: String,
    pub(crate) negator: String,
    /// The declared selectivity class (RESTRICT = match | matching | opaque).
    pub(crate) restrict: Selectivity,
}

impl OperDef {
    /// A prefix operator (no left operand).
    pub(crate) fn prefix(&self) -> bool {
        self.left.is_empty()
    }

    /// The catalog key: `symbol(left,right)`, the left spelling empty for a prefix operator.
    pub(crate) fn key(&self) -> String {
        oper_def_key(&self.name, &self.left, &self.right)
    }

    /// The operator as messages name it: `sym(left, right)`, NONE for a prefix operator's left.
    pub(crate) fn display(&self) -> String {
        let l = if self.prefix() { "NONE" } else { &self.left };
        format!("{}({l}, {})", self.name, self.right)
    }

    /// The spellings of the operator function's parameters.
    pub(crate) fn arg_types(&self) -> Vec<String> {
        if self.prefix() {
            vec![self.right.clone()]
        } else {
            vec![self.left.clone(), self.right.clone()]
        }
    }

    /// A CREATE OPERATOR statement that recreates the definition (jed_operators' definition
    /// column, introspection.md §5.7).
    pub(crate) fn create_statement(&self) -> String {
        let mut b = format!(
            "CREATE OPERATOR {} (FUNCTION = {}",
            self.name, self.function
        );
        if !self.prefix() {
            b.push_str(&format!(", LEFTARG = {}", self.left));
        }
        b.push_str(&format!(", RIGHTARG = {}", self.right));
        if !self.commutator.is_empty() {
            b.push_str(&format!(", COMMUTATOR = {}", self.commutator));
        }
        if !self.negator.is_empty() {
            b.push_str(&format!(", NEGATOR = {}", self.negator));
        }
        if self.restrict != Selectivity::Opaque {
            b.push_str(&format!(", RESTRICT = {}", self.restrict.class()));
        }
        b.push(')');
        b
    }
}

/// An operator definition's catalog key.
pub(crate) fn oper_def_key(sym: &str, left: &str, right: &str) -> String {
    format!("{sym}({left},{right})")
}

/// An aggregate definition (CREATE AGGREGATE).
#[derive(Clone, PartialEq, Eq, Debug)]
pub(crate) struct AggDef {
    pub(crate) name: String,
    /// The argument types' spellings (at least one).
    pub(crate) args: Vec<String>,
    /// The transition function, taking (stype, args…) and returning stype.
    pub(crate) sfunc: String,
    pub(crate) stype: String,
    /// The final function, taking (stype), or empty for none: the result is then the state.
    pub(crate) finalfunc: String,
    /// The initial state's text (`None`: none, a NULL initial state).
    pub(crate) initcond: Option<String>,
}

impl AggDef {
    pub(crate) fn key(&self) -> String {
        func_def_key(&self.name, &self.args)
    }

    pub(crate) fn display(&self) -> String {
        format!("{}({})", self.name, self.args.join(", "))
    }

    /// The transition function's parameter spellings: (stype, args…).
    fn step_types(&self) -> Vec<String> {
        let mut out = vec![self.stype.clone()];
        out.extend(self.args.iter().cloned());
        out
    }

    /// A CREATE AGGREGATE statement that recreates the definition (jed_aggregates' definition
    /// column, introspection.md §5.8).
    pub(crate) fn create_statement(&self) -> String {
        let mut b = format!(
            "CREATE AGGREGATE {}({}) (SFUNC = {}, STYPE = {}",
            self.name,
            self.args.join(", "),
            self.sfunc,
            self.stype
        );
        if !self.finalfunc.is_empty() {
            b.push_str(&format!(", FINALFUNC = {}", self.finalfunc));
        }
        if let Some(ic) = &self.initcond {
            b.push_str(&format!(", INITCOND = '{}'", ic.replace('\'', "''")));
        }
        b.push(')');
        b
    }
}

/// A cast definition (CREATE CAST … WITH FUNCTION).
#[derive(Clone, PartialEq, Eq, Debug)]
pub(crate) struct CastDef {
    pub(crate) source: String,
    pub(crate) target: String,
    /// The cast function, taking (source) and returning target.
    pub(crate) function: String,
    pub(crate) context: CastContext,
}

impl CastDef {
    /// The catalog key: `source,target`.
    pub(crate) fn key(&self) -> String {
        cast_def_key(&self.source, &self.target)
    }

    pub(crate) fn display(&self) -> String {
        format!("cast from type {} to type {}", self.source, self.target)
    }

    /// The context as jed_casts and the definition spell it.
    pub(crate) fn context_word(&self) -> &'static str {
        match self.context {
            CastContext::Implicit => "implicit",
            CastContext::Assignment => "assignment",
            CastContext::Explicit => "explicit",
        }
    }

    /// A CREATE CAST statement that recreates the definition (jed_casts' definition column,
    /// introspection.md §5.9).
    pub(crate) fn create_statement(&self) -> String {
        let mut s = format!(
            "CREATE CAST ({} AS {}) WITH FUNCTION {}({})",
            self.source, self.target, self.function, self.source
        );
        match self.context {
            CastContext::Implicit => s.push_str(" AS IMPLICIT"),
            CastContext::Assignment => s.push_str(" AS ASSIGNMENT"),
            CastContext::Explicit => {}
        }
        s
    }
}

/// A cast definition's catalog key.
pub(crate) fn cast_def_key(source: &str, target: &str) -> String {
    format!("{source},{target}")
}

// ---- the snapshot's maps --------------------------------------------------------------------------

impl Snapshot {
    pub(crate) fn put_operator(&mut self, d: OperDef) {
        self.bump_cat_gen();
        Arc::make_mut(&mut self.operators).insert(d.key(), Arc::new(d));
    }

    pub(crate) fn remove_operator(&mut self, key: &str) {
        self.bump_cat_gen();
        Arc::make_mut(&mut self.operators).remove(key);
    }

    pub(crate) fn operator_def(&self, key: &str) -> Option<&Arc<OperDef>> {
        self.operators.get(key)
    }

    /// Every operator definition in ascending key byte order (CLAUDE.md §8).
    pub(crate) fn operators_sorted(&self) -> Vec<&Arc<OperDef>> {
        self.operators.values().collect()
    }

    pub(crate) fn put_aggregate(&mut self, d: AggDef) {
        self.bump_cat_gen();
        Arc::make_mut(&mut self.aggregates).insert(d.key(), Arc::new(d));
    }

    pub(crate) fn remove_aggregate(&mut self, key: &str) {
        self.bump_cat_gen();
        Arc::make_mut(&mut self.aggregates).remove(key);
    }

    pub(crate) fn aggregate_def(&self, key: &str) -> Option<&Arc<AggDef>> {
        self.aggregates.get(key)
    }

    pub(crate) fn aggregates_sorted(&self) -> Vec<&Arc<AggDef>> {
        self.aggregates.values().collect()
    }

    pub(crate) fn put_cast(&mut self, d: CastDef) {
        self.bump_cat_gen();
        Arc::make_mut(&mut self.casts).insert(d.key(), Arc::new(d));
    }

    pub(crate) fn remove_cast(&mut self, key: &str) {
        self.bump_cat_gen();
        Arc::make_mut(&mut self.casts).remove(key);
    }

    pub(crate) fn cast_def(&self, key: &str) -> Option<&Arc<CastDef>> {
        self.casts.get(key)
    }

    pub(crate) fn casts_sorted(&self) -> Vec<&Arc<CastDef>> {
        self.casts.values().collect()
    }

    /// Whether the snapshot holds any function, operator, aggregate or cast definition.
    pub(crate) fn has_definitions(&self) -> bool {
        !(self.functions.is_empty()
            && self.operators.is_empty()
            && self.aggregates.is_empty()
            && self.casts.is_empty())
    }

    /// Whether a definition of an aggregate named `name` exists.
    pub(crate) fn aggregate_named(&self, name: &str) -> bool {
        self.aggregates.values().any(|d| d.name == name)
    }

    /// Install a loaded definition without bumping the catalog generation (format.rs's load).
    pub(crate) fn install_operator(&mut self, key: String, d: OperDef) {
        Arc::make_mut(&mut self.operators).insert(key, Arc::new(d));
    }

    pub(crate) fn install_aggregate(&mut self, key: String, d: AggDef) {
        Arc::make_mut(&mut self.aggregates).insert(key, Arc::new(d));
    }

    pub(crate) fn install_cast(&mut self, key: String, d: CastDef) {
        Arc::make_mut(&mut self.casts).insert(key, Arc::new(d));
    }
}

// ---- types ------------------------------------------------------------------------------------------

/// A type an operator, aggregate or cast definition names: its stored spelling (a *Function entry*
/// type spelling) and its binding in the database, as a function definition's parameter type is
/// bound ([`Snapshot::func_type`]): a built-in or host type, a database's enum, composite or domain
/// type, a table's row type, or an array of one.
#[derive(Clone)]
pub(crate) struct DefType {
    pub(crate) sp: String,
    pub(crate) b: FuncBoundType,
}

impl DefType {
    /// The type's value type (a domain's base, as a definition's parameter takes it).
    pub(crate) fn rt(&self) -> &ResolvedType {
        &self.b.rt
    }

    /// The type as a signature type: only for a built-in scalar or host type that is not a domain
    /// (a database type, an array or a range has none).
    pub(crate) fn sig(&self) -> Option<SigType> {
        if self.b.domain.is_some() || self.b.table.is_some() {
            return None;
        }
        let sl = self.b.slot();
        if !sl.concrete_scalar() {
            return None;
        }
        Some(sl.sig)
    }

    /// Whether two definition types name one type.
    pub(crate) fn same(&self, o: &DefType) -> bool {
        self.sp == o.sp
    }

    /// The type's signature type, or the placeholder for a type that has none.
    fn sig_or_none(&self) -> SigType {
        self.sig().unwrap_or_else(no_sig)
    }
}

/// A type list for a message.
pub(crate) fn def_types_display(ts: &[DefType]) -> String {
    ts.iter()
        .map(|t| t.sp.as_str())
        .collect::<Vec<_>>()
        .join(", ")
}

/// The value types of `ts`.
pub(crate) fn def_rts(ts: &[DefType]) -> Vec<ResolvedType> {
    ts.iter().map(|t| t.rt().clone()).collect()
}

impl Snapshot {
    /// Bind a stored spelling (`None` when it no longer resolves, or names a pseudo-type).
    pub(crate) fn def_type_of(&self, text: &str) -> Option<DefType> {
        let b = self.func_type(text).ok()?;
        if b.pseudo.is_some() {
            return None;
        }
        Some(DefType {
            sp: text.to_string(),
            b,
        })
    }

    /// Bind stored spellings (`None` when one does not resolve).
    pub(crate) fn def_types_of(&self, texts: &[String]) -> Option<Vec<DefType>> {
        texts.iter().map(|t| self.def_type_of(t)).collect()
    }

    /// Resolve a declared type of an operator, aggregate or cast definition to its stored spelling
    /// and binding: 42704 for a type that does not exist, 0A000 for a pseudo-type (a definition's
    /// types are concrete, as a preloaded registration's are).
    pub(crate) fn declared_def_type(
        &self,
        what: &str,
        decl: &crate::ast::FuncParamDecl,
    ) -> Result<DefType> {
        let sp = self
            .func_type_spelling(&decl.type_name, decl.array)
            .map_err(|e| e.with_position(decl.type_pos.0))?;
        match self.def_type_of(&sp) {
            Some(t) => Ok(t),
            None => Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!("{what} over pseudo-type {sp} is not supported"),
            )
            .with_position(decl.type_pos.0)),
        }
    }

    /// The id of the function named `name` taking exactly the types `ts`, PostgreSQL's
    /// LookupFuncName with the argument types given: a preloaded function over the same built-in
    /// or host types first, then the database's definition whose parameters are spelled `ts` (a
    /// domain, a database type or an array matches only a definition naming it).
    pub(crate) fn def_function(
        &self,
        r: &ExtensionRegistry,
        name: &str,
        ts: &[DefType],
    ) -> Option<usize> {
        let sigs: Vec<Option<SigType>> = ts.iter().map(DefType::sig).collect();
        let plain = sigs.iter().all(Option::is_some);
        for i in 0..r.function_count() {
            let f = r.function(i);
            if f.name != name {
                continue;
            }
            match &f.def {
                None => {
                    if plain
                        && f.generic.is_none()
                        && f.arg_types.len() == sigs.len()
                        && f.arg_types
                            .iter()
                            .zip(&sigs)
                            .all(|(a, b)| Some(a) == b.as_ref())
                    {
                        return Some(i);
                    }
                }
                Some(d) => {
                    if d.params.len() == ts.len()
                        && d.params.iter().zip(ts).all(|(p, t)| p.ty == t.sp)
                    {
                        return Some(i);
                    }
                }
            }
        }
        None
    }

    /// Function `f`'s result type: a definition's declared type (bound in this snapshot), a
    /// preloaded function's signature type.
    pub(crate) fn function_result(&self, r: &ExtensionRegistry, f: &HostFunction) -> ResolvedType {
        if let Some(d) = &f.def
            && let Some(t) = self.def_type_of(&d.result)
        {
            return t.b.rt;
        }
        sig_resolved(r, &f.result)
    }

    /// Function `f`'s argument types as its kernel receives them.
    pub(crate) fn function_arg_types(
        &self,
        r: &ExtensionRegistry,
        f: &HostFunction,
    ) -> Vec<ResolvedType> {
        f.arg_types
            .iter()
            .enumerate()
            .map(|(i, a)| {
                if let Some(d) = &f.def
                    && let Some(p) = d.params.get(i)
                    && let Some(t) = self.def_type_of(&p.ty)
                {
                    return t.b.rt;
                }
                sig_resolved(r, a)
            })
            .collect()
    }
}

// ---- binding into the database's registry view ------------------------------------------------------

/// The index in `ops` of the binary (or, with `prefix`, prefix) operator `symbol` over (`left`,
/// `right`): a database's operator by its types' spellings, a preloaded one by signature types
/// (which a database type, an array or a domain never matches). `left` is ignored for a prefix
/// operator.
pub(crate) fn operator_index(
    ops: &[HostOperatorEntry],
    symbol: &str,
    left: Option<&DefType>,
    right: &DefType,
    prefix: bool,
) -> Option<usize> {
    let ls = left.and_then(DefType::sig);
    let rs = right.sig();
    ops.iter().position(|o| {
        if o.symbol != symbol || o.prefix != prefix {
            return false;
        }
        if let Some(d) = &o.def {
            return (prefix || left.is_some_and(|l| d.left == l.sp)) && d.right == right.sp;
        }
        match &rs {
            Some(rs) => (prefix || ls.as_ref().is_some_and(|ls| o.left == *ls)) && o.right == *rs,
            None => false,
        }
    })
}

/// Why function `f` cannot be an aggregate's transition or final function, or `None`: the
/// aggregate calls it per row outside a call node, so not with a prepare hook; strict (PostgreSQL's
/// strict transition, the only fold a host aggregate has) and immutable (an aggregate's step reads
/// no session input, extensibility.md §4.2.3).
pub(crate) fn agg_function_usable(f: &HostFunction) -> Option<&'static str> {
    if f.prepare.is_some() {
        Some("it has a prepare hook")
    } else if !f.strict {
        Some("it is not STRICT")
    } else if f.volatility != Volatility::Immutable {
        Some("it is not IMMUTABLE")
    } else {
        None
    }
}

/// Why function `f` cannot back a cast, or `None` (`register_cast`'s rules): a cast's value loops
/// call it per value, so not an engine kernel; it is applied where no call is resolved, so no
/// prepare hook.
pub(crate) fn cast_function_usable(f: &HostFunction) -> Option<&'static str> {
    if f.ekernel.is_some() {
        Some("it names an engine kernel, which cannot back a cast yet")
    } else if f.prepare.is_some() {
        Some("it has a prepare hook, which cannot back a cast")
    } else {
        None
    }
}

/// A call of a database aggregate's transition or final function over one row's values.
type AggFnCall = Arc<dyn Fn(&mut Meter, Vec<Value>) -> Result<Value> + Send + Sync>;

/// Function `id` of `r` as an aggregate's step or final, called under the aggregate's meter and
/// charged as a call of it in SQL is: a callback's declared cost (a final's here; a step's is the
/// aggregate's cost, which the fold charges) and size-scaled cost, its kernel, and its result
/// checked against its type (`args` and `result`: the types a definition over a database type
/// binds); an engine kernel's built-in arm over the values, charging what its node charges. `env`
/// is the environment whose casing table a casing kernel reads.
fn agg_function_call(
    env: &crate::environment::Environment,
    r: &ExtensionRegistry,
    id: usize,
    final_fn: bool,
    args: &[ResolvedType],
    result: ResolvedType,
) -> AggFnCall {
    let f = Arc::clone(r.function_arc(id));
    if f.ekernel.is_some() {
        let host_result = match &f.result {
            SigType::Host(_) => r.sig_entry(&f.result),
            SigType::Scalar(_) => None,
        };
        let env = env.clone();
        return Arc::new(move |m: &mut Meter, vals: Vec<Value>| {
            crate::executor::engine_kernel_values(
                &f,
                id,
                host_result.clone(),
                vals,
                env.property(),
                m,
            )
        });
    }
    let info = f.generic.as_ref().map(|_| HostCallInfo {
        types: Arc::new(HostCallTypes::of(args, &result)),
        variadic: false,
        prep: None,
    });
    let entry = if f.def.is_some() {
        f.def_result_entry.clone()
    } else {
        r.result_entry(&f.result)
    };
    Arc::new(move |m: &mut Meter, mut vals: Vec<Value>| {
        if final_fn {
            m.charge(f.cost);
            m.checkpoint()?;
        }
        f.charge_size(m, &vals)?;
        let out = {
            let call = HostCallView::of(&f, info.as_ref());
            let mut ctx = HostContext::for_func(&f, None, None, Some(&mut *m), None, call);
            f.call_one(&mut ctx, &mut vals, &f.arg_types)?
        };
        if matches!(out, Value::Null) {
            return Ok(out);
        }
        if f.generic.is_some() {
            return check_generic_result(&f, out, &result);
        }
        let out = crate::extension::checked_result_of(&f, entry.as_ref(), out)?;
        if let (Value::Int(x), SigType::Scalar(rs)) = (&out, &f.result)
            && !rs.in_range(*x)
        {
            return Err(overflow(*rs));
        }
        Ok(out)
    })
}

/// What the fold charges per step of transition function `f`: a callback's declared cost; an
/// engine kernel's arm charges its own.
fn agg_function_cost(f: &HostFunction) -> i64 {
    if f.ekernel.is_some() { 0 } else { f.cost }
}

/// Run an aggregate function call under a host context's meter (an unmetered context runs it
/// against a scratch meter).
fn run_agg_call(call: &AggFnCall, ctx: &mut HostContext<'_>, vals: Vec<Value>) -> Result<Value> {
    match ctx.meter_mut() {
        Some(m) => call(m, vals),
        None => call(&mut Meter::new(), vals),
    }
}

impl Snapshot {
    /// The registry view's operators, aggregates and casts: appended to `r`, the database's view of
    /// the registry, whose functions already hold the database's function definitions.
    pub(crate) fn bind_definitions(&self, r: &mut ExtensionRegistry) {
        if !self.operators.is_empty() {
            self.bind_operators(r);
        }
        if !self.aggregates.is_empty() {
            self.bind_aggregates(r);
        }
        if !self.casts.is_empty() {
            self.bind_casts(r);
        }
    }

    /// Append the database's operators, then link each declared commutator and negator that
    /// exists, both ways (PostgreSQL's link fill-in: a preloaded partner with no link of its own
    /// takes the database operator as its partner in this view).
    fn bind_operators(&self, r: &mut ExtensionRegistry) {
        let mut ops = r.hosts.operators.clone();
        let first = ops.len();
        let mut types: Vec<(Option<DefType>, DefType)> = Vec::new();
        for d in self.operators_sorted() {
            let Some(ts) = self.def_types_of(&d.arg_types()) else {
                continue;
            };
            let Some(func) = self.def_function(r, &d.function, &ts) else {
                continue;
            };
            let right = ts[ts.len() - 1].clone();
            let left = if d.prefix() {
                None
            } else {
                Some(ts[0].clone())
            };
            if operator_index(&ops, &d.name, left.as_ref(), &right, d.prefix()).is_some() {
                continue; // a preloaded operator of the same symbol and types masks it (D1)
            }
            ops.push(HostOperatorEntry {
                symbol: d.name.clone(),
                left: left.as_ref().map_or_else(no_sig, DefType::sig_or_none),
                right: right.sig_or_none(),
                func,
                commutator: None,
                negator: None,
                selectivity: d.restrict,
                prefix: d.prefix(),
                def: Some(Arc::clone(d)),
            });
            types.push((left, right));
        }
        for i in first..ops.len() {
            let d = Arc::clone(ops[i].def.as_ref().expect("a database operator"));
            let (left, right) = types[i - first].clone();
            let prefix = ops[i].prefix;
            if !d.commutator.is_empty() && !prefix {
                let l = left.as_ref().expect("a binary operator's left");
                if d.commutator == d.name && l.same(&right) {
                    ops[i].commutator = Some(d.name.clone());
                } else if let Some(j) = operator_index(&ops, &d.commutator, Some(&right), l, false)
                {
                    ops[i].commutator = Some(d.commutator.clone());
                    if ops[j].commutator.is_none() {
                        ops[j].commutator = Some(d.name.clone());
                    }
                }
            }
            if !d.negator.is_empty()
                && let Some(j) = operator_index(&ops, &d.negator, left.as_ref(), &right, prefix)
            {
                ops[i].negator = Some(d.negator.clone());
                if ops[j].negator.is_none() {
                    ops[j].negator = Some(d.name.clone());
                }
            }
        }
        r.hosts.operators = ops;
    }

    /// The registry entry of aggregate `d` over `r`'s functions; `None` when its types or
    /// functions are not all available.
    fn bind_aggregate(&self, r: &ExtensionRegistry, d: &Arc<AggDef>) -> Option<HostAggregate> {
        let args = self.def_types_of(&d.args)?;
        let state = self.def_type_of(&d.stype)?;
        let mut step_types = vec![state.clone()];
        step_types.extend(args.iter().cloned());
        let sf = self.def_function(r, &d.sfunc, &step_types)?;
        let sfn = r.function(sf);
        if self.function_result(r, sfn) != *state.rt() || agg_function_usable(sfn).is_some() {
            return None;
        }
        let call = agg_function_call(
            &self.env,
            r,
            sf,
            false,
            &self.function_arg_types(r, sfn),
            state.rt().clone(),
        );
        let step: crate::host_aggregate::HostAggregateStep =
            Box::new(move |ctx: &mut HostContext<'_>, st: &Value, a: &[Value]| {
                let mut vals = Vec::with_capacity(1 + a.len());
                vals.push(st.clone());
                vals.extend(a.iter().cloned());
                run_agg_call(&call, ctx, vals)
            });
        let mut result = state.sig_or_none();
        let mut result_rt = state.rt().clone();
        let mut final_fn: Option<crate::host_aggregate::HostAggregateFinal> = None;
        if !d.finalfunc.is_empty() {
            let ff = self.def_function(r, &d.finalfunc, std::slice::from_ref(&state))?;
            let ffn = r.function(ff);
            if agg_function_usable(ffn).is_some() {
                return None;
            }
            let rt = self.function_result(r, ffn);
            let fcall = agg_function_call(
                &self.env,
                r,
                ff,
                true,
                &self.function_arg_types(r, ffn),
                rt.clone(),
            );
            result = match sig_of_resolved(&rt) {
                Some(sig) if ffn.generic.is_none() => sig,
                _ => no_sig(),
            };
            result_rt = rt;
            final_fn = Some(Box::new(move |ctx: &mut HostContext<'_>, st: &Value| {
                run_agg_call(&fcall, ctx, vec![st.clone()])
            }));
        }
        let initial = match &d.initcond {
            Some(text) => Some(self.parse_def_text(&state, text).ok()?),
            None => None,
        };
        Some(HostAggregate::for_definition(
            Arc::clone(d),
            args.iter().map(DefType::sig_or_none).collect(),
            def_rts(&args),
            state.sig_or_none(),
            result,
            result_rt,
            agg_function_cost(sfn),
            step,
            final_fn,
            initial,
        ))
    }

    /// Append the database's aggregates (a preloaded aggregate of the same name and argument types
    /// masks one).
    fn bind_aggregates(&self, r: &mut ExtensionRegistry) {
        let mut aggs = r.aggregates.clone();
        for d in self.aggregates_sorted() {
            let Some(e) = self.bind_aggregate(r, d) else {
                continue;
            };
            let masked = aggs
                .iter()
                .any(|a| a.def.is_none() && a.name == e.name && a.arg_types == e.arg_types);
            if !masked {
                aggs.push(Arc::new(e));
            }
        }
        r.aggregates = aggs;
    }

    /// Append the database's casts: a cast between two signature types to the registered casts (a
    /// pair the preloaded registry already has is left out, D1: the preloaded tier first), one over
    /// a catalog type to the catalog casts. A cast to or from a domain is kept but never applied, as
    /// PostgreSQL ignores one ("cast will be ignored because the source data type is a domain").
    fn bind_casts(&self, r: &mut ExtensionRegistry) {
        let mut add = Vec::new();
        let mut catalog = Vec::new();
        for d in self.casts_sorted() {
            let (Some(src), Some(dst)) = (self.def_type_of(&d.source), self.def_type_of(&d.target))
            else {
                continue;
            };
            if src.b.domain.is_some() || dst.b.domain.is_some() {
                continue;
            }
            let Some(func) = self.def_function(r, &d.function, std::slice::from_ref(&src)) else {
                continue;
            };
            let f = r.function(func);
            if cast_function_usable(f).is_some() || self.function_result(r, f) != *dst.rt() {
                continue;
            }
            match (src.sig(), dst.sig()) {
                (Some(ssig), Some(dsig)) => {
                    if r.hosts.lookup_cast(&ssig, &dsig).is_some() {
                        continue;
                    }
                    add.push(HostCastEntry {
                        source: ssig,
                        target: dsig,
                        func,
                        context: d.context,
                        src_rt: None,
                        dst_rt: None,
                    });
                }
                _ => catalog.push(HostCastEntry {
                    source: no_sig(),
                    target: no_sig(),
                    func,
                    context: d.context,
                    src_rt: Some(src.rt().clone()),
                    dst_rt: Some(dst.rt().clone()),
                }),
            }
        }
        for c in add {
            r.hosts.add_cast(c);
        }
        r.hosts.catalog_casts = catalog;
    }

    /// Read `text` as a value of definition type `t` (an aggregate's INITCOND): a signature type
    /// as a string literal of the type is read (a host type's input, a built-in type's literal
    /// input), else by the type's input (enum_in, record_in, array_in, range_in), a domain by its
    /// base's. A zone-less timestamptz text reads as UTC, so the state never depends on the session
    /// (PostgreSQL reads an INITCOND in the session's zone at execution).
    pub(crate) fn parse_def_text(&self, t: &DefType, text: &str) -> Result<Value> {
        let zone = crate::timezone::ZoneRef::Fixed(0);
        let iz = InputZone::new(&zone);
        let sig = t.sig().or_else(|| {
            if t.b.domain.is_some() && !t.b.domain_array {
                sig_of_resolved(t.rt())
            } else {
                None
            }
        });
        if let Some(sig) = sig {
            return match (&sig, t.rt()) {
                (SigType::Host(_), ResolvedType::Host(e)) => crate::host_type::parse_host(e, text),
                (SigType::Scalar(s), _) => {
                    let (node, _) = coerce_string_literal(text, *s, Typmod::NONE, &iz)?;
                    rexpr_const_to_value(&node)
                }
                (SigType::Host(_), _) => unreachable!("a host signature type resolves to a host"),
            };
        }
        let dt = t.b.dt.as_ref().expect("a concrete definition type");
        if let crate::types::Type::Range(elem) = dt {
            let crate::types::Type::Scalar(es) = elem.as_ref() else {
                unreachable!("a range's element is a scalar")
            };
            let Some(desc) = crate::range::range_for_element(*es) else {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    format!("an initial condition of type {} is not supported", t.sp),
                ));
            };
            let (node, _) = coerce_string_to_range_expr(text, desc, &iz)?;
            return rexpr_const_to_value(&node);
        }
        coerce_array_element_text(text, &self.resolve_col_type(dt), &iz)
    }
}

/// `s` as a text value, NULL when empty.
fn text_or_null(s: &str) -> Value {
    if s.is_empty() {
        Value::Null
    } else {
        Value::Text(s.to_string())
    }
}

impl Engine {
    /// Generate the rows of the jed_operators, jed_aggregates or jed_casts catalog relation
    /// (introspection.md §5.7–§5.9): one row per definition of the qualified database, in catalog
    /// key order, its definition column a statement that recreates it.
    pub(crate) fn jed_definition_rows(&self, srf: &SrfPlan, meter: &mut Meter) -> Result<Vec<Row>> {
        let Some(snap) = self.snap_for_scope(&srf.introspect_scope) else {
            return Err(EngineError::new(
                SqlState::UndefinedTable,
                format!("database \"{}\" is not attached", srf.introspect_scope),
            ));
        };
        let mut rows: Vec<Row> = Vec::new();
        match srf.kind {
            SrfKind::JedOperators => {
                for d in snap.operators_sorted() {
                    rows.push(vec![
                        Value::Text(d.name.clone()),
                        text_or_null(&d.left),
                        Value::Text(d.right.clone()),
                        Value::Text(d.function.clone()),
                        text_or_null(&d.commutator),
                        text_or_null(&d.negator),
                        Value::Text(d.restrict.class().to_string()),
                        Value::Text(d.create_statement()),
                    ]);
                }
            }
            SrfKind::JedAggregates => {
                for d in snap.aggregates_sorted() {
                    rows.push(vec![
                        Value::Text(d.name.clone()),
                        Value::Text(d.args.join(", ")),
                        Value::Text(d.sfunc.clone()),
                        Value::Text(d.stype.clone()),
                        text_or_null(&d.finalfunc),
                        d.initcond.clone().map_or(Value::Null, Value::Text),
                        Value::Text(d.create_statement()),
                    ]);
                }
            }
            SrfKind::JedCasts => {
                for d in snap.casts_sorted() {
                    rows.push(vec![
                        Value::Text(d.source.clone()),
                        Value::Text(d.target.clone()),
                        Value::Text(d.function.clone()),
                        Value::Text(d.context_word().to_string()),
                        Value::Text(d.create_statement()),
                    ]);
                }
            }
            _ => unreachable!("a definition catalog relation"),
        }
        for _ in &rows {
            meter.checkpoint()?;
            meter.charge(COSTS.generated_row);
        }
        Ok(rows)
    }
}
