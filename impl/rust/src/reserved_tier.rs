//! The reserved component's tier of function and operator registrations (builtin-registration.md §7
//! step 6a): every catalog.toml row — operator, scalar function, aggregate, set-returning and window
//! function — and every name resolved by hand, registered by the generated
//! [`register_catalog_rows`](crate::operators::register_catalog_rows), which a builder's
//! `with_builtins` runs. Resolution reads a statement's registry
//! ([`ExtensionRegistry::reserved_tier`](crate::extension::ExtensionRegistry::reserved_tier)), never
//! a generated table; the tier answers the reserved component's part of each question, the host
//! components' and the database's definitions answering theirs after it (D1). A scalar function row
//! no resolver hook types names its engine kernels (kernels.toml builtin, §7 step 6c item 1),
//! attached to the row here ([`ReservedTier::kernel_at`]) and bound by name
//! (executor/engine_kernel.rs); the other rows' arms are still chosen by their resolvers. Either way
//! a registered row binds the node it bound before, and it is still registered by an internal call
//! (§5 item 4). Each name a dedicated resolver types
//! is registered with its resolver hook (§7 step 6b, kernels.toml `[[resolver_hook]]`,
//! [`register_resolver_hooks`]), so the tier alone answers what owns a call.
//!
//! Like a built-in type's entry (§3.6 item 2), the tier is built once per process and the same tier
//! is registered into every builder, so building an environment does not grow with the catalog. It
//! is immutable once built.

use std::collections::HashMap;
use std::sync::OnceLock;

use crate::executor::{
    FuncKind, ResolvedType, ResolverHook, RowKernel, family_matches, is_array_slot,
    is_element_slot, is_ordered_set_aggregate_name, is_range_ctor_name, kernel_binder,
    object_agg_classify, register_resolver_hooks, resolved_type_of,
};
use crate::kernels_gen::ENGINE_KERNEL_ROWS;
use crate::operators::{AggregateDesc, OperatorDesc, SetReturningDesc, WindowDesc};
use crate::types::ScalarType;

/// The reserved component's registrations in registration (catalog) order and the indexes
/// resolution reads them through. A registration is held by reference to the generated static rows.
#[derive(Default)]
pub(crate) struct ReservedTier {
    pub(crate) operators: Vec<&'static OperatorDesc>,
    pub(crate) aggregates: Vec<&'static AggregateDesc>,
    pub(crate) set_returning: Vec<&'static SetReturningDesc>,
    pub(crate) windows: Vec<&'static WindowDesc>,
    /// The names resolved by hand (catalog.toml `hand_resolved_functions`), in registration order;
    /// `names` holds their flags.
    pub(crate) hand_resolved: Vec<&'static str>,

    /// The `kind = "function"` rows by name, every row with a symbol by it, every row by name, every
    /// row by kind; each list in registration order.
    functions: HashMap<&'static str, Vec<&'static OperatorDesc>>,
    by_symbol: HashMap<&'static str, Vec<&'static OperatorDesc>>,
    by_name: HashMap<&'static str, Vec<&'static OperatorDesc>>,
    by_kind: HashMap<&'static str, Vec<&'static OperatorDesc>>,
    /// The aggregate and window rows by their call name, the lower-cased surface: catalog surfaces
    /// are authored in uppercase (`COUNT`), and a function name (already folded, grammar.md §3)
    /// names one only as its lowercase spelling — `count` resolves, a quoted `"COUNT"` does not
    /// (PostgreSQL's rule). The set-returning rows by name.
    aggregates_named: HashMap<String, Vec<&'static AggregateDesc>>,
    windows_named: HashMap<String, Vec<&'static WindowDesc>>,
    set_returning_named: HashMap<&'static str, Vec<&'static SetReturningDesc>>,
    /// Each registered name's per-name facts.
    names: HashMap<&'static str, ReservedName>,
    /// The resolver hook each name is registered with, for a call in an expression and in FROM
    /// (builtin-registration.md §7 step 6b, [`register_resolver_hooks`]).
    scalar_hooks: HashMap<&'static str, ResolverHook>,
    set_hooks: HashMap<&'static str, ResolverHook>,
    /// The engine kernels implementing each operator row (kernels.toml builtin), parallel to
    /// `operators`; empty for a row a resolver hook types
    /// ([`attach_row_kernels`](Self::attach_row_kernels)).
    row_kernels: Vec<Vec<RowKernel>>,
}

