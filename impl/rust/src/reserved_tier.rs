//! The reserved component's tier of function and operator registrations (builtin-registration.md §7
//! step 6a): every catalog.toml row — operator, scalar function, aggregate, set-returning and window
//! function — and every name resolved by hand, registered by the generated
//! [`register_catalog_rows`](crate::operators::register_catalog_rows), which a builder's
//! `with_builtins` runs. Resolution reads a statement's registry
//! ([`ExtensionRegistry::reserved_tier`](crate::extension::ExtensionRegistry::reserved_tier)), never
//! a generated table; the tier answers the reserved component's part of each question, the host
//! components' and the database's definitions answering theirs after it (D1). Every operator row,
//! every scalar function row no resolver hook types, every window row and every aggregate row names
//! its engine kernels (kernels.toml builtin, §7 step 6c item 1 (a)–(c)), attached to the row here
//! ([`ReservedTier::kernel_at`], [`ReservedTier::window_kernel_at`],
//! [`ReservedTier::aggregate_kernel_at`]) and bound by name
//! (executor/engine_kernel.rs), as are the hand-resolved aggregates' kernels
//! ([`ReservedTier::hand_aggregate_kernel`]); the hooked rows' arms are still chosen by their
//! resolvers. Either way a registered row binds the node or plan it bound before, and it is still
//! registered by an internal call (§5 item 4). Each name a dedicated resolver types
//! is registered with its resolver hook (§7 step 6b, kernels.toml `[[resolver_hook]]`,
//! [`register_resolver_hooks`]), so the tier alone answers what owns a call. The operator rows with
//! a symbol also register through the public path, once per type tuple, and every built-in operator
//! resolves through the operator matcher over those registrations (§7 step 6c item 3,
//! executor/reserved_operators.rs). The aggregate rows register through the public path too, once
//! per argument type tuple ([`ReservedTier::aggregate_entries`]), and every built-in aggregate
//! resolves through the aggregate matcher over those registrations and the host aggregates
//! (executor/resolve_agg.rs, `resolve_aggregate_call`).
//!
//! Like a built-in type's entry (§3.6 item 2), the tier is built once per process and the same tier
//! is registered into every builder, so building an environment does not grow with the catalog. It
//! is immutable once built.

use crate::executor::{builtin_sig_resolved, kernel_type_named};
use crate::host_type::SigType;
use std::collections::HashMap;
use std::sync::{Arc, OnceLock, RwLock};

use crate::executor::HostCallForm;
use crate::executor::{
    AggregateKernel, FuncKind, KernelArgSlot, ResolvedType, ResolverHook, RowKernel, WindowKernel,
    is_array_slot, is_element_slot, is_ordered_set_aggregate_name, is_range_ctor_name,
    kernel_binder, polymorphic_slot_kind, register_resolver_hooks, slot_matches,
    window_kernel_plan,
};
use crate::extension::{ExtensionRegistry, HostFunction};
use crate::host_aggregate::HostAggregate;
use crate::kernels_gen::{
    ENGINE_KERNEL_ROWS, EngineKernelRow, RESERVED_AGGREGATE_ROWS, RESERVED_FUNCTION_ROWS,
    RESERVED_SET_FUNCTION_ROWS,
};
use crate::operators::{AggregateDesc, OperatorDesc, SetReturningDesc, WindowDesc};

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

    /// The `kind = "function"` rows by name, every row with a symbol by it, every row by name; each
    /// list in registration order.
    functions: HashMap<&'static str, Vec<&'static OperatorDesc>>,
    by_symbol: HashMap<&'static str, Vec<&'static OperatorDesc>>,
    by_name: HashMap<&'static str, Vec<&'static OperatorDesc>>,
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
    /// The window kernels implementing each window row's call forms (kernels.toml builtin), parallel
    /// to `windows` ([`attach_window_kernel`](Self::attach_window_kernel); builtin-registration.md
    /// §7 step 6c item 1 (c)).
    window_kernels: Vec<Vec<WindowKernel>>,
    /// The aggregate kernels implementing each aggregate row (kernels.toml builtin), parallel to
    /// `aggregates`: one whole-row kernel, or one per exact argument type
    /// ([`attach_aggregate_kernel`](Self::attach_aggregate_kernel); builtin-registration.md §7 step
    /// 6c item 1 (c)).
    aggregate_kernels: Vec<Vec<AggregateKernel>>,
    /// The aggregate kernels of each hand-resolved aggregate (one with no `[[aggregate]]` row: the
    /// ordered-set and hypothetical-set aggregates, `json[b]_object_agg[_unique]`) by its name, each
    /// name's in kernels.toml order. A short list scanned by name, so asking whether a name is one
    /// hashes nothing.
    hand_aggregates: Vec<(&'static str, Vec<AggregateKernel>)>,
    /// The hand-resolved aggregates that are neither ordered-set nor hypothetical-set
    /// (`json[b]_object_agg[_unique]`), which every aggregate call asks about first.
    plain_hand_aggregates: Vec<&'static str>,
    /// The reserved component's scalar function registrations — every function row an engine
    /// kernel implements, registered through `register_function` naming its kernel
    /// (`RESERVED_FUNCTION_ROWS`, builtin-registration.md §7 step 6c item 3) — and `sets` its
    /// set-returning ones — every `[[set_returning]]` row a set kernel implements
    /// (`RESERVED_SET_FUNCTION_ROWS`, §7 step 6c item 4). Each is built once per process, on first
    /// use ([`function_registrations`](Self::function_registrations),
    /// [`set_registrations`](Self::set_registrations)), and shared by every environment, never
    /// copied; they are apart (D10: a name has one kind), so an expression never resolves a set name.
    fns: ReservedFuncs,
    sets: ReservedFuncs,
    /// The reserved component's operators — every catalog operator row with a symbol at each type
    /// tuple, registered through `register_operator` (`RESERVED_OPERATOR_ROWS`,
    /// builtin-registration.md §7 step 6c item 3) — and the functions they name, which no call by
    /// name reaches. Built once per process, on first use
    /// ([`operator_registrations`](Self::operator_registrations)).
    pub(crate) ops: OnceLock<crate::executor::ReservedOperators>,
    /// The reserved component's aggregates — every catalog aggregate row at each argument type
    /// tuple, registered through `register_aggregate` naming its kernel (`RESERVED_AGGREGATE_ROWS`,
    /// builtin-registration.md §7 step 6c item 3) — by name and then argument count, each list in
    /// registration order. Built once per process, on first use
    /// ([`aggregate_entries`](Self::aggregate_entries)), and shared by every environment.
    aggs: OnceLock<HashMap<&'static str, Vec<Vec<Arc<HostAggregate>>>>>,
}

