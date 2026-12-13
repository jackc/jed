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
use crate::extension::{ExtensionRegistry, HostFunction};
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
#[derive(Clone, PartialEq, Eq, Debug, Default)]
pub(crate) struct AggDef {
    pub(crate) name: String,
    /// The argument types' spellings (none for an aggregate over `*`).
    pub(crate) args: Vec<String>,
    /// The transition function, taking (stype, args…) and returning stype.
    pub(crate) sfunc: String,
    pub(crate) stype: String,
    /// The final function, taking (stype), or empty for none: the result is then the state.
    pub(crate) finalfunc: String,
    /// The initial state's text (`None`: none, a NULL initial state).
    pub(crate) initcond: Option<String>,
    /// The moving-aggregate implementation's transition, inverse transition (each taking (mstype,
    /// args…) and returning mstype) and state type, all empty for none; `mfinalfunc` its final
    /// function (empty for none) and `minitcond` its initial state's text.
    pub(crate) msfunc: String,
    pub(crate) minvfunc: String,
    pub(crate) mstype: String,
    pub(crate) mfinalfunc: String,
    pub(crate) minitcond: Option<String>,
    /// The combine function, taking (stype, stype) and returning stype, empty for none: recorded
    /// and checked, never called (jed combines no partial states).
    pub(crate) combinefunc: String,
    /// An ordered-set aggregate, name(direct ORDER BY aggregated): `args`' first `num_direct`
    /// entries are its direct arguments, the rest its aggregated ones; `sfunc` takes (stype,
    /// aggregated…) and `finalfunc` (stype, direct…). `hypothetical` marks a hypothetical-set one.
    pub(crate) ordered_set: bool,
    pub(crate) num_direct: usize,
    pub(crate) hypothetical: bool,
    /// FINALFUNC_EXTRA: `finalfunc` also takes the aggregated arguments (every argument of a plain
    /// aggregate), passed as NULLs — (stype, args…).
    pub(crate) final_extra: bool,
    /// The engine aggregate kernel computing the whole aggregate (CREATE AGGREGATE … (KERNEL =
    /// 'k'), builtin-registration.md §8 item 12 (a)), empty for none. A kernel aggregate has no
    /// other attribute: `sfunc` and `stype` are empty, and its result is the kernel's.
    pub(crate) kernel: String,
}

impl AggDef {
    pub(crate) fn key(&self) -> String {
        func_def_key(&self.name, &self.args)
    }

    pub(crate) fn display(&self) -> String {
        format!("{}({})", self.name, self.arg_list())
    }

    /// The argument types spelled for a message or a statement, `*` for an aggregate of none, and
    /// an ordered-set aggregate's as PostgreSQL does: "direct ORDER BY aggregated", or "ORDER BY
    /// aggregated" without direct ones.
    pub(crate) fn arg_list(&self) -> String {
        if self.args.is_empty() {
            return "*".to_string();
        }
        if self.ordered_set {
            let agg = format!("ORDER BY {}", self.args[self.num_direct..].join(", "));
            if self.num_direct == 0 {
                return agg;
            }
            return format!("{} {agg}", self.args[..self.num_direct].join(", "));
        }
        self.args.join(", ")
    }

    /// The aggregate's function kind (D10).
    pub(crate) fn kind(&self) -> FuncKind {
        if self.ordered_set {
            FuncKind::OrderedSet
        } else {
            FuncKind::Aggregate
        }
    }

    /// What the final function takes: the state, then the direct arguments of an ordered-set
    /// aggregate, or with FINALFUNC_EXTRA every argument.
    pub(crate) fn final_args(&self, state: &DefType, args: &[DefType]) -> Vec<DefType> {
        let mut out = vec![state.clone()];
        if self.final_extra {
            out.extend(args.iter().cloned());
        } else if self.ordered_set {
            out.extend(args[..self.num_direct].iter().cloned());
        }
        out
    }

    /// How many NULLs follow the state and the direct arguments in a call of the final function
    /// (FINALFUNC_EXTRA's aggregated arguments).
    pub(crate) fn final_extras(&self) -> usize {
        if self.final_extra {
            self.args.len() - self.num_direct
        } else {
            0
        }
    }

