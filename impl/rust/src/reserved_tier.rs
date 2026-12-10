//! The reserved component's tier of function and operator registrations (builtin-registration.md §7
//! step 6a): every catalog.toml row — operator, scalar function, aggregate, set-returning and window
//! function — and every name resolved by hand, registered by the generated
//! [`register_catalog_rows`](crate::operators::register_catalog_rows), which a builder's
//! `with_builtins` runs. Resolution reads a statement's registry
//! ([`ExtensionRegistry::reserved_tier`](crate::extension::ExtensionRegistry::reserved_tier)), never
//! a generated table; the tier answers the reserved component's part of each question, the host
//! components' and the database's definitions answering theirs after it (D1). Every operator row,
//! every scalar function row no resolver hook types and every window row names its engine kernels
//! (kernels.toml builtin, §7 step 6c item 1 (a)–(c)), attached to the row here
//! ([`ReservedTier::kernel_at`], [`ReservedTier::operator_kernel`],
//! [`ReservedTier::window_kernel_at`]) and bound by name (executor/engine_kernel.rs); the other
//! rows' arms (the aggregates', §8 item 12, and the hooked rows') are still chosen by their
//! resolvers. Either way a registered row binds the node or plan it bound before, and it is still
//! registered by an internal call (§5 item 4). Each name a dedicated resolver types
//! is registered with its resolver hook (§7 step 6b, kernels.toml `[[resolver_hook]]`,
//! [`register_resolver_hooks`]), so the tier alone answers what owns a call.
//!
//! Like a built-in type's entry (§3.6 item 2), the tier is built once per process and the same tier
//! is registered into every builder, so building an environment does not grow with the catalog. It
//! is immutable once built.

use std::collections::HashMap;
use std::sync::OnceLock;

use crate::executor::{
    ArithOp, CmpOp, FuncKind, ResolvedType, ResolverHook, RowKernel, WindowKernel, family_matches,
    family_param_type, is_array_slot, is_element_slot, is_ordered_set_aggregate_name,
    is_range_ctor_name, kernel_binder, object_agg_classify, polymorphic_slot_kind,
    register_resolver_hooks, resolved_to_scalar, resolved_type_of, scalar_result_type,
    window_kernel_plan,
};
use crate::kernels_gen::{ENGINE_KERNEL_ROWS, EngineKernelRow};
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
    /// The operator rows' kernels at the concrete argument types each row runs at, by row name and
    /// the types' indexes (`NO_TYPE` for a unary row's absent second operand), each a packed
    /// [`kernel_ref`] ([`index_operator_kernels`](Self::index_operator_kernels);
    /// builtin-registration.md §7 step 6c item 1 (b)).
    op_kernels: HashMap<(&'static str, u8, u8), u32>,
    /// `op_kernels`' entries for the arithmetic and comparison operators (`+ - * / %`, `= <> < > <=
    /// >=`) by [`bin_op_slot`] and the two operand types, so resolving the commonest operators reads
    /// an array rather than hashing; `NO_KERNEL` where no row runs.
    bin_op_kernels: Option<Box<BinOpKernels>>,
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
        for k in ENGINE_KERNEL_ROWS {
            if k.window {
                self.attach_window_kernel(k);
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

    /// Index every operator row with concrete argument families by the scalar type tuples it runs
    /// at: every tuple of its families' types, or, for a row whose operands promote to one common
    /// type first (`arg_resolution = "promote"`), each type with itself (verify.rb check 28's
    /// tuples). A polymorphic row is looked up by its families ([`poly_kernel`](Self::poly_kernel)).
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
            let promoting = o.arg_resolution == "promote"
                && o.arity == 2
                && o.arg_families[0] == o.arg_families[1];
            let mut tuples: Vec<(ScalarType, Option<ScalarType>)> = Vec::new();
            if o.arity == 1 {
                tuples.extend(members(o.arg_families[0]).into_iter().map(|a| (a, None)));
            } else if promoting {
                tuples.extend(members(o.arg_families[0]).into_iter().map(|a| (a, Some(a))));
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

    /// The kernel of operator row `name` (catalog.toml's internal name: `add`, `eq`, …) at the types
    /// the row runs at — a promoting row's operands already promoted to one type — `b` absent for a
    /// unary row; `None` when no row of `name` runs at them (a comparison over a type the catalog has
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
            // The NULL operand takes its sibling's type in a promoting row, else its family's
            // parameter type.
            let promoting = o.arity == 2
                && o.arg_resolution == "promote"
                && o.arg_families[0] == o.arg_families[1];
            let bound: Vec<ResolvedType> = tys
                .iter()
                .enumerate()
                .map(|(j, t)| {
                    if !matches!(t, ResolvedType::Null) {
                        t.clone()
                    } else if promoting {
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
                "interval_mul_integer",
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
            // A promoting row runs at one type.
            ("add", rt(S::Int16), Some(rt(S::Int64)), None, ""),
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