/// Whether operator row `o` has a polymorphic argument family (`any`, `anyarray`, …).
pub(crate) fn is_polymorphic_row(o: &OperatorDesc) -> bool {
    o.arg_families
        .iter()
        .any(|f| polymorphic_slot_kind(f).is_some())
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
        self.window_kernels = self.windows.iter().map(|_| Vec::new()).collect();
        self.aggregate_kernels = self.aggregates.iter().map(|_| Vec::new()).collect();
        for k in ENGINE_KERNEL_ROWS {
            if k.window {
                self.attach_window_kernel(k);
                continue;
            }
            if k.aggregate {
                self.attach_aggregate_kernel(k);
                continue;
            }
            // A set kernel binds its row source through its set-returning registration
            // (`set_registrations`, builtin-registration.md §7 step 6c item 4).
            if k.set_returning {
                continue;
            }
            let bind = kernel_binder(k.name).expect("every catalog kernel has a binder");
            for b in k.builtin {
                let rows = self.by_name.get(b.name).map_or(&[][..], Vec::as_slice);
                // An entry names a function row when it says so (kind = "function"), or when no
                // operator row shares its name (an operator's internal name, div or mod, is the
                // operator's otherwise).
                let function = b.function || rows.iter().all(|o| o.kind == "function");
                for &o in rows {
                    if o.arg_families.len() != b.types.len() || (o.kind == "function") != function {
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
                    let types: Box<[SigType]> = b
                        .types
                        .iter()
                        .map(|t| kernel_type_named(k.name, t))
                        .collect();
                    let admits = o
                        .arg_families
                        .iter()
                        .zip(types.iter())
                        .all(|(f, st)| slot_matches(f, &builtin_sig_resolved(st)));
                    // A row narrowed to exact argument types (catalog.toml arg_types) runs at those
                    // alone.
                    if admits && (o.arg_types.is_empty() || o.arg_types == b.types) {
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
        self.plain_hand_aggregates = self
            .hand_aggregates
            .iter()
            .filter(|(_, ks)| ks[0].kernel.direct_args < 0)
            .map(|(n, _)| *n)
            .collect();
    }

    /// Attach window kernel `k` to the `[[window]]` row call forms its builtin entries name, by each
    /// form's arity; verify.rb check 28 holds that every form has exactly one.
    fn attach_window_kernel(&mut self, k: &'static EngineKernelRow) {
        let plan = window_kernel_plan(k.name)
            .unwrap_or_else(|| panic!("BUG: window kernel {} has no window plan", k.name));
        let result = if k.result.polymorphic.is_empty() {
            Some(builtin_sig_resolved(&kernel_type_named(
                k.name,
                k.result.builtins[0],
            )))
        } else {
            None
        };
        for b in k.builtin {
            for (i, w) in self.windows.iter().enumerate() {
                if w.name == b.name {
                    self.window_kernels[i].push(WindowKernel {
                        kernel: k,
                        arity: k.args.len(),
                        plan,
                        result: result.clone(),
                    });
                }
            }
        }
    }

    /// The window kernel of window row `w`'s call form of arity `args`, if it exists.
    pub(crate) fn find_window_kernel(
        &self,
        w: &'static WindowDesc,
        args: usize,
    ) -> Option<&WindowKernel> {
        self.windows
            .iter()
            .position(|x| std::ptr::eq(*x, w))
            .and_then(|i| self.window_kernels[i].iter().find(|wk| wk.arity == args))
    }

    /// The window kernel of a call whose arity has already been checked.
    pub(crate) fn window_kernel_at(&self, w: &'static WindowDesc, args: usize) -> &WindowKernel {
        self.find_window_kernel(w, args).unwrap_or_else(|| {
            panic!(
                "BUG: catalog window function {} has no kernel of its call form",
                w.name
            )
        })
    }

    /// Attach aggregate kernel `k` to what its builtin entries name: an entry by families to the
    /// `[[aggregate]]` row of its name with exactly those argument families, one by types to the row
    /// of its name whose families admit them (verify.rb check 28 holds that every argument type tuple
    /// of every row has exactly one), and one by name alone to that hand-resolved aggregate, matched
    /// by the kernel's slots at the call.
    fn attach_aggregate_kernel(&mut self, k: &'static EngineKernelRow) {
        let whole = AggregateKernel::new(k);
        let kernel = |types: Option<Box<[SigType]>>, slots: Box<[KernelArgSlot]>| AggregateKernel {
            kernel: k,
            types,
            plan: whole.plan,
            result: whole.result.clone(),
            slots,
        };
        for b in k.builtin {
            if !b.families && b.types.is_empty() {
                // A hand-resolved aggregate's kernel ({ name } alone): matched by its slots at the
                // call.
                let slots = k
                    .args
                    .iter()
                    .map(|s| KernelArgSlot::new(k.name, s))
                    .collect();
                let hk = kernel(None, slots);
                match self.hand_aggregates.iter_mut().find(|(n, _)| *n == b.name) {
                    Some((_, ks)) => ks.push(hk),
                    None => self.hand_aggregates.push((b.name, vec![hk])),
                }
                continue;
            }
            let types: Option<Box<[SigType]>> = (!b.families).then(|| {
                b.types
                    .iter()
                    .map(|t| kernel_type_named(k.name, t))
                    .collect()
            });
            for (i, a) in self.aggregates.iter().enumerate() {
                if a.name != b.name || a.arg_families.len() != b.types.len() {
                    continue;
                }
                let attach = match &types {
                    None => a.arg_families == b.types,
                    Some(types) => {
                        slot_matches(a.arg_families[0], &builtin_sig_resolved(&types[0]))
                    }
                };
                if attach {
                    self.aggregate_kernels[i].push(kernel(types.clone(), Box::new([])));
                }
            }
        }
    }

    /// The aggregate kernel of aggregate row `desc` at argument type `t` (its first argument's;
    /// every row whose kernels name exact types has one argument): the row's whole-row kernel, or
    /// the one naming `t`'s type.
    pub(crate) fn aggregate_kernel_at(
        &self,
        desc: &'static AggregateDesc,
        t: &ResolvedType,
    ) -> &AggregateKernel {
        let ks = match static_index(&self.aggregates, desc) {
            Some(i) => self.aggregate_kernels[i].as_slice(),
            None => &[],
        };
        if let [k] = ks
            && k.types.is_none()
        {
            return k;
        }
        let st = match t {
            ResolvedType::Int(s) | ResolvedType::Float(s) => Some(*s),
            _ => None,
        };
        ks.iter()
            .find(|k| {
                st.is_some_and(|s| {
                    k.types
                        .as_deref()
                        .is_some_and(|ts| ts[0] == SigType::Scalar(s))
                })
            })
            .unwrap_or_else(|| {
                panic!(
                    "BUG: catalog aggregate {} has no kernel at {}",
                    desc.name,
                    t.type_name()
                )
            })
    }

    /// The aggregate kernel of hand-resolved aggregate `name` whose slots admit the call's argument
    /// types `args` (an ordered-set aggregate's direct arguments, then its aggregated ones), in
    /// kernels.toml order; `None` when none does.
    pub(crate) fn hand_aggregate_kernel(
        &self,
        name: &str,
        args: &[ResolvedType],
    ) -> Option<&AggregateKernel> {
        self.hand_aggregate_kernels(name)
            .iter()
            .find(|k| k.admits(args))
    }

    /// The aggregate kernels of hand-resolved aggregate `name`, in kernels.toml order.
    fn hand_aggregate_kernels(&self, name: &str) -> &[AggregateKernel] {
        self.hand_aggregates
            .iter()
            .find(|(n, _)| *n == name)
            .map_or(&[], |(_, ks)| ks.as_slice())
    }

    /// Whether `name` is a hand-resolved aggregate that is neither ordered-set nor
    /// hypothetical-set: `json[b]_object_agg[_unique]`, whose kernels take a (key, value) pair.
    pub(crate) fn is_plain_hand_aggregate(&self, name: &str) -> bool {
        self.plain_hand_aggregates.contains(&name)
    }

    /// The kernel of operator row `name`, the name's only row (the connectives, LIKE and the
    /// regular-expression matches): its resolver has already checked the operands.
    pub(crate) fn sole_kernel(&self, name: &str) -> &RowKernel {
        match self.named_rows(name) {
            [o] if self.row_kernels(o).len() == 1 => &self.row_kernels(o)[0],
            _ => panic!("BUG: catalog operator {name} is not one row with one kernel"),
        }
    }

    /// The registration position of operator row `desc` in `operators`. The rows are registered in
    /// order from one generated static slice, so a row's position is its offset from the first; the
    /// identity check keeps this exact.
    fn row_index(&self, desc: &'static OperatorDesc) -> Option<usize> {
        static_index(&self.operators, desc)
    }

    /// The engine kernels attached to operator row `desc`, in kernels.toml order.
    pub(crate) fn row_kernels(&self, desc: &'static OperatorDesc) -> &[RowKernel] {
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

    /// Whether catalog.toml lists `name` in `hand_resolved_functions` and its calls are hand-routed
    /// here (a name whose resolver hook has retired is not, [`retire_hand_resolved`](Self::retire_hand_resolved)).
    pub(crate) fn is_hand_resolved(&self, name: &str) -> bool {
        self.name(name).hand_resolved
    }

    /// Clear the hand-resolved flag of a name whose resolver hook has retired here: it has function
    /// rows and no hook, so its calls resolve through its rows' registrations, as any function row's
    /// do, not the hand-routed host-argument retry (builtin-registration.md §7 step 6c item 4).
    fn retire_hand_resolved(&mut self) {
        for name in &self.hand_resolved {
            if self.scalar_hooks.contains_key(name) || self.set_hooks.contains_key(name) {
                continue;
            }
            if let Some(n) = self.names.get_mut(name)
                && n.scalar
            {
                n.hand_resolved = false;
            }
        }
    }

    /// Whether `name` (exact) is a built-in aggregate: a catalog aggregate's surface, a
    /// hand-resolved object aggregate (`json[b]_object_agg[_unique]`) or an ordered-set aggregate
    /// (`mode`, `percentile_cont`, `percentile_disc`), which fold a set of rows too.
    pub(crate) fn is_aggregate_name(&self, name: &str) -> bool {
        self.aggregates_named.contains_key(name)
            || self.is_plain_hand_aggregate(name)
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

    // --- the scalar function registrations ----------------------------------------------------

    /// The reserved scalar function registrations, in registration order (an index is a reserved
    /// form's `id`), registered on first use through the public registration a host makes, under
    /// the reserved component: they are live for the rest of the process, so a process that never
    /// resolves through them does not keep them (builtin-registration.md §7 step 6c item 3).
    pub(crate) fn function_registrations(&'static self) -> &'static [Arc<HostFunction>] {
        self.fns.entries.get_or_init(|| {
            let mut r = ExtensionRegistry::seeding_reserved(self);
            for row in RESERVED_FUNCTION_ROWS {
                let mut f = HostFunction::engine_kernel(
                    row.name,
                    row.args.to_vec(),
                    row.result,
                    row.kernel,
                );
                // A row with parameter names (make_date(year, month, day)) declares them, so named
                // notation reaches it (builtin-registration.md §7 step 6c item 4).
                if !row.param_names.is_empty() {
                    f = f.param_names(row.param_names);
                }
                // A VARIADIC row's last parameter takes a spread or the VARIADIC keyword's array, and
                // a row's defaults (each read by its parameter's type) let a call omit them (§7 step
                // 6c item 4).
                if row.variadic {
                    f = f.variadic();
                }
                if !row.defaults.is_empty() {
                    let first = row.args.len() - row.defaults.len();
                    f = f.defaults(
                        row.defaults
                            .iter()
                            .enumerate()
                            .map(|(i, lit)| reserved_default(row.args[first + i], lit))
                            .collect(),
                    );
                }
                if let Err(e) = r.register_function(f) {
                    panic!("BUG: registering the reserved function {}: {e}", row.name);
                }
            }
            r.functions
        })
    }

    /// The parameter names of the reserved scalar function `name`'s registration that declares them
    /// (make_date's year, month, day), `None` when none does.
    pub(crate) fn function_param_names(&self, name: &str) -> Option<&'static [&'static str]> {
        RESERVED_FUNCTION_ROWS
            .iter()
            .find(|r| r.name == name && !r.param_names.is_empty())
            .map(|r| r.param_names)
    }

    /// The reserved set-returning function registrations, in registration order (an index is a
    /// reserved form's `id`), registered on first use through the registration a host's SETOF or
    /// TABLE function makes, each naming its row's set kernel, with the row's parameter names and
    /// defaults (builtin-registration.md §7 step 6c item 4).
    pub(crate) fn set_registrations(&'static self) -> &'static [Arc<HostFunction>] {
        self.sets.entries.get_or_init(|| {
            let mut r = ExtensionRegistry::seeding_reserved(self);
            for row in RESERVED_SET_FUNCTION_ROWS {
                let mut f = if row.columns.is_empty() {
                    HostFunction::engine_kernel_set(
                        row.name,
                        row.args.to_vec(),
                        row.result,
                        row.kernel,
                    )
                } else {
                    let cols = row
                        .columns
                        .iter()
                        .map(|&(n, t)| crate::executor::HostColumn::new(n, t))
                        .collect();
                    HostFunction::engine_kernel_table(row.name, row.args.to_vec(), cols, row.kernel)
                };
                if !row.param_names.is_empty() {
                    f = f.param_names(row.param_names);
                }
                if !row.defaults.is_empty() {
                    let first = row.args.len() - row.defaults.len();
                    f = f.defaults(
                        row.defaults
                            .iter()
                            .enumerate()
                            .map(|(i, lit)| reserved_default(row.args[first + i], lit))
                            .collect(),
                    );
                }
                if let Err(e) = r.register_function(f) {
                    panic!(
                        "BUG: registering the reserved set-returning function {}: {e}",
                        row.name
                    );
                }
            }
            r.functions
        })
    }

    /// Whether `name` has reserved set-returning registrations (a `[[set_returning]]` row's name no
    /// FROM resolver hook types).
    pub(crate) fn has_set_registrations(&'static self, name: &str) -> bool {
        self.sets
            .name_forms(self.set_registrations())
            .contains_key(name)
    }

    /// The call forms in which the reserved scalar functions of `name` take a call
    /// ([`ReservedFuncs::call_forms`]).
    pub(crate) fn call_forms(
        &'static self,
        name: &str,
        nargs: usize,
        names: Option<&[Option<String>]>,
        variadic_kw: bool,
    ) -> ReservedForms {
        self.fns.call_forms(
            self.function_registrations(),
            name,
            nargs,
            names,
            variadic_kw,
        )
    }

    /// The call forms in which the reserved set-returning functions of `name` take a call
    /// ([`ReservedFuncs::call_forms`] over [`set_registrations`](Self::set_registrations)).
    pub(crate) fn set_call_forms(
        &'static self,
        name: &str,
        nargs: usize,
        names: Option<&[Option<String>]>,
    ) -> ReservedForms {
        self.sets
            .call_forms(self.set_registrations(), name, nargs, names, false)
    }

    // --- the aggregate registrations ----------------------------------------------------------

    /// The reserved aggregates of `name` taking `arity` arguments, in registration order: jed's
    /// aggregates registered on first use through the public registration a host makes, each naming
    /// its row's aggregate kernel, under the reserved component (builtin-registration.md §7 step 6c
    /// item 3). A concrete registration's argument and result types are resolved once here, which
    /// the aggregate matcher reads per call.
    pub(crate) fn aggregate_entries(
        &'static self,
        name: &str,
        arity: usize,
    ) -> &'static [Arc<HostAggregate>] {
        let by_name = self.aggs.get_or_init(|| {
            let mut r = ExtensionRegistry::seeding_reserved(self);
            for row in RESERVED_AGGREGATE_ROWS {
                let a = HostAggregate::engine_kernel(
                    row.name,
                    row.args.to_vec(),
                    row.result,
                    row.kernel,
                );
                if let Err(e) = r.register_aggregate(a) {
                    panic!("BUG: registering the reserved aggregate {}: {e}", row.name);
                }
            }
            let mut m: HashMap<&'static str, Vec<Vec<Arc<HostAggregate>>>> = HashMap::new();
            let entries = std::mem::take(&mut r.aggregates);
            for (mut a, row) in entries.into_iter().zip(RESERVED_AGGREGATE_ROWS) {
                if a.gen_sig.is_none() {
                    let arg_rts = a.arg_resolved(&r);
                    let result_rt = a.result_type(&r);
                    let e = Arc::get_mut(&mut a).expect("a fresh registration is unshared");
                    e.arg_rts = Some(arg_rts);
                    e.result_rt = Some(result_rt);
                }
                let by_arity = m.entry(row.name).or_default();
                let n = row.args.len();
                if by_arity.len() <= n {
                    by_arity.resize_with(n + 1, Vec::new);
                }
                by_arity[n].push(a);
            }
            m
        });
        by_name
            .get(name)
            .and_then(|by_arity| by_arity.get(arity))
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

/// The argument counts past which a reserved name's positional call forms are built per call rather
/// than memoized ([`ReservedFuncs::call_forms`]).
const FORM_MEMO_ARGS: usize = 32;

/// One kind of the reserved component's function registrations — the scalar ones or the
/// set-returning ones (D10: a name has one kind) — in registration order, with their call forms by
/// name and then argument count (`forms`), built with them. Built once per process, on first use,
/// and shared by every environment, never copied.
#[derive(Default)]
struct ReservedFuncs {
    entries: OnceLock<Vec<Arc<HostFunction>>>,
    forms: OnceLock<HashMap<&'static str, NameForms>>,
}

impl ReservedFuncs {
    /// The registrations (`entries`, this kind's) of each name, with their call forms by argument
    /// count, built once with the registrations.
    fn name_forms(
        &'static self,
        entries: &'static [Arc<HostFunction>],
    ) -> &'static HashMap<&'static str, NameForms> {
        self.forms.get_or_init(|| {
            let mut m: HashMap<&'static str, NameForms> = HashMap::new();
            for (id, f) in entries.iter().enumerate() {
                let f: &'static HostFunction = f;
                let nf = m.entry(f.name.as_str()).or_default();
                nf.ids.push(id);
                nf.notation |= f.variadic || !f.defaults.is_empty();
                let n = f.arg_types.len();
                if nf.by_arity.len() <= n {
                    nf.by_arity.resize_with(n + 1, Vec::new);
                }
                nf.by_arity[n].push(HostCallForm::reserved(id, f));
            }
            m
        })
    }

    /// The call forms in which the reserved functions of `name` (of `entries`, this kind's
    /// registrations) take a call of `nargs` arguments (`names` each argument's name, `None` when positional; `variadic_kw` the VARIADIC
    /// keyword on the last), as [`call_forms`](crate::executor::call_forms) expands a host
    /// function's (extensibility.md §4.2.7): a VARIADIC registration's spread or keyword form, a
    /// registration's defaults, its named notation. A form's `id` and `entry` are its
    /// registration's, its slots and argument types in call order; `bind_reserved_call` lays a
    /// form that is not its registration's parameters as written back out. Each form is of the
    /// reserved tier.
    fn call_forms(
        &'static self,
        entries: &'static [Arc<HostFunction>],
        name: &str,
        nargs: usize,
        names: Option<&[Option<String>]>,
        variadic_kw: bool,
    ) -> ReservedForms {
        let Some(nf) = self.name_forms(entries).get(name) else {
            return ReservedForms::Shared(&[]);
        };
        let named = crate::executor::named_call(names);
        if !named && !variadic_kw && !nf.notation {
            return ReservedForms::Shared(nf.by_arity.get(nargs).map_or(&[], Vec::as_slice));
        }
        let ids = &nf.ids;
        if named || nargs > FORM_MEMO_ARGS {
            return ReservedForms::Owned(build_call_forms(
                entries,
                ids,
                nargs,
                names,
                named,
                variadic_kw,
            ));
        }
        let kw = usize::from(variadic_kw);
        if let Some(v) = nf
            .memo
            .read()
            .expect("the reserved form memo")
            .get(nargs)
            .and_then(|b| b[kw].clone())
        {
            return ReservedForms::Memo(v);
        }
        let forms: Arc<[HostCallForm<'static>]> =
            build_call_forms(entries, ids, nargs, None, false, variadic_kw).into();
        let mut by = nf.memo.write().expect("the reserved form memo");
        if by.len() <= nargs {
            by.resize_with(nargs + 1, || [None, None]);
        }
        ReservedForms::Memo(by[nargs][kw].get_or_insert(forms).clone())
    }
}

/// [`ReservedFuncs::call_forms`] over the registrations `ids` (of `entries`) of one name.
fn build_call_forms(
    entries: &'static [Arc<HostFunction>],
    ids: &[usize],
    nargs: usize,
    names: Option<&[Option<String>]>,
    named: bool,
    variadic_kw: bool,
) -> Vec<HostCallForm<'static>> {
    let mut out: Vec<HostCallForm<'static>> = Vec::new();
    for &id in ids {
        let f: &'static HostFunction = &entries[id];
        let Some(mut form) = crate::executor::call_form(f, id, nargs, names, named, variadic_kw)
        else {
            continue;
        };
        form.tier = crate::extension::RESERVED_TIER;
        form.entry = Some(f);
        crate::executor::add_call_form(&mut out, form);
    }
    out
}

/// One name's reserved function registrations of one kind ([`ReservedFuncs`]):
/// their ids, their call forms as declared by argument count, and whether one takes a call beyond its
/// parameter count as written — a VARIADIC parameter or defaults (extensibility.md §4.2.7) — whose
/// forms [`ReservedFuncs::call_forms`] builds per call shape.
#[derive(Default)]
struct NameForms {
    ids: Vec<usize>,
    by_arity: Vec<Vec<HostCallForm<'static>>>,
    notation: bool,
    /// With `notation`, the name's positional call forms ([`ReservedFuncs::call_forms`]) memoized by
    /// argument count and the VARIADIC keyword: a pure function of the key, filled lazily, never
    /// iterated; argument counts past [`FORM_MEMO_ARGS`] are built per call, so it stays bounded.
    memo: RwLock<Vec<[Option<Arc<[HostCallForm<'static>]>>; 2]>>,
}

/// A call's reserved call forms ([`ReservedTier::call_forms`]): the shared positional forms built
/// with the registrations, a memoized expansion, or one built for the call.
pub(crate) enum ReservedForms {
    Shared(&'static [HostCallForm<'static>]),
    Memo(Arc<[HostCallForm<'static>]>),
    Owned(Vec<HostCallForm<'static>>),
}

impl std::ops::Deref for ReservedForms {
    type Target = [HostCallForm<'static>];
    fn deref(&self) -> &Self::Target {
        match self {
            Self::Shared(f) => f,
            Self::Memo(f) => f,
            Self::Owned(f) => f,
        }
    }
}

/// A reserved registration's default (catalog.toml `arg_defaults`, generated): the literal `lit`
/// read as a value of its parameter's type `typ` — `true` / `false` for a boolean, a quoted string by
/// the type's input (text, jsonb). Registering the default checks it against the type
/// (`resolve_call_notation`); a literal no rule here reads is a bug.
fn reserved_default(typ: &str, lit: &str) -> crate::Value {
    if typ == "boolean" && (lit == "true" || lit == "false") {
        return crate::Value::Bool(lit == "true");
    }
    if let Some(inner) = lit.strip_prefix('\'').and_then(|l| l.strip_suffix('\'')) {
        let text = inner.replace("''", "'");
        match typ {
            "text" => return crate::Value::Text(text),
            "jsonb" => {
                let n = crate::json::jsonb_in(&text)
                    .unwrap_or_else(|e| panic!("BUG: reserved default {lit} is no jsonb: {e}"));
                return crate::Value::Jsonb(n);
            }
            _ => {}
        }
    }
    panic!("BUG: reserved default {lit} of type {typ} is not read")
}

/// The position of row `desc` in `rows`. The rows are registered in order from one generated static
/// slice, so a row's position is its offset from the first; the identity check keeps this exact.
fn static_index<T>(rows: &[&'static T], desc: &'static T) -> Option<usize> {
    let first: &T = rows.first()?;
    let at = (desc as *const T as usize).wrapping_sub(first as *const T as usize)
        / std::mem::size_of::<T>().max(1);
    match rows.get(at) {
        Some(o) if std::ptr::eq(*o, desc) => Some(at),
        _ => rows.iter().position(|o| std::ptr::eq(*o, desc)),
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
        t.retire_hand_resolved();
        t.attach_row_kernels();
        t
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::executor::resolved_type_of;
    use crate::types::ScalarType;

    // Every catalog window row binds a kernel at each of its call forms (builtin-registration.md §7
    // step 6c item 1 (c)), which gives the plan the window stage runs and the result type.
    #[test]
    fn window_row_kernels() {
        use crate::executor::WindowPlan as P;
        let tier = builtin_tier();
        for (i, &w) in tier.windows.iter().enumerate() {
            let want: &[usize] = match w.args {
                "none" => &[0],
                "one" => &[1],
                "value_n" => &[2],
                "value_offset_default" => &[1, 2, 3],
                _ => &[],
            };
            assert!(
                !want.is_empty() && tier.window_kernels[i].len() == want.len(),
                "window {} ({}): {} kernels",
                w.name,
                w.args,
                tier.window_kernels[i].len()
            );
            for &n in want {
                let wk = tier.window_kernel_at(w, n);
                assert!(
                    wk.kernel.window && wk.kernel.frame_sensitive == w.frame_sensitive,
                    "window {}/{n}: kernel {} is not a window kernel of the row's frame sensitivity",
                    w.name,
                    wk.kernel.name
                );
            }
        }
        let text = ResolvedType::Text;
        let i64t = resolved_type_of(ScalarType::Int64);
        let f64t = resolved_type_of(ScalarType::Float64);
        let cases: &[(&str, usize, P, &ResolvedType)] = &[
            ("row_number", 0, P::RowNumber, &i64t),
            ("cume_dist", 0, P::CumeDist, &f64t),
            ("ntile", 1, P::Ntile, &i64t),
            ("lag", 3, P::Lag, &text),
            ("lead", 2, P::Lead, &text),
            ("nth_value", 2, P::NthValue, &text),
            ("last_value", 1, P::LastValue, &text),
        ];
        for (name, arity, plan, res) in cases {
            let (p, r) = tier
                .window_kernel_at(tier.window_rows(name)[0], *arity)
                .bind(text.clone());
            assert!(
                p == *plan && r == **res,
                "{name}/{arity}: result {}, want {}",
                r.type_name(),
                res.type_name()
            );
        }
    }

    // Every catalog aggregate row binds an aggregate kernel at each of its argument types
    // (builtin-registration.md §7 step 6c item 1 (c), §8 item 12 (a)), which gives the accumulator
    // plan and the result type: a widening sum's per width, a float row's per width, a polymorphic
    // row's from its argument.
    #[test]
    fn aggregate_row_kernels() {
        use crate::executor::{AggPlan as P, BitOp, MomentStat, PairStat};
        let tier = builtin_tier();
        for (i, a) in tier.aggregates.iter().enumerate() {
            assert!(
                !tier.aggregate_kernels[i].is_empty(),
                "aggregate {} {:?}: no kernel",
                a.name,
                a.arg_families
            );
            for k in &tier.aggregate_kernels[i] {
                assert!(
                    k.kernel.aggregate,
                    "aggregate {}: kernel {} is not an aggregate kernel",
                    a.name, k.kernel.name
                );
            }
        }
        let row = |name: &str, fams: &[&str]| -> &'static AggregateDesc {
            tier.aggregates
                .iter()
                .copied()
                .find(|a| a.name == name && a.arg_families == fams)
                .unwrap_or_else(|| panic!("no aggregate row {name} {fams:?}"))
        };
        let (i16t, i32t, i64t) = (
            resolved_type_of(ScalarType::Int16),
            resolved_type_of(ScalarType::Int32),
            resolved_type_of(ScalarType::Int64),
        );
        let (dec, f32t, f64t) = (
            ResolvedType::Decimal,
            resolved_type_of(ScalarType::Float32),
            resolved_type_of(ScalarType::Float64),
        );
        let text = ResolvedType::Text;
        let text_arr = ResolvedType::Array(Box::new(text.clone()));
        let bytea = ResolvedType::bytea();
        let cases: Vec<(&AggregateDesc, ResolvedType, P, ResolvedType)> = vec![
            (
                row("count_star", &[]),
                ResolvedType::Null,
                P::CountStar,
                i64t.clone(),
            ),
            (row("count", &["any"]), text.clone(), P::Count, i64t.clone()),
            (
                row("sum", &["integer"]),
                i16t.clone(),
                P::SumInt,
                i64t.clone(),
            ),
            (
                row("sum", &["integer"]),
                i32t.clone(),
                P::SumInt,
                i64t.clone(),
            ),
            (
                row("sum", &["integer"]),
                i64t.clone(),
                P::SumDecimal,
                dec.clone(),
            ),
            (
                row("sum", &["float"]),
                f32t.clone(),
                P::SumFloat(ScalarType::Float32),
                f32t.clone(),
            ),
            (
                row("sum", &["float"]),
                f64t.clone(),
                P::SumFloat(ScalarType::Float64),
                f64t.clone(),
            ),
            (row("avg", &["integer"]), i16t.clone(), P::Avg, dec.clone()),
            (
                row("avg", &["float"]),
                f32t.clone(),
                P::AvgFloat(ScalarType::Float32),
                f32t.clone(),
            ),
            (row("min", &["any"]), text.clone(), P::Min, text.clone()),
            (
                row("every", &["boolean"]),
                ResolvedType::Bool,
                P::BoolAnd,
                ResolvedType::Bool,
            ),
            (
                row("bit_xor", &["integer"]),
                i32t.clone(),
                P::Bit(BitOp::Xor),
                i32t.clone(),
            ),
            (
                row("string_agg", &["bytea", "bytea"]),
                bytea.clone(),
                P::StringAgg,
                bytea.clone(),
            ),
            (
                row("variance", &["decimal"]),
                dec.clone(),
                P::Moment {
                    stat: MomentStat::VarSamp,
                    float: false,
                },
                dec.clone(),
            ),
            (
                row("stddev", &["float"]),
                f32t.clone(),
                P::Moment {
                    stat: MomentStat::StddevSamp,
                    float: true,
                },
                f64t.clone(),
            ),
            (
                row("regr_count", &["numeric", "numeric"]),
                i32t.clone(),
                P::RegrCount,
                i64t.clone(),
            ),
            (
                row("corr", &["numeric", "numeric"]),
                dec.clone(),
                P::Pair {
                    stat: PairStat::Corr,
                },
                f64t.clone(),
            ),
            (
                row("array_agg", &["any"]),
                text.clone(),
                P::ArrayAgg { nested: false },
                text_arr.clone(),
            ),
            (
                row("array_agg", &["any"]),
                text_arr.clone(),
                P::ArrayAgg { nested: true },
                text_arr.clone(),
            ),
            (
                row("json_agg_strict", &["any"]),
                text.clone(),
                P::JsonAgg {
                    compact: true,
                    strict: true,
                },
                ResolvedType::json(),
            ),
        ];
        for (desc, arg, plan, res) in &cases {
            let (p, r) = tier.aggregate_kernel_at(desc, arg).bind(arg);
            assert!(
                p == *plan && r == *res,
                "{} {:?} at {}: result {}, want {}",
                desc.name,
                desc.arg_families,
                arg.type_name(),
                r.type_name(),
                res.type_name()
            );
        }
    }

    // Every hand-resolved aggregate (no [[aggregate]] row) binds the aggregate kernel of its name
    // whose slots admit the call's argument types (builtin-registration.md §7 step 6c item 1 (c)): a
    // fraction and its array form, a numeric and an interval key, a VARIADIC "any" hypothetical row.
    #[test]
    fn hand_aggregate_kernels() {
        use crate::executor::AggPlan as P;
        let tier = builtin_tier();
        let names = [
            "mode",
            "percentile_disc",
            "percentile_cont",
            "rank",
            "dense_rank",
            "percent_rank",
            "cume_dist",
            "json_object_agg",
            "jsonb_object_agg",
            "json_object_agg_unique",
            "jsonb_object_agg_unique",
        ];
        for name in names {
            assert!(
                !tier.hand_aggregate_kernels(name).is_empty(),
                "hand-resolved aggregate {name}: no kernel"
            );
        }
        assert_eq!(tier.hand_aggregates.len(), names.len());
        for name in names {
            assert_eq!(
                tier.is_plain_hand_aggregate(name),
                name.contains("object_agg"),
                "{name}: plain hand-resolved aggregate"
            );
        }
        let i32t = resolved_type_of(ScalarType::Int32);
        let f64t = resolved_type_of(ScalarType::Float64);
        let (text, iv, dec) = (
            ResolvedType::Text,
            ResolvedType::interval(),
            ResolvedType::Decimal,
        );
        let arr = |e: &ResolvedType| ResolvedType::Array(Box::new(e.clone()));
        let null = ResolvedType::Null;
        let text_arr = arr(&text);
        let cases: Vec<(&str, Vec<ResolvedType>, &ResolvedType, P, ResolvedType)> = vec![
            (
                "mode",
                vec![text.clone()],
                &text,
                P::OrderedSetMode,
                text.clone(),
            ),
            (
                "percentile_disc",
                vec![f64t.clone(), text.clone()],
                &text,
                P::OrderedSetDisc,
                text.clone(),
            ),
            (
                "percentile_disc",
                vec![arr(&dec), text.clone()],
                &text,
                P::OrderedSetDisc,
                arr(&text),
            ),
            (
                "percentile_disc",
                vec![f64t.clone(), text_arr.clone()],
                &text_arr,
                P::OrderedSetDisc,
                text_arr.clone(),
            ),
            (
                "percentile_disc",
                vec![arr(&f64t), text_arr.clone()],
                &text_arr,
                P::OrderedSetDisc,
                arr(&text_arr),
            ),
            (
                "percentile_cont",
                vec![i32t.clone(), dec.clone()],
                &dec,
                P::OrderedSetCont,
                f64t.clone(),
            ),
            (
                "percentile_cont",
                vec![arr(&f64t), i32t.clone()],
                &i32t,
                P::OrderedSetCont,
                arr(&f64t),
            ),
            (
                "percentile_cont",
                vec![f64t.clone(), iv.clone()],
                &iv,
                P::OrderedSetContInterval,
                iv.clone(),
            ),
            (
                "percentile_cont",
                vec![arr(&f64t), iv.clone()],
                &iv,
                P::OrderedSetContInterval,
                arr(&iv),
            ),
            (
                "rank",
                vec![i32t.clone(), text.clone(), i32t.clone(), text.clone()],
                &null,
                P::HypoRank,
                resolved_type_of(ScalarType::Int64),
            ),
            (
                "cume_dist",
                vec![i32t.clone(), i32t.clone()],
                &null,
                P::HypoCumeDist,
                f64t.clone(),
            ),
            (
                "json_object_agg",
                vec![text.clone(), i32t.clone()],
                &text,
                P::JsonObjectAgg {
                    json: true,
                    unique: false,
                },
                ResolvedType::json(),
            ),
            (
                "jsonb_object_agg_unique",
                vec![text.clone(), i32t.clone()],
                &text,
                P::JsonObjectAgg {
                    json: false,
                    unique: true,
                },
                ResolvedType::jsonb(),
            ),
        ];
        for (name, args, key, plan, res) in &cases {
            let k = tier
                .hand_aggregate_kernel(name, args)
                .unwrap_or_else(|| panic!("{name} {} args: no kernel", args.len()));
            let (p, r) = k.bind(key);
            assert!(
                p == *plan && r == *res,
                "{name} via {}: result {}, want {}",
                k.kernel.name,
                r.type_name(),
                res.type_name()
            );
        }
        let none: Vec<(&str, Vec<ResolvedType>)> = vec![
            ("percentile_cont", vec![f64t.clone(), text.clone()]),
            ("percentile_disc", vec![text.clone(), text.clone()]),
            ("mode", vec![f64t.clone(), text.clone()]),
            ("rank", vec![i32t.clone(), i32t.clone(), i32t.clone()]),
        ];
        for (name, args) in &none {
            if let Some(k) = tier.hand_aggregate_kernel(name, args) {
                panic!(
                    "{name} {} args: kernel {}, want none",
                    args.len(),
                    k.kernel.name
                );
            }
        }
    }

    // Every catalog operator row names its kernels (builtin-registration.md §7 step 6c item 1 (b)):
    // a polymorphic row one whole-row kernel, a concrete row a kernel at each type tuple it runs at
    // (the index is built with the tier, which panics on a gap); and the lookup a resolver uses
    // picks the row a bare NULL operand's sibling and the call's result select.
    #[test]
    fn operator_row_kernels() {
        let tier = builtin_tier();
        for &o in tier.operators.iter().filter(|o| o.kind != "function") {
            let kernels = tier.row_kernels(o);
            assert!(
                !kernels.is_empty(),
                "operator {}{:?} has no kernel",
                o.name,
                o.arg_families
            );
            if is_polymorphic_row(o) {
                assert!(
                    kernels.len() == 1 && kernels[0].whole,
                    "polymorphic operator {}{:?}: want one whole-row kernel",
                    o.name,
                    o.arg_families
                );
            }
        }
        // The operator matcher's choice (builtin-registration.md §7 step 6c item 3), by its kernel:
        // "" for no operator, "ambiguous" for several equally good (PostgreSQL's
        // oper_select_candidate).
        let null = ResolvedType::Null;
        let rt = resolved_type_of;
        let uuid = ResolvedType::uuid();
        use ScalarType as S;
        let cases: &[(&str, ResolvedType, ResolvedType, &str)] = &[
            ("+", rt(S::Int32), rt(S::Int32), "int32_add"),
            ("+", rt(S::Float32), rt(S::Float32), "float_add"),
            ("=", rt(S::Int16), null.clone(), "integer_eq"),
            ("=", uuid.clone(), uuid.clone(), "uuid_eq"),
            ("-", ResolvedType::time(), null.clone(), "time_sub"),
            ("+", null.clone(), ResolvedType::time(), "ambiguous"),
            ("+", ResolvedType::interval(), null.clone(), "interval_add"),
            ("*", ResolvedType::interval(), null.clone(), "interval_mul"),
            // The i32 factor's implicit cast to f64.
            ("*", ResolvedType::interval(), rt(S::Int32), "interval_mul"),
            (
                "-",
                ResolvedType::timestamp(),
                null.clone(),
                "timestamp_sub",
            ),
            ("-", ResolvedType::date(), null.clone(), "date_sub"),
            ("+", ResolvedType::date(), null.clone(), "ambiguous"),
            ("=", null.clone(), null.clone(), "ambiguous"),
            ("+", rt(S::Bool), rt(S::Int32), ""),
            // A per-pair operator (int28pl) runs at its pair.
            ("+", rt(S::Int16), rt(S::Int64), "int64_add"),
        ];
        let regs = tier.operator_registrations();
        for _ in 0..2 {
            // Twice: the second pass reads the memo the first filled.
            for (sym, a, b, want) in cases {
                let got = match tier.match_binary_operator(sym, a, b) {
                    crate::executor::OperatorMatch::Matched(ch) => regs.kernel(ch.id).name,
                    crate::executor::OperatorMatch::Ambiguous => "ambiguous",
                    crate::executor::OperatorMatch::None => "",
                };
                assert_eq!(got, *want, "{} {sym} {}", a.type_name(), b.type_name());
            }
        }
        let ch = tier.prefix_operator_for("-", &rt(S::Int64)).expect("- i64");
        assert_eq!(regs.kernel(ch.id).name, "int64_neg");
        assert!(tier.prefix_operator_for("-", &null).is_none());
    }
}
