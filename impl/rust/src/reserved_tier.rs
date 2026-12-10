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
//! ([`ReservedTier::kernel_at`], [`ReservedTier::operator_kernel`],
//! [`ReservedTier::window_kernel_at`], [`ReservedTier::aggregate_kernel_at`]) and bound by name
//! (executor/engine_kernel.rs), as are the hand-resolved aggregates' kernels
//! ([`ReservedTier::hand_aggregate_kernel`]); the hooked rows' arms are still chosen by their
//! resolvers. Either way a registered row binds the node or plan it bound before, and it is still
//! registered by an internal call (§5 item 4). Each name a dedicated resolver types
//! is registered with its resolver hook (§7 step 6b, kernels.toml `[[resolver_hook]]`,
//! [`register_resolver_hooks`]), so the tier alone answers what owns a call.
//!
//! Like a built-in type's entry (§3.6 item 2), the tier is built once per process and the same tier
//! is registered into every builder, so building an environment does not grow with the catalog. It
//! is immutable once built.

use std::collections::HashMap;
use std::sync::{Arc, OnceLock};

use crate::executor::HostCallForm;
use crate::executor::{
    AggregateKernel, ArithOp, CmpOp, FuncKind, KernelArgSlot, ResolvedType, ResolverHook,
    RowKernel, WindowKernel, family_matches, family_param_type, is_array_slot, is_element_slot,
    is_ordered_set_aggregate_name, is_range_ctor_name, kernel_binder, polymorphic_slot_kind,
    register_resolver_hooks, resolved_to_scalar, resolved_type_of, scalar_result_type,
    window_kernel_plan,
};
use crate::extension::{ExtensionRegistry, HostFunction};
use crate::kernels_gen::{ENGINE_KERNEL_ROWS, EngineKernelRow, RESERVED_FUNCTION_ROWS};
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
    /// The operator rows' kernels at the concrete argument types each row runs at, by row name and
    /// the types' indexes (`NO_TYPE` for a unary row's absent second operand), each a packed
    /// [`kernel_ref`] ([`index_operator_kernels`](Self::index_operator_kernels);
    /// builtin-registration.md §7 step 6c item 1 (b)).
    op_kernels: HashMap<(&'static str, u8, u8), u32>,
    /// `op_kernels`' entries for the arithmetic and comparison operators (`+ - * / %`, `= <> < > <=
    /// >=`) by [`bin_op_slot`] and the two operand types, so resolving the commonest operators reads
    /// an array rather than hashing; `NO_KERNEL` where no row runs.
    bin_op_kernels: Option<Box<BinOpKernels>>,
    /// The reserved component's scalar function registrations — every function row an engine
    /// kernel implements, registered through `register_function` naming its kernel
    /// (`RESERVED_FUNCTION_ROWS`, builtin-registration.md §7 step 6c item 3) — in registration
    /// order, with their call forms by name and then argument count. Built once per process, on
    /// first use ([`function_registrations`](Self::function_registrations)), and shared by every
    /// environment, never copied.
    fn_entries: OnceLock<Vec<Arc<HostFunction>>>,
    fn_forms: OnceLock<HashMap<&'static str, Vec<Vec<HostCallForm<'static>>>>>,
}

/// The number of built-in scalar types, the dense operator index's type dimension.
const SCALARS: usize = ScalarType::all().len();

/// The dense index of the arithmetic and comparison operators' kernels.
type BinOpKernels = [[[u32; SCALARS]; SCALARS]; 11];

/// An empty dense index slot.
const NO_KERNEL: u32 = u32::MAX;

/// The absent second operand of a unary row's `op_kernels` key.
const NO_TYPE: u8 = u8::MAX;

/// A row kernel packed as its row's position in `operators` and its position among the row's
/// kernels.
fn kernel_ref(row: usize, k: usize) -> u32 {
    assert!(
        row < 1 << 16 && k < 1 << 16,
        "BUG: the operator index overflows"
    );
    ((row as u32) << 16) | k as u32
}

/// The dense index slot of an arithmetic operator.
fn arith_slot(op: ArithOp) -> usize {
    match op {
        ArithOp::Add => 0,
        ArithOp::Sub => 1,
        ArithOp::Mul => 2,
        ArithOp::Div => 3,
        ArithOp::Mod => 4,
    }
}

/// The dense index slot of a comparison operator.
fn cmp_slot(op: CmpOp) -> usize {
    match op {
        CmpOp::Eq => 5,
        CmpOp::Ne => 6,
        CmpOp::Lt => 7,
        CmpOp::Gt => 8,
        CmpOp::Le => 9,
        CmpOp::Ge => 10,
    }
}