/// What the reserved tier registers under one name.
#[derive(Clone, Copy, Default)]
pub(crate) struct ReservedName {
    /// A `kind = "function"` row.
    scalar: bool,
    /// One of them VARIADIC.
    variadic: bool,
    /// One of them has an anyarray / anyelement slot (the polymorphic array functions).
    array_func: bool,
    /// One of them has an anyrange slot (the polymorphic range functions).
    range_func: bool,
    /// Resolved by hand.
    hand_resolved: bool,
    /// Resolved by hand, returning a set.
    hand_set: bool,
}

/// `rows` grouped by the key `key` admits, each group in row order.
fn group_rows<T: ?Sized, K: std::hash::Hash + Eq>(
    rows: &[&'static T],
    key: impl Fn(&'static T) -> Option<K>,
) -> HashMap<K, Vec<&'static T>> {
    let mut out: HashMap<K, Vec<&'static T>> = HashMap::new();
    for &r in rows {
        if let Some(k) = key(r) {
            out.entry(k).or_default().push(r);
        }
    }
    out
}

impl ReservedTier {
    pub(crate) fn register_operator(&mut self, d: &'static OperatorDesc) {
        self.operators.push(d);
    }

    pub(crate) fn register_aggregate(&mut self, d: &'static AggregateDesc) {
        self.aggregates.push(d);
    }

    pub(crate) fn register_set_returning(&mut self, d: &'static SetReturningDesc) {
        self.set_returning.push(d);
    }

    pub(crate) fn register_window(&mut self, d: &'static WindowDesc) {
        self.windows.push(d);
    }

    /// Register a name resolved by hand; `set` when it returns a set.
    pub(crate) fn register_hand_resolved(&mut self, name: &'static str, set: bool) {
        self.hand_resolved.push(name);
        let n = self.names.entry(name).or_default();
        n.hand_resolved = true;
        n.hand_set = set;
    }

    /// Register `name` with resolver hook `hook`, for a call in FROM when `from` (else in an
    /// expression). A name has at most one hook of each call position.
    pub(crate) fn register_resolver_hook(
        &mut self,
        name: &'static str,
        hook: ResolverHook,
        from: bool,
    ) {
        let into = if from {
            &mut self.set_hooks
        } else {
            &mut self.scalar_hooks
        };
        assert!(
            into.insert(name, hook).is_none(),
            "BUG: function {name} has two resolver hooks"
        );
    }

    /// Build the tier's lookups once its rows are registered.
    fn index(&mut self) {
        self.functions = group_rows(&self.operators, |o| {
            (o.kind == "function").then_some(o.name)
        });
        self.by_symbol = group_rows(&self.operators, |o| o.symbol);
        self.by_name = group_rows(&self.operators, |o| Some(o.name));
        self.by_kind = group_rows(&self.operators, |o| Some(o.kind));
        for o in &self.operators {
            if o.kind != "function" {
                continue;
            }
            let n = self.names.entry(o.name).or_default();
            n.scalar = true;
            n.variadic |= o.variadic;
            for f in o.arg_families {
                n.array_func |= is_array_slot(f) || is_element_slot(f);
                n.range_func |= *f == "anyrange";
            }
        }
        self.aggregates_named =
            group_rows(&self.aggregates, |a| Some(a.surface.to_ascii_lowercase()));
        self.windows_named = group_rows(&self.windows, |w| Some(w.surface.to_ascii_lowercase()));
        self.set_returning_named = group_rows(&self.set_returning, |r| Some(r.name));
    }

    /// Attach each kernel's builtin entries to the rows they name, once, while the process-wide tier
    /// is built: an entry by families to the row of its name with exactly those argument families,
    /// one by types to the row of its name and arity whose families admit them (verify.rb check 28
    /// holds that each type tuple has exactly one kernel).
    fn attach_row_kernels(&mut self) {
        self.row_kernels = self.operators.iter().map(|_| Vec::new()).collect();
        for k in ENGINE_KERNEL_ROWS {
            let bind = kernel_binder(k.name).expect("every catalog kernel has a binder");
            for b in k.builtin {
                let rows = self.by_name.get(b.name).map_or(&[][..], Vec::as_slice);
                for &o in rows {
                    if o.arg_families.len() != b.types.len() {
                        continue;
                    }
                    let i = self.row_index(o).expect("a registered row");
                    if b.families {
                        if o.arg_families == b.types {
                            self.row_kernels[i].push(RowKernel {
                                kernel: k,
                                bind,
                                types: Box::new([]),
                                whole: true,
                            });
                        }
                        continue;
                    }
                    let types: Box<[ScalarType]> = b
                        .types
                        .iter()
                        .map(|t| {
                            ScalarType::from_name(t).unwrap_or_else(|| {
                                panic!("BUG: kernels.toml {} names unknown type {t}", k.name)
                            })
                        })
                        .collect();
                    let admits = o
                        .arg_families
                        .iter()
                        .zip(types.iter())
                        .all(|(f, st)| family_matches(f, &resolved_type_of(*st)));
                    if admits {
                        self.row_kernels[i].push(RowKernel {
                            kernel: k,
                            bind,
                            types,
                            whole: false,
                        });
                    }
                }
            }
        }
    }

    /// The registration position of operator row `desc` in `operators`. The rows are registered in
    /// order from one generated static slice, so a row's position is its offset from the first; the
    /// identity check keeps this exact.
    fn row_index(&self, desc: &'static OperatorDesc) -> Option<usize> {
        let first: &OperatorDesc = self.operators.first()?;
        let at = (desc as *const OperatorDesc as usize)
            .wrapping_sub(first as *const OperatorDesc as usize)
            / std::mem::size_of::<OperatorDesc>();
        match self.operators.get(at) {
            Some(o) if std::ptr::eq(*o, desc) => Some(at),
            _ => self.operators.iter().position(|o| std::ptr::eq(*o, desc)),
        }
    }

    /// The engine kernels attached to operator row `desc`, in kernels.toml order.
    fn row_kernels(&self, desc: &'static OperatorDesc) -> &[RowKernel] {
        match self.row_index(desc) {
            Some(i) => &self.row_kernels[i],
            None => &[],
        }
    }

    /// The engine kernel implementing operator row `desc` at argument types `tys`; `None` when none
    /// does (a row a resolver hook types).
    pub(crate) fn kernel_at(
        &self,
        desc: &'static OperatorDesc,
        tys: &[ResolvedType],
    ) -> Option<&RowKernel> {
        self.row_kernels(desc).iter().find(|rk| rk.implements(tys))
    }

    fn name(&self, name: &str) -> ReservedName {
        self.names.get(name).copied().unwrap_or_default()
    }

    // --- the name questions -----------------------------------------------------------------

    /// Whether `name` (exact) is a registered scalar function (a `kind = "function"` row).
    pub(crate) fn is_scalar_func(&self, name: &str) -> bool {
        self.name(name).scalar
    }

    /// Whether `name` (exact) is a VARIADIC scalar function (array-functions.md §12): a
    /// `kind = "function"` row with `variadic` set (num_nulls, concat, format, …).
    pub(crate) fn is_variadic_func(&self, name: &str) -> bool {
        self.name(name).variadic
    }

    /// Whether `name` (exact) is a polymorphic array function: a `kind = "function"` row whose slots
    /// mention anyarray or anyelement.
    pub(crate) fn is_array_func(&self, name: &str) -> bool {
        self.name(name).array_func
    }

    /// Whether `name` (exact) is a polymorphic range function: a `kind = "function"` row whose slots
    /// mention anyrange (range-functions.md §1).
    pub(crate) fn is_range_func(&self, name: &str) -> bool {
        self.name(name).range_func
    }

    /// Whether catalog.toml lists `name` in `hand_resolved_functions`.
    pub(crate) fn is_hand_resolved(&self, name: &str) -> bool {
        self.name(name).hand_resolved
    }

    /// Whether `name` (exact) is a built-in aggregate: a catalog aggregate's surface, a
    /// hand-resolved object aggregate (`json[b]_object_agg[_unique]`) or an ordered-set aggregate
    /// (`mode`, `percentile_cont`, `percentile_disc`), which fold a set of rows too.
    pub(crate) fn is_aggregate_name(&self, name: &str) -> bool {
        self.aggregates_named.contains_key(name)
            || object_agg_classify(name).is_some()
            || is_ordered_set_aggregate_name(name)
    }

    /// Whether `name` is a built-in window-only function (row_number, …), which requires an `OVER`
    /// clause (42809 without one, window.md §7). The catalog aggregates double as window functions
    /// but are not window rows, so they are valid without `OVER`.
    pub(crate) fn is_window_only_name(&self, name: &str) -> bool {
        self.windows_named.contains_key(name)
    }

    /// Whether `name` is a built-in set-returning function: a `[[set_returning]]` row's name or a
    /// hand-resolved one returning a set (catalog.toml `hand_resolved_set_returning`).
    pub(crate) fn is_set_returning_name(&self, name: &str) -> bool {
        self.set_returning_named.contains_key(name) || self.name(name).hand_set
    }

    /// The kind the reserved tier fixed for `name` (builtin-registration.md D10), from its
    /// registrations: catalog.toml's `[[window]]`, `[[aggregate]]` (and the hand-resolved
    /// `json[b]_object_agg` family and ordered-set aggregates), `[[set_returning]]` and
    /// `hand_resolved_set_returning` names, and, for the scalar kind, its function rows, the range
    /// constructors and `hand_resolved_functions` (extensibility.md §4.2.3). `None` when no
    /// built-in function has the name.
    pub(crate) fn kind(&self, name: &str) -> Option<FuncKind> {
        if self.is_window_only_name(name) {
            Some(FuncKind::Window)
        } else if is_ordered_set_aggregate_name(name) {
            Some(FuncKind::OrderedSet)
        } else if self.is_aggregate_name(name) {
            Some(FuncKind::Aggregate)
        } else if self.is_set_returning_name(name) {
            Some(FuncKind::SetReturning)
        } else if self.is_scalar_func(name)
            || is_range_ctor_name(name)
            || self.is_hand_resolved(name)
        {
            Some(FuncKind::Scalar)
        } else {
            None
        }
    }

    /// The resolver hook registered for `name` in an expression.
    pub(crate) fn scalar_hook(&self, name: &str) -> Option<ResolverHook> {
        self.scalar_hooks.get(name).copied()
    }

    /// The resolver hook registered for `name` in FROM.
    pub(crate) fn set_hook(&self, name: &str) -> Option<ResolverHook> {
        self.set_hooks.get(name).copied()
    }

    // --- the rows ---------------------------------------------------------------------------

    /// The `kind = "function"` rows of `name`, in registration order.
    pub(crate) fn function_rows(&self, name: &str) -> &[&'static OperatorDesc] {
        self.functions.get(name).map_or(&[], Vec::as_slice)
    }

    /// The first `kind = "function"` row of `name` (of arity `arity`, when given).
    pub(crate) fn function_row(
        &self,
        name: &str,
        arity: Option<usize>,
    ) -> Option<&'static OperatorDesc> {
        self.function_rows(name)
            .iter()
            .copied()
            .find(|o| arity.is_none_or(|a| o.arity as usize == a))
    }

    /// The rows spelled `symbol`, in registration order.
    pub(crate) fn symbol_rows(&self, symbol: &str) -> &[&'static OperatorDesc] {
        self.by_symbol.get(symbol).map_or(&[], Vec::as_slice)
    }

    /// The rows of kind `kind`, in registration order.
    pub(crate) fn kind_rows(&self, kind: &str) -> &[&'static OperatorDesc] {
        self.by_kind.get(kind).map_or(&[], Vec::as_slice)
    }

    /// Every row of `name` (all kinds), in registration order.
    pub(crate) fn named_rows(&self, name: &str) -> &[&'static OperatorDesc] {
        self.by_name.get(name).map_or(&[], Vec::as_slice)
    }

    /// The aggregate rows called `name` (a lower-cased surface).
    pub(crate) fn aggregate_rows(&self, name: &str) -> &[&'static AggregateDesc] {
        self.aggregates_named.get(name).map_or(&[], Vec::as_slice)
    }

    /// The window rows called `name` (a lower-cased surface).
    pub(crate) fn window_rows(&self, name: &str) -> &[&'static WindowDesc] {
        self.windows_named.get(name).map_or(&[], Vec::as_slice)
    }

    /// The `[[set_returning]]` rows of `name`.
    pub(crate) fn set_returning_rows(&self, name: &str) -> &[&'static SetReturningDesc] {
        self.set_returning_named
            .get(name)
            .map_or(&[], Vec::as_slice)
    }

    /// The hand-resolved names that return a set, in registration order.
    #[cfg(test)]
    pub(crate) fn hand_resolved_set_names(&self) -> Vec<&'static str> {
        self.hand_resolved
            .iter()
            .copied()
            .filter(|n| self.name(n).hand_set)
            .collect()
    }
}

/// The process-wide reserved tier, built once by the generated registrations.
pub(crate) fn builtin_tier() -> &'static ReservedTier {
    static TIER: OnceLock<ReservedTier> = OnceLock::new();
    TIER.get_or_init(|| {
        let mut t = ReservedTier::default();
        crate::operators::register_catalog_rows(&mut t);
        register_resolver_hooks(&mut t);
        t.index();
        t.attach_row_kernels();
        t
    })
}