    /// A CREATE AGGREGATE statement that recreates the definition (jed_aggregates' definition
    /// column, introspection.md §5.8).
    pub(crate) fn create_statement(&self) -> String {
        let quote = |s: &str| format!("'{}'", s.replace('\'', "''"));
        if !self.kernel.is_empty() {
            return format!(
                "CREATE AGGREGATE {}({}) (KERNEL = {})",
                self.name,
                self.arg_list(),
                quote(&self.kernel)
            );
        }
        let mut b = format!(
            "CREATE AGGREGATE {}({}) (SFUNC = {}, STYPE = {}",
            self.name,
            self.arg_list(),
            self.sfunc,
            self.stype
        );
        if !self.finalfunc.is_empty() {
            b.push_str(&format!(", FINALFUNC = {}", self.finalfunc));
        }
        if self.final_extra {
            b.push_str(", FINALFUNC_EXTRA");
        }
        if !self.combinefunc.is_empty() {
            b.push_str(&format!(", COMBINEFUNC = {}", self.combinefunc));
        }
        if let Some(ic) = &self.initcond {
            b.push_str(&format!(", INITCOND = {}", quote(ic)));
        }
        if !self.msfunc.is_empty() {
            b.push_str(&format!(
                ", MSFUNC = {}, MINVFUNC = {}, MSTYPE = {}",
                self.msfunc, self.minvfunc, self.mstype
            ));
            if !self.mfinalfunc.is_empty() {
                b.push_str(&format!(", MFINALFUNC = {}", self.mfinalfunc));
            }
            if let Some(ic) = &self.minitcond {
                b.push_str(&format!(", MINITCOND = {}", quote(ic)));
            }
        }
        if self.hypothetical {
            b.push_str(", HYPOTHETICAL");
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

    /// Whether the type is a polymorphic pseudo-type.
    pub(crate) fn poly(&self) -> bool {
        self.b.pseudo.is_some()
    }

    /// The type's signature type, or the placeholder for a type that has none.
    fn sig_or_none(&self) -> SigType {
        self.sig().unwrap_or_else(no_sig)
    }

    /// A domain or table row must not match an environment operator on
    /// its underlying value type.
    fn operator_slot(&self) -> GenSlot {
        if self.b.domain.is_some() || self.b.table.is_some() {
            return GenSlot::exact(no_sig());
        }
        self.b.slot()
    }
}

/// Whether two definition types are the same type: a pseudo-type by its spelling, a concrete type
/// by its value type.
pub(crate) fn same_def_type(a: &DefType, b: &DefType) -> bool {
    if a.poly() || b.poly() {
        return a.sp == b.sp;
    }
    a.rt() == b.rt()
}

/// Whether a polymorphic type is among `ts`.
pub(crate) fn any_poly(ts: &[DefType]) -> bool {
    ts.iter().any(DefType::poly)
}

/// `ts` as signature slots (a pseudo-type's polymorphic slot, a concrete type's exact one).
pub(crate) fn def_slots(ts: &[DefType]) -> Vec<GenSlot> {
    ts.iter().map(|t| t.b.slot()).collect()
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

    /// Bind a stored aggregate type spelling: a definition type, or a polymorphic pseudo-type
    /// (anyelement, anyarray, anycompatible, …; not `"any"`), which an aggregate's arguments, state
    /// and result may be (builtin-registration.md §3.4 item 3). `None` when it does not resolve.
    pub(crate) fn agg_type_of(&self, text: &str) -> Option<DefType> {
        let b = self.func_type(text).ok()?;
        if b.pseudo == Some(GenSlotKind::Any) {
            return None;
        }
        Some(DefType {
            sp: text.to_string(),
            b,
        })
    }

    /// Bind a stored type spelling of a kernel aggregate's argument: a definition type or any
    /// pseudo-type, `"any"` included (an aggregate kernel's slot may name it: any_count). `None`
    /// when it does not resolve.
    pub(crate) fn kernel_agg_type_of(&self, text: &str) -> Option<DefType> {
        let b = self.func_type(text).ok()?;
        Some(DefType {
            sp: text.to_string(),
            b,
        })
    }

    /// [`agg_type_of`](Self::agg_type_of) over a list (`None` when one does not resolve).
    pub(crate) fn agg_types_of(&self, texts: &[String]) -> Option<Vec<DefType>> {
        texts.iter().map(|t| self.agg_type_of(t)).collect()
    }

    /// Resolve a declared type of an aggregate (an argument or a state type): a definition type, or
    /// a polymorphic pseudo-type; `"any"` is 0A000.
    pub(crate) fn declared_agg_type(&self, decl: &crate::ast::FuncParamDecl) -> Result<DefType> {
        let sp = self
            .func_type_spelling(&decl.type_name, decl.array)
            .map_err(|e| e.with_position(decl.type_pos.0))?;
        match self.agg_type_of(&sp) {
            Some(t) => Ok(t),
            None => Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!("an aggregate over pseudo-type {sp} is not supported"),
            )
            .with_position(decl.type_pos.0)),
        }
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
        self.def_function_where(r, name, ts, HostFunction::scalar)
    }