/// The dense index slot of operator row `name`, when it is an arithmetic or comparison operator.
fn bin_op_slot(name: &str) -> Option<usize> {
    Some(match name {
        "add" => arith_slot(ArithOp::Add),
        "sub" => arith_slot(ArithOp::Sub),
        "mul" => arith_slot(ArithOp::Mul),
        "div" => arith_slot(ArithOp::Div),
        "mod" => arith_slot(ArithOp::Mod),
        "eq" => cmp_slot(CmpOp::Eq),
        "ne" => cmp_slot(CmpOp::Ne),
        "lt" => cmp_slot(CmpOp::Lt),
        "gt" => cmp_slot(CmpOp::Gt),
        "le" => cmp_slot(CmpOp::Le),
        "ge" => cmp_slot(CmpOp::Ge),
        _ => return None,
    })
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
        self.plain_hand_aggregates = self
            .hand_aggregates
            .iter()
            .filter(|(_, ks)| ks[0].kernel.direct_args < 0)
            .map(|(n, _)| *n)
            .collect();
        self.index_operator_kernels();
    }

    /// Attach window kernel `k` to the `[[window]]` row call forms its builtin entries name, by each
    /// form's arity; verify.rb check 28 holds that every form has exactly one.
    fn attach_window_kernel(&mut self, k: &'static EngineKernelRow) {
        let plan = window_kernel_plan(k.name)
            .unwrap_or_else(|| panic!("BUG: window kernel {} has no window plan", k.name));
        let result = if k.result.polymorphic.is_empty() {
            let st = ScalarType::from_name(k.result.builtins[0]).unwrap_or_else(|| {
                panic!(
                    "BUG: window kernel {} returns unknown type {}",
                    k.name, k.result.builtins[0]
                )
            });
            Some(resolved_type_of(st))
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

    /// The window kernel of window row `w`'s call form of arity `args`.
    pub(crate) fn window_kernel_at(&self, w: &'static WindowDesc, args: usize) -> &WindowKernel {
        self.windows
            .iter()
            .position(|x| std::ptr::eq(*x, w))
            .and_then(|i| self.window_kernels[i].iter().find(|wk| wk.arity == args))
            .unwrap_or_else(|| {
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
        let kernel =
            |types: Option<Box<[ScalarType]>>, slots: Box<[KernelArgSlot]>| AggregateKernel {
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
            let types: Option<Box<[ScalarType]>> = (!b.families).then(|| {
                b.types
                    .iter()
                    .map(|t| {
                        ScalarType::from_name(t).unwrap_or_else(|| {
                            panic!("BUG: kernels.toml {} names unknown type {t}", k.name)
                        })
                    })
                    .collect()
            });
            for (i, a) in self.aggregates.iter().enumerate() {
                if a.name != b.name || a.arg_families.len() != b.types.len() {
                    continue;
                }
                let attach = match &types {
                    None => a.arg_families == b.types,
                    Some(types) => family_matches(a.arg_families[0], &resolved_type_of(types[0])),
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
            .find(|k| st.is_some() && k.types.as_deref().map(|ts| ts[0]) == st)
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

    /// Index every operator row with concrete argument families by the scalar type tuples it runs
    /// at: every tuple of its families' types, PostgreSQL's per-pair operators
    /// (builtin-registration.md §8 item 14; verify.rb check 28's tuples). A polymorphic row is
    /// looked up by its families ([`poly_kernel`](Self::poly_kernel)).
    fn index_operator_kernels(&mut self) {
        let members = |fam: &str| -> Vec<ScalarType> {
            ScalarType::all()
                .into_iter()
                .filter(|st| family_matches(fam, &resolved_type_of(*st)))
                .collect()
        };
        let mut dense = Box::new([[[NO_KERNEL; SCALARS]; SCALARS]; 11]);
        let mut index = HashMap::new();
        for (i, &o) in self.operators.iter().enumerate() {
            if o.kind == "function" || is_polymorphic_row(o) {
                continue;
            }
            let mut tuples: Vec<(ScalarType, Option<ScalarType>)> = Vec::new();
            if o.arg_types.len() == 2 {
                // A row narrowed to one type tuple (catalog.toml arg_types: interval * f64).
                let named = |n: &str| {
                    ScalarType::from_name(n).unwrap_or_else(|| {
                        panic!(
                            "BUG: catalog operator {} names an unknown arg_types type",
                            o.name
                        )
                    })
                };
                tuples.push((named(o.arg_types[0]), Some(named(o.arg_types[1]))));
            } else if o.arity == 1 {
                tuples.extend(members(o.arg_families[0]).into_iter().map(|a| (a, None)));
            } else {
                for a in members(o.arg_families[0]) {
                    for b in members(o.arg_families[1]) {
                        tuples.push((a, Some(b)));
                    }
                }
            }
            let slot = bin_op_slot(o.name).filter(|_| o.arity == 2);
            for (a, b) in tuples {
                let mut tys = vec![resolved_type_of(a)];
                tys.extend(b.map(resolved_type_of));
                let k = self.row_kernels[i]
                    .iter()
                    .position(|rk| rk.implements(&tys))
                    .unwrap_or_else(|| {
                        panic!(
                            "BUG: catalog operator {} has no engine kernel at {a:?}, {b:?}",
                            o.name
                        )
                    });
                let r = kernel_ref(i, k);
                index.insert((o.name, a as u8, b.map_or(NO_TYPE, |b| b as u8)), r);
                if let (Some(slot), Some(b)) = (slot, b) {
                    dense[slot][a as usize][b as usize] = r;
                }
            }
        }
        self.op_kernels = index;
        self.bin_op_kernels = Some(dense);
    }

    /// The row kernel a packed [`kernel_ref`] names.
    fn kernel_of(&self, r: u32) -> &RowKernel {
        &self.row_kernels[(r >> 16) as usize][(r & 0xFFFF) as usize]
    }

    /// The kernel of operator row `name` (catalog.toml's internal name: `add`, `eq`, …) at the
    /// operand types, `b` absent for a unary row; `None` when no row of `name` runs at them (a comparison over a type the catalog has
    /// no row for, compared by its type's order, D8). A bare NULL operand takes the row its sibling's
    /// type and, when given, the call's result type `result` select — the first such row in catalog
    /// order; with no typed operand there is none.
    pub(crate) fn operator_kernel(
        &self,
        name: &'static str,
        a: &ResolvedType,
        b: Option<&ResolvedType>,
        result: Option<ScalarType>,
    ) -> Option<&RowKernel> {
        let sa = resolved_to_scalar(a);
        let sb = b.map(resolved_to_scalar);
        match (sa, sb) {
            (Some(x), None) => self.indexed_kernel(name, x, None),
            (Some(x), Some(Some(y))) => self.indexed_kernel(name, x, Some(y)),
            _ => self.null_operand_kernel(name, a, b, result),
        }
    }

    /// The indexed kernel of operator row `name` at concrete types `a`, `b`.
    fn indexed_kernel(
        &self,
        name: &'static str,
        a: ScalarType,
        b: Option<ScalarType>,
    ) -> Option<&RowKernel> {
        let key = (name, a as u8, b.map_or(NO_TYPE, |b| b as u8));
        self.op_kernels.get(&key).map(|r| self.kernel_of(*r))
    }

    /// [`operator_kernel`](Self::operator_kernel) when an operand is not a concrete scalar: a bare
    /// NULL beside a typed operand takes the first row in catalog order its sibling (and `result`)
    /// select; anything else has no row.
    #[inline(never)]
    fn null_operand_kernel(
        &self,
        name: &'static str,
        a: &ResolvedType,
        b: Option<&ResolvedType>,
        result: Option<ScalarType>,
    ) -> Option<&RowKernel> {
        let unary = b.is_none();
        let a_null = matches!(a, ResolvedType::Null);
        let b_null = matches!(b, Some(ResolvedType::Null));
        let a_ok = resolved_to_scalar(a).is_some();
        let b_ok = b.is_none_or(|b| resolved_to_scalar(b).is_some());
        if (a_null && (unary || b_null)) || (!a_ok && !a_null) || (!b_ok && !b_null) {
            return None;
        }
        let tys: Vec<ResolvedType> = std::iter::once(a).chain(b).cloned().collect();
        for &o in self.named_rows(name) {
            if o.kind == "function"
                || o.arg_families.len() != o.arity as usize
                || is_polymorphic_row(o)
                || (o.arity == 1) != unary
            {
                continue;
            }
            let matches = tys
                .iter()
                .zip(o.arg_families)
                .all(|(t, f)| matches!(t, ResolvedType::Null) || family_matches(f, t));
            if !matches {
                continue;
            }
            // The NULL operand assumes its sibling's type when its slot admits it (PostgreSQL's
            // unknown operand), else its family's parameter type.
            let bound: Vec<ResolvedType> = tys
                .iter()
                .enumerate()
                .map(|(j, t)| {
                    if !matches!(t, ResolvedType::Null) {
                        t.clone()
                    } else if o.arity == 2
                        && !matches!(tys[1 - j], ResolvedType::Null)
                        && family_matches(o.arg_families[j], &tys[1 - j])
                    {
                        tys[1 - j].clone()
                    } else if let Some(st) = family_param_type(o.arg_families[j]) {
                        resolved_type_of(st)
                    } else {
                        t.clone()
                    }
                })
                .collect();
            if result.is_some_and(|r| scalar_result_type(o.result, &bound) != r) {
                continue;
            }
            return self.kernel_at(o, &bound);
        }
        None
    }

    /// [`operator_kernel`](Self::operator_kernel) for an arithmetic operator, read from the dense
    /// index when both operands are typed.
    pub(crate) fn arith_kernel(
        &self,
        op: ArithOp,
        a: &ResolvedType,
        b: &ResolvedType,
        result: ScalarType,
    ) -> Option<&RowKernel> {
        if let (Some(x), Some(y)) = (resolved_to_scalar(a), resolved_to_scalar(b)) {
            return self.dense_kernel(arith_slot(op), x, y);
        }
        self.null_operand_kernel(op.op_name(), a, Some(b), Some(result))
    }

    /// [`operator_kernel`](Self::operator_kernel) for a comparison operator, read from the dense
    /// index when both operands are typed.
    pub(crate) fn compare_kernel(
        &self,
        op: CmpOp,
        a: &ResolvedType,
        b: &ResolvedType,
    ) -> Option<&RowKernel> {
        if let (Some(x), Some(y)) = (resolved_to_scalar(a), resolved_to_scalar(b)) {
            return self.dense_kernel(cmp_slot(op), x, y);
        }
        self.null_operand_kernel(op.op_name(), a, Some(b), None)
    }

    /// The dense index's kernel at `slot` over `a`, `b`.
    fn dense_kernel(&self, slot: usize, a: ScalarType, b: ScalarType) -> Option<&RowKernel> {
        let dense = self.bin_op_kernels.as_deref()?;
        let r = dense[slot][a as usize][b as usize];
        (r != NO_KERNEL).then(|| self.kernel_of(r))
    }

    /// The kernel of the polymorphic operator row `name` whose argument families are `fams`.
    pub(crate) fn poly_kernel(&self, name: &str, fams: &[&str]) -> &RowKernel {
        for &o in self.named_rows(name) {
            if o.kind != "function" && o.arg_families == fams {
                return &self.row_kernels(o)[0];
            }
        }
        panic!("BUG: no catalog operator {name} over {fams:?}")
    }

    /// The kernel of operator row `name`, the name's only row (the connectives, LIKE and the
    /// regular-expression matches): its resolver has already checked the operands.
    pub(crate) fn sole_kernel(&self, name: &str) -> &RowKernel {
        match self.named_rows(name) {
            [o] if self.row_kernels(o).len() == 1 => &self.row_kernels(o)[0],
            _ => panic!("BUG: catalog operator {name} is not one row with one kernel"),
        }
    }

    /// The one whole-row kernel of polymorphic operator row `desc` (array `||`'s rows).
    pub(crate) fn whole_kernel(&self, desc: &'static OperatorDesc) -> &RowKernel {
        match self.row_kernels(desc) {
            [rk] if rk.whole => rk,
            _ => panic!(
                "BUG: catalog operator {} has no whole-row kernel",
                desc.name
            ),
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

    /// Whether catalog.toml lists `name` in `hand_resolved_functions`.
    pub(crate) fn is_hand_resolved(&self, name: &str) -> bool {
        self.name(name).hand_resolved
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

    // --- the scalar function registrations ----------------------------------------------------

    /// The reserved scalar function registrations, in registration order (an index is a reserved
    /// form's `id`), registered on first use through the public registration a host makes, under
    /// the reserved component: they are live for the rest of the process, so a process that never
    /// resolves through them does not keep them (builtin-registration.md §7 step 6c item 3).
    pub(crate) fn function_registrations(&'static self) -> &'static [Arc<HostFunction>] {
        self.fn_entries.get_or_init(|| {
            let mut r = ExtensionRegistry::seeding_reserved(self);
            for row in RESERVED_FUNCTION_ROWS {
                let f = HostFunction::engine_kernel(
                    row.name,
                    row.args.to_vec(),
                    row.result,
                    row.kernel,
                );
                if let Err(e) = r.register_function(f) {
                    panic!("BUG: registering the reserved function {}: {e}", row.name);
                }
            }
            r.functions
        })
    }

    /// The call forms of the reserved scalar functions of `name` that take `nargs` arguments
    /// positionally, in registration order, each of the reserved tier
    /// ([`RESERVED_TIER`](crate::extension::RESERVED_TIER)): shared, built once with the
    /// registrations.
    pub(crate) fn function_forms(
        &'static self,
        name: &str,
        nargs: usize,
    ) -> &'static [HostCallForm<'static>] {
        let forms = self.fn_forms.get_or_init(|| {
            let mut m: HashMap<&'static str, Vec<Vec<HostCallForm<'static>>>> = HashMap::new();
            for (id, f) in self.function_registrations().iter().enumerate() {
                let f: &'static HostFunction = f;
                let by_arity = m.entry(f.name.as_str()).or_default();
                let n = f.arg_types.len();
                if by_arity.len() <= n {
                    by_arity.resize_with(n + 1, Vec::new);
                }
                by_arity[n].push(HostCallForm::reserved(id, f));
            }
            m
        });
        forms
            .get(name)
            .and_then(|by_arity| by_arity.get(nargs))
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
        t.attach_row_kernels();
        t
    })
}

#[cfg(test)]
mod tests {
    use super::*;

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
                ResolvedType::Json,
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
            ResolvedType::Interval,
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
                ResolvedType::Json,
            ),
            (
                "jsonb_object_agg_unique",
                vec![text.clone(), i32t.clone()],
                &text,
                P::JsonObjectAgg {
                    json: false,
                    unique: true,
                },
                ResolvedType::Jsonb,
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
        let null = ResolvedType::Null;
        let rt = resolved_type_of;
        let uuid = ResolvedType::uuid();
        use ScalarType as S;
        let cases: &[(
            &'static str,
            ResolvedType,
            Option<ResolvedType>,
            Option<S>,
            &str,
        )] = &[
            ("add", rt(S::Int32), Some(rt(S::Int32)), None, "int32_add"),
            (
                "add",
                rt(S::Float32),
                Some(rt(S::Float32)),
                None,
                "float_add",
            ),
            ("neg", rt(S::Int64), None, None, "int64_neg"),
            ("eq", rt(S::Int16), Some(null.clone()), None, "integer_eq"),
            ("eq", uuid.clone(), Some(uuid.clone()), None, "uuid_eq"),
            (
                "sub",
                rt(S::Time),
                Some(null.clone()),
                Some(S::Interval),
                "time_sub",
            ),
            (
                "add",
                null.clone(),
                Some(rt(S::Time)),
                Some(S::Time),
                "interval_add_time",
            ),
            (
                "add",
                rt(S::Interval),
                Some(null.clone()),
                Some(S::Interval),
                "interval_add",
            ),
            (
                "mul",
                rt(S::Interval),
                Some(null.clone()),
                Some(S::Interval),
                "interval_mul",
            ),
            (
                "sub",
                rt(S::Timestamp),
                Some(null.clone()),
                Some(S::Interval),
                "timestamp_sub",
            ),
            ("eq", null.clone(), Some(null.clone()), None, ""),
            ("eq", rt(S::Date), Some(rt(S::Date)), None, ""),
            // A per-pair row (int28pl) runs at its pair.
            ("add", rt(S::Int16), Some(rt(S::Int64)), None, "int64_add"),
        ];
        for (name, a, b, result, want) in cases {
            let got = tier
                .operator_kernel(name, a, b.as_ref(), *result)
                .map_or("", |rk| rk.kernel.name);
            let b = b.as_ref().map(ResolvedType::type_name);
            assert_eq!(
                got,
                *want,
                "operator_kernel({name}, {}, {b:?})",
                a.type_name()
            );
        }
        // The dense index agrees with the keyed one.
        let i32t = rt(S::Int32);
        assert_eq!(
            tier.arith_kernel(ArithOp::Add, &i32t, &i32t, S::Int32)
                .map(|rk| rk.kernel.name),
            Some("int32_add")
        );
        assert_eq!(
            tier.compare_kernel(CmpOp::Lt, &uuid, &uuid)
                .map(|rk| rk.kernel.name),
            Some("uuid_lt")
        );
        assert!(
            tier.compare_kernel(CmpOp::Eq, &rt(S::Date), &rt(S::Date))
                .is_none()
        );
    }
}