    /// [`def_function`](Self::def_function) over the functions `keep` admits: the scalar ones, or
    /// another kind.
    pub(crate) fn def_function_where(
        &self,
        r: &ExtensionRegistry,
        name: &str,
        ts: &[DefType],
        keep: fn(&HostFunction) -> bool,
    ) -> Option<usize> {
        let sigs: Vec<Option<SigType>> = ts.iter().map(DefType::sig).collect();
        let plain = sigs.iter().all(Option::is_some);
        let poly = any_poly(ts);
        for &i in r.functions_named(name) {
            let f = r.function(i);
            if !keep(f) {
                continue;
            }
            match &f.def {
                None => {
                    // A polymorphic signature names a preloaded generic function by its slots'
                    // spellings.
                    if poly
                        && let Some(g) = &f.generic
                        && g.slots.len() == ts.len()
                        && g.slots
                            .iter()
                            .zip(ts)
                            .all(|(sl, t)| sl.name() == t.b.slot().name())
                    {
                        return Some(i);
                    }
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

    /// Function `f`'s result type and its spelling for a message ([`function_result`]; a generic
    /// preloaded function's is no type).
    ///
    /// [`function_result`]: Self::function_result
    pub(crate) fn function_result_sp(
        &self,
        r: &ExtensionRegistry,
        f: &HostFunction,
    ) -> (ResolvedType, String) {
        if let Some(d) = &f.def {
            if let Some(t) = self.def_type_of(&d.result) {
                return (t.b.rt, d.result.clone());
            }
            if f.generic.is_some() {
                return (ResolvedType::Null, d.result.clone());
            }
        }
        if f.generic.is_some() {
            return (ResolvedType::Null, String::new());
        }
        (sig_resolved(r, &f.result), f.result.canonical_name())
    }

    /// Function `f`'s declared result as a type spelling: a definition's stored one, a preloaded
    /// generic function's rule (a pseudo-type or a type), a preloaded function's type.
    pub(crate) fn function_result_spelling(&self, f: &HostFunction) -> String {
        if let Some(d) = &f.def {
            return d.result.clone();
        }
        if let Some(g) = &f.generic
            && matches!(g.rule, GenResultRule::Poly(_) | GenResultRule::Fixed(_))
        {
            return crate::host_aggregate::agg_rule_name(&g.rule);
        }
        f.result.canonical_name()
    }

    /// Whether function `f` returns type `t`: by spelling for a polymorphic `t`, else by value
    /// type (a generic function's result is no concrete type).
    pub(crate) fn function_returns(
        &self,
        r: &ExtensionRegistry,
        f: &HostFunction,
        t: &DefType,
    ) -> bool {
        if t.poly() {
            return self.function_result_spelling(f) == t.sp;
        }
        if f.def.is_none() && f.generic.is_some() {
            return false;
        }
        if let Some(d) = &f.def
            && self.def_type_of(&d.result).is_none()
        {
            return false;
        }
        self.function_result(r, f) == *t.rt()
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
/// `right`): a database's operator by its types' spellings, a preloaded one by its declared
/// slots. `left` is ignored for a prefix operator.
pub(crate) fn operator_index(
    ops: &[HostOperatorEntry],
    symbol: &str,
    left: Option<&DefType>,
    right: &DefType,
    prefix: bool,
) -> Option<usize> {
    let ls = left.map(DefType::operator_slot);
    let rs = right.operator_slot();
    ops.iter().position(|o| {
        if o.symbol != symbol || o.prefix != prefix {
            return false;
        }
        if let Some(d) = &o.def {
            return (prefix || left.is_some_and(|l| d.left == l.sp)) && d.right == right.sp;
        }
        (prefix || ls.as_ref() == Some(&o.left)) && o.right == rs
    })
}

/// Why function `f` cannot be one of an aggregate's functions (transition, final, moving, inverse),
/// or `None`: the aggregate calls it per row outside a call node, so not with a prepare hook.
/// Strictness and volatility are PostgreSQL's: a non-strict function sees NULLs, and a stable or
/// volatile one reads its session inputs as in a call (builtin-registration.md §3.4 item 3).
pub(crate) fn agg_function_usable(f: &HostFunction) -> Option<&'static str> {
    if f.prepare.is_some() {
        Some("it has a prepare hook")
    } else {
        None
    }
}

/// Why function `f` cannot back a cast, or `None` (`register_cast`'s rules): a cast is applied
/// where no call is resolved, so no prepare hook. A function naming an engine kernel backs one
/// (builtin-registration.md §3.5 item 3): its per-value calls run the kernel's node.
pub(crate) fn cast_function_usable(f: &HostFunction) -> Option<&'static str> {
    if f.prepare.is_some() {
        Some("it has a prepare hook, which cannot back a cast")
    } else {
        None
    }
}

/// A call of a database aggregate's transition or final function over one row's values, under the
/// aggregate's context (its meter, and the session, statement and input collation it reads).
type AggFnCall = Arc<dyn Fn(&mut HostContext<'_>, Vec<Value>) -> Result<Value> + Send + Sync>;

/// Function `id` of `r` as an aggregate's step or final, called under the aggregate's context and
/// charged as a call of it in SQL is: a callback's declared cost (a final's here; a step's is the
/// aggregate's cost, which the fold charges) and size-scaled cost, its kernel under a context of its
/// own volatility reading the aggregate context's session, and its result checked against its type
/// (`args` and `result`: the types a definition over a database type, or a polymorphic aggregate's
/// call, binds); an engine kernel's built-in node over the values as column references, charging
/// what it charges, under the statement's session (a stable kernel reads its time zone and clock),
/// or, with none, a handle over `env` alone.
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
        let host_result = if f.result.is_host() {
            r.sig_entry(&f.result)
        } else {
            None
        };
        let env = env.clone();
        return Arc::new(move |actx: &mut HostContext<'_>, vals: Vec<Value>| {
            // The kernel's node over the values as column references (a node is not shared across
            // threads, so each call binds its own).
            let cols = (0..vals.len()).map(RExpr::Column).collect();
            let node = engine_kernel_node_of(
                &f,
                id,
                &f.name,
                host_result.clone(),
                cols,
                HostCallRole::Named,
            );
            let (exec, rng, _, m) = actx.agg_call_parts();
            let mut scratch = Meter::new();
            let m = match m {
                Some(m) => m,
                None => &mut scratch,
            };
            if let (Some(exec), Some(rng)) = (exec, rng) {
                let ev = EvalEnv {
                    exec,
                    params: &[],
                    outer: &[],
                    rng,
                    ctes: CteCtx::empty(),
                    host_batch: None,
                };
                return node.eval(&vals, &ev, m);
            }
            let mut exec = Engine::new();
            exec.set_environment(env.clone());
            let rng = exec.session.statement_rng();
            let ev = EvalEnv {
                exec: &exec,
                params: &[],
                outer: &[],
                rng: &rng,
                ctes: CteCtx::empty(),
                host_batch: None,
            };
            node.eval(&vals, &ev, m)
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
    Arc::new(move |actx: &mut HostContext<'_>, mut vals: Vec<Value>| {
        let (exec, rng, coll, m) = actx.agg_call_parts();
        let mut scratch = Meter::new();
        let m = match m {
            Some(m) => m,
            None => &mut scratch,
        };
        if final_fn {
            m.charge(f.cost);
            m.checkpoint()?;
        }
        f.charge_size(m, &vals)?;
        let out = {
            let call = HostCallView::of(&f, info.as_ref());
            let mut ctx = HostContext::for_func(&f, exec, rng, Some(&mut *m), coll, call);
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

/// A database aggregate's step calling `call` over (state, args…).
fn agg_step(call: AggFnCall) -> crate::host_aggregate::HostAggregateStep {
    Box::new(move |ctx: &mut HostContext<'_>, st: &Value, a: &[Value]| {
        let mut vals = Vec::with_capacity(1 + a.len());
        vals.push(st.clone());
        vals.extend(a.iter().cloned());
        call(ctx, vals)
    })
}

/// A definition's final function call `call` as an aggregate's final: final(state) for a plain
/// aggregate, or an ordered-set one's final(state, direct…); `extras` NULLs follow
/// (FINALFUNC_EXTRA's aggregated arguments, PostgreSQL passes them as NULLs).
fn sql_final(
    ordered_set: bool,
    extras: usize,
    call: AggFnCall,
) -> (
    Option<crate::host_aggregate::HostAggregateFinal>,
    Option<crate::host_aggregate::HostOrderedSetFinal>,
) {
    let vals = move |st: &Value, direct: &[Value]| {
        let mut out = Vec::with_capacity(1 + direct.len() + extras);
        out.push(st.clone());
        out.extend(direct.iter().cloned());
        out.extend(std::iter::repeat_n(Value::Null, extras));
        out
    };
    if ordered_set {
        return (
            None,
            Some(Box::new(
                move |ctx: &mut HostContext<'_>, st: &Value, direct: &[Value]| {
                    call(ctx, vals(st, direct))
                },
            )),
        );
    }
    (
        Some(Box::new(move |ctx: &mut HostContext<'_>, st: &Value| {
            call(ctx, vals(st, &[]))
        })),
        None,
    )
}

/// What the fold charges per step of transition function `f`: a callback's declared cost; an
/// engine kernel's arm charges its own.
fn agg_function_cost(f: &HostFunction) -> i64 {
    if f.ekernel.is_some() { 0 } else { f.cost }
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
                left: left
                    .as_ref()
                    .map_or_else(|| GenSlot::exact(no_sig()), DefType::operator_slot),
                right: right.operator_slot(),
                func,
                commutator: None,
                negator: None,
                selectivity: d.restrict,
                prefix: d.prefix(),
                def: Some(Arc::clone(d)),
                component: 0,
                reserved: false,
                closed: false,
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
        r.hosts.set_operators(ops);
    }

    /// The registry entry of aggregate `d` over `r`'s functions; `None` when its types or
    /// functions are not all available.
    pub(crate) fn bind_aggregate(
        &self,
        r: &ExtensionRegistry,
        d: &Arc<AggDef>,
    ) -> Option<HostAggregate> {
        if !d.kernel.is_empty() {
            return self.bind_kernel_aggregate(r, d);
        }
        let args = self.agg_types_of(&d.args)?;
        let st = self.agg_type_of(&d.stype)?;
        if any_poly(&args) || st.poly() {
            return self.bind_generic_aggregate(r, d, args, st);
        }
        let mut e = self.bind_agg_impl(
            r,
            d,
            &args,
            &d.sfunc,
            "",
            &d.stype,
            &d.finalfunc,
            d.initcond.as_deref(),
        )?;
        if !d.msfunc.is_empty() {
            let m = self.bind_agg_impl(
                r,
                d,
                &args,
                &d.msfunc,
                &d.minvfunc,
                &d.mstype,
                &d.mfinalfunc,
                d.minitcond.as_deref(),
            )?;
            if m.result_rt != e.result_rt {
                return None;
            }
            e.volatility = crate::host_aggregate::max_volatility(e.volatility, m.volatility);
            e.moving = Some(Arc::new(m));
        }
        e.combine = d.combinefunc.clone();
        Some(e)
    }

    /// Bind aggregate `d`, which names an engine aggregate kernel, as the registration
    /// `HostAggregate::engine_kernel(d.name, d.args, the kernel's result, d.kernel)` binds: the
    /// kernel's accumulator and facts. `None` when an argument type no longer resolves to one the
    /// kernel's contract admits (a host type the environment lacks), or the kernel is gone.
    fn bind_kernel_aggregate(
        &self,
        r: &ExtensionRegistry,
        d: &Arc<AggDef>,
    ) -> Option<HostAggregate> {
        for a in &d.args {
            self.kernel_agg_type_of(a)?;
        }
        let k = crate::host_aggregate::engine_aggregate_kernel(
            &format!("aggregate {}", d.name),
            &d.kernel,
        )
        .ok()?;
        let args: Vec<crate::host_type::DeclaredType> = d
            .args
            .iter()
            .map(|a| crate::host_type::DeclaredType::Named(a.clone()))
            .collect();
        let mut e = HostAggregate::engine_kernel(
            d.name.clone(),
            args,
            crate::host_type::DeclaredType::Named(
                crate::host_aggregate::engine_aggregate_result_name(k),
            ),
            d.kernel.clone(),
        );
        r.resolve_engine_aggregate(&mut e, &d.kernel).ok()?;
        e.def = Some(Arc::clone(d));
        Some(e)
    }

    /// One implementation of aggregate `d`: the plain one (`sfunc`, `stype`, `final`, `init`) or,
    /// with an inverse transition `inv`, the moving one. Its strictness is its functions' own, its
    /// volatility the most volatile of theirs.
    #[allow(clippy::too_many_arguments)]
    fn bind_agg_impl(
        &self,
        r: &ExtensionRegistry,
        d: &Arc<AggDef>,
        args: &[DefType],
        sfunc: &str,
        inv: &str,
        stype: &str,
        final_name: &str,
        init: Option<&str>,
    ) -> Option<HostAggregate> {
        let state = self.def_type_of(stype)?;
        let mut step_types = vec![state.clone()];
        step_types.extend(args[d.num_direct..].iter().cloned());
        let step = |name: &str| -> Option<(&HostFunction, AggFnCall)> {
            let f = self.def_function(r, name, &step_types)?;
            let func = r.function(f);
            if self.function_result(r, func) != *state.rt() || agg_function_usable(func).is_some() {
                return None;
            }
            let call = agg_function_call(
                &self.env,
                r,
                f,
                false,
                &self.function_arg_types(r, func),
                state.rt().clone(),
            );
            Some((func, call))
        };
        let (sfn, call) = step(sfunc)?;
        let mut result = state.sig_or_none();
        let mut result_rt = state.rt().clone();
        let mut final_fn: Option<crate::host_aggregate::HostAggregateFinal> = None;
        let mut os_final: Option<crate::host_aggregate::HostOrderedSetFinal> = None;
        let mut final_strict = true;
        let mut volatility = sfn.volatility;
        if !final_name.is_empty() {
            // A moving final takes the state only.
            let final_args = if inv.is_empty() {
                d.final_args(&state, args)
            } else {
                vec![state.clone()]
            };
            let ff = self.def_function(r, final_name, &final_args)?;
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
            let extras = if inv.is_empty() { d.final_extras() } else { 0 };
            (final_fn, os_final) = sql_final(d.ordered_set, extras, fcall);
            final_strict = ffn.strict;
            volatility = crate::host_aggregate::max_volatility(volatility, ffn.volatility);
        }
        let initial = match init {
            Some(text) => Some(self.parse_def_text(&state, text).ok()?),
            None => None,
        };
        let mut e = HostAggregate::for_definition(
            Arc::clone(d),
            args.iter().map(DefType::sig_or_none).collect(),
            args.iter().map(|a| a.rt().clone()).collect(),
            state.sig_or_none(),
            result,
            result_rt,
            agg_function_cost(sfn),
            agg_step(call),
            final_fn,
            initial,
        );
        e.step_strict = sfn.strict;
        e.final_strict = final_strict;
        e.keeps_inputs = sfn.keeps_inputs;
        e.set_ordered_set(d.ordered_set, d.num_direct, d.hypothetical, os_final);
        if !inv.is_empty() {
            let (ifn, icall) = step(inv)?;
            if ifn.strict != sfn.strict {
                return None;
            }
            e.set_inverse(agg_step(icall), ifn.strict);
            volatility = crate::host_aggregate::max_volatility(volatility, ifn.volatility);
        }
        e.volatility = volatility;
        Some(e)
    }

    /// Bind a polymorphic aggregate `d` (builtin-registration.md §3.4 item 3): its argument slots
    /// and its state and result rules make the generic signatures a call binds through, as a
    /// polymorphic host aggregate's do, and the per-call bind builds the call's step, final and
    /// initial state over the bound types. A polymorphic aggregate has no moving implementation.
    fn bind_generic_aggregate(
        &self,
        r: &ExtensionRegistry,
        d: &Arc<AggDef>,
        args: Vec<DefType>,
        state: DefType,
    ) -> Option<HostAggregate> {
        if !d.msfunc.is_empty() {
            return None;
        }
        let slots = def_slots(&args);
        let rule = |t: &DefType| -> Option<GenResultRule> {
            if !t.poly() {
                return Some(GenResultRule::Fixed(t.b.slot()));
            }
            crate::executor::parse_host_result(
                &r.hosts,
                &d.name,
                &crate::host_type::DeclaredType::Named(t.sp.clone()),
                &slots,
            )
            .ok()
        };
        let st_rule = rule(&state)?;
        let nd = d.num_direct;
        let mut step_types = vec![state.clone()];
        step_types.extend(args[nd..].iter().cloned());
        let sf = self.def_function(r, &d.sfunc, &step_types)?;
        let sfn = r.function(sf);
        if !self.function_returns(r, sfn, &state) || agg_function_usable(sfn).is_some() {
            return None;
        }
        let mut res_rule = st_rule.clone();
        let mut ff: Option<usize> = None;
        let mut final_strict = true;
        let mut volatility = sfn.volatility;
        if !d.finalfunc.is_empty() {
            let f = self.def_function(r, &d.finalfunc, &d.final_args(&state, &args))?;
            let ffn = r.function(f);
            if agg_function_usable(ffn).is_some() {
                return None;
            }
            let res = self.agg_type_of(&self.function_result_spelling(ffn))?;
            res_rule = rule(&res)?;
            final_strict = ffn.strict;
            volatility = crate::host_aggregate::max_volatility(volatility, ffn.volatility);
            ff = Some(f);
        }
        let env = self.env.clone();
        let reg = r.clone();
        let initcond = d.initcond.clone();
        let (ordered_set, final_extra, extras) = (d.ordered_set, d.final_extra, d.final_extras());
        let bind: crate::host_aggregate::SqlAggBind = Box::new(
            move |ctys: &[ResolvedType], st: &ResolvedType, result: &ResolvedType| {
                let mut step_args = vec![st.clone()];
                step_args.extend(ctys[nd..].iter().cloned());
                let call = agg_function_call(&env, &reg, sf, false, &step_args, st.clone());
                let (final_fn, os_final) = match ff {
                    Some(f) => {
                        let mut fargs = vec![st.clone()];
                        if final_extra {
                            fargs.extend(ctys.iter().cloned());
                        } else if ordered_set {
                            fargs.extend(ctys[..nd].iter().cloned());
                        }
                        sql_final(
                            ordered_set,
                            extras,
                            agg_function_call(&env, &reg, f, true, &fargs, result.clone()),
                        )
                    }
                    None => (None, None),
                };
                // PostgreSQL reads a polymorphic state's initial condition at run time, as the
                // bound type.
                let initial = match &initcond {
                    Some(text) => Some(parse_resolved_text(st, text)?),
                    None => None,
                };
                Ok(crate::host_aggregate::SqlAggFns {
                    step: agg_step(call),
                    final_fn,
                    os_final,
                    initial,
                })
            },
        );
        let mut e = HostAggregate::for_generic_definition(
            Arc::clone(d),
            GenericSig {
                slots: slots.clone(),
                rule: res_rule,
                aggregate_kernel: None,
            },
            GenericSig {
                slots,
                rule: st_rule,
                aggregate_kernel: None,
            },
            agg_function_cost(sfn),
            bind,
        );
        e.step_strict = sfn.strict;
        e.final_strict = final_strict;
        e.volatility = volatility;
        e.keeps_inputs = sfn.keeps_inputs;
        e.combine = d.combinefunc.clone();
        e.set_ordered_set(d.ordered_set, d.num_direct, d.hypothetical, None);
        Some(e)
    }

    /// Append the database's aggregates (a preloaded aggregate of the same name and argument types
    /// masks one).
    fn bind_aggregates(&self, r: &mut ExtensionRegistry) {
        let mut aggs = r.aggregates.clone();
        for d in self.aggregates_sorted() {
            let Some(e) = self.bind_aggregate(r, d) else {
                continue;
            };
            let masked = aggs.iter().any(|a| {
                a.def.is_none()
                    && a.gen_sig.is_none()
                    && a.name == e.name
                    && a.arg_types == e.arg_types
            });
            if !masked {
                aggs.push(Arc::new(e));
            }
        }
        r.set_aggregates(aggs);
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
            if super::opdef_ddl::builtin_cast_type(&src)
                && super::opdef_ddl::builtin_cast_type(&dst)
            {
                // A cast between two of jed's types, which CREATE CAST refuses (cast ownership, D1,
                // 42501), in a file written before the rule: kept and never applied.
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
                        cost: crate::host_type::DEFAULT_COERCION_COST as u32,
                        src_rt: None,
                        dst_rt: None,
                    });
                }
                _ => catalog.push(HostCastEntry {
                    source: no_sig(),
                    target: no_sig(),
                    func,
                    context: d.context,
                    cost: crate::host_type::DEFAULT_COERCION_COST as u32,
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
            let Some(desc) = crate::range::RangeElem::of_type(elem).map(|e| e.desc()) else {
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
                        Value::Text(d.arg_list()),
                        text_or_null(&d.sfunc),
                        text_or_null(&d.stype),
                        text_or_null(&d.finalfunc),
                        d.initcond.clone().map_or(Value::Null, Value::Text),
                        text_or_null(&d.kernel),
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

/// Read `text` as a value of type `t` (a polymorphic aggregate's initial condition, read at a call
/// as its bound state type): a scalar, host or enum type, or an array of one; 0A000 for another
/// type.
fn parse_resolved_text(t: &ResolvedType, text: &str) -> Result<Value> {
    let zone = crate::timezone::ZoneRef::Fixed(0);
    let iz = InputZone::new(&zone);
    if let Some(sig) = sig_of_resolved(t) {
        return match (&sig, t) {
            (SigType::Host(_), ResolvedType::Host(e)) => crate::host_type::parse_host(e, text),
            (SigType::Scalar(s), _) => {
                let (node, _) = coerce_string_literal(text, *s, Typmod::NONE, &iz)?;
                rexpr_const_to_value(&node)
            }
            (SigType::Host(_), _) => unreachable!("a host signature type resolves to a host"),
        };
    }
    match plain_col_type(t) {
        Some(ct) => coerce_array_element_text(text, &ct, &iz),
        None => Err(EngineError::new(
            SqlState::FeatureNotSupported,
            format!(
                "an initial condition of type {} is not supported",
                t.type_name()
            ),
        )),
    }
}

/// `t` as a column type when `t` is a scalar, host or enum type, or an array of one.
fn plain_col_type(t: &ResolvedType) -> Option<ColType> {
    match t {
        ResolvedType::Array(e) => {
            let ec = plain_col_type(e)?;
            if matches!(ec, ColType::Array(_)) {
                return None;
            }
            Some(ColType::Array(Box::new(ec)))
        }
        ResolvedType::Host(h) => Some(ColType::Host(crate::host_type::HostUse::of(h.clone()))),
        ResolvedType::Enum(e) => Some(ColType::Enum(e.clone())),
        _ => resolved_to_scalar(t).map(ColType::of_scalar),
    }
}
