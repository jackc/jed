//! Binding a host registration that names an engine kernel (spec/design/builtin-registration.md §2,
//! §3.2 item 5, D3; extensibility.md §4.2.5) to the built-in node that runs the kernel. The catalog
//! and the registration check are crate::engine_kernel's; the binding of each kernel name to its
//! built-in node kind and evaluation arm is this file's.
//!
//! A registration naming a kernel resolves to the built-in's own node (`RExpr::Arith` for
//! `int64_add`, `RExpr::Casing` for `text_lower`, …), so it is evaluated, charged, folded, planned
//! and estimated exactly as the built-in call is: it pays no callback path. What the registration
//! adds rides on the node's `kreg`: its identity (a persisted expression's dependency, EXPLAIN's
//! label) and a host result type (an integer kernel over a host type of its class). Its facts are
//! the kernel's, so the built-in node's own facts are the registration's (builtin-registration.md
//! D12).

use super::*;
use crate::extension::ExtensionRegistry;

/// What a host registration naming an engine kernel adds to the built-in node it binds to (the
/// node's `kreg`).
#[derive(Clone, Debug)]
pub(crate) struct KernelBinding {
    /// The host function's id in the frozen registry: a persisted expression records it as a
    /// dependency, and the index, CHECK and generation-expression rules read its declarations.
    pub(crate) func: usize,
    /// The call's spelling — the function name, or an operator's symbol when `op` — which EXPLAIN
    /// renders as it renders a callback's call.
    pub(crate) label: String,
    pub(crate) op: bool,
    /// The declared result type when it is a host type: the node computes at the class's carrier
    /// and binds the value to it, with the type's own out-of-range error.
    pub(crate) host_result: Option<HostEntry>,
    /// The call of a database's function definition (executor/funcdef.rs): its persisted uses
    /// name the definition and record no host dependency.
    pub(crate) def: bool,
}

/// The built-in node shape a kernel binds to.
#[derive(Clone, Copy)]
enum Binder {
    /// An integer operator at the class carrier.
    Arith(ArithOp),
    /// Integer negation at the class carrier.
    Neg,
    /// A scalar function; `Some(t)` its fixed result type, `None` the class carrier.
    Scalar(ScalarFunc, Option<ScalarType>),
    /// `upper` (`true`) or `lower`.
    Casing(bool),
    /// An integer conversion (`int16_to_int32` …): a cast node at the target class's carrier, whose
    /// kernel binding makes it a lane-value conversion ([`eval_kernel_int_convert`]).
    IntConvert,
}

/// Every kernel of kernels.toml, bound by name. A test checks the two agree.
const ENGINE_KERNEL_BINDERS: &[(&str, Binder)] = &[
    ("int16_add", Binder::Arith(ArithOp::Add)),
    ("int16_sub", Binder::Arith(ArithOp::Sub)),
    ("int16_mul", Binder::Arith(ArithOp::Mul)),
    ("int16_div", Binder::Arith(ArithOp::Div)),
    ("int16_mod", Binder::Arith(ArithOp::Mod)),
    ("int16_neg", Binder::Neg),
    ("int16_abs", Binder::Scalar(ScalarFunc::Abs, None)),
    ("int16_to_int32", Binder::IntConvert),
    ("int16_to_int64", Binder::IntConvert),
    ("int32_add", Binder::Arith(ArithOp::Add)),
    ("int32_sub", Binder::Arith(ArithOp::Sub)),
    ("int32_mul", Binder::Arith(ArithOp::Mul)),
    ("int32_div", Binder::Arith(ArithOp::Div)),
    ("int32_mod", Binder::Arith(ArithOp::Mod)),
    ("int32_neg", Binder::Neg),
    ("int32_abs", Binder::Scalar(ScalarFunc::Abs, None)),
    ("int32_to_int16", Binder::IntConvert),
    ("int32_to_int64", Binder::IntConvert),
    ("int64_add", Binder::Arith(ArithOp::Add)),
    ("int64_sub", Binder::Arith(ArithOp::Sub)),
    ("int64_mul", Binder::Arith(ArithOp::Mul)),
    ("int64_div", Binder::Arith(ArithOp::Div)),
    ("int64_mod", Binder::Arith(ArithOp::Mod)),
    ("int64_neg", Binder::Neg),
    ("int64_abs", Binder::Scalar(ScalarFunc::Abs, None)),
    ("int64_to_int16", Binder::IntConvert),
    ("int64_to_int32", Binder::IntConvert),
    ("text_lower", Binder::Casing(false)),
    ("text_upper", Binder::Casing(true)),
    (
        "text_length",
        Binder::Scalar(ScalarFunc::Length, Some(ScalarType::Int32)),
    ),
    (
        "text_concat",
        Binder::Scalar(ScalarFunc::TextConcat, Some(ScalarType::Text)),
    ),
    (
        "text_btrim",
        Binder::Scalar(ScalarFunc::Btrim, Some(ScalarType::Text)),
    ),
    (
        "text_ltrim",
        Binder::Scalar(ScalarFunc::Ltrim, Some(ScalarType::Text)),
    ),
    (
        "text_rtrim",
        Binder::Scalar(ScalarFunc::Rtrim, Some(ScalarType::Text)),
    ),
    (
        "text_substr",
        Binder::Scalar(ScalarFunc::Substr, Some(ScalarType::Text)),
    ),
];

/// Build the built-in node that runs the kernel `binder` over the resolved arguments; `carrier` is
/// the integer scalar the result is computed and range-checked at (an integer kernel's class), and
/// is unused by a kernel whose result is a built-in type of its own.
fn bind(binder: Binder, args: Vec<RExpr>, carrier: ScalarType, kreg: Box<KernelBinding>) -> RExpr {
    let mut args = args.into_iter();
    let mut next = || Box::new(args.next().expect("the kernel's arity"));
    match binder {
        Binder::Arith(op) => RExpr::Arith {
            op,
            lhs: next(),
            rhs: next(),
            result: carrier,
            kreg: Some(kreg),
        },
        Binder::Neg => RExpr::Neg {
            operand: next(),
            result: carrier,
            kreg: Some(kreg),
        },
        Binder::Casing(upper) => RExpr::Casing {
            upper,
            arg: next(),
            kreg: Some(kreg),
        },
        Binder::Scalar(func, result) => RExpr::ScalarFunc {
            func,
            args: args.collect(),
            result: result.unwrap_or(carrier),
            immutable: true,
            volatile: false,
            kreg: Some(kreg),
        },
        Binder::IntConvert => RExpr::Cast {
            inner: next(),
            target: carrier,
            typmod: None,
            varchar_len: None,
            trap: TrapClass::May,
            temporal: None,
            kreg: Some(kreg),
        },
    }
}

/// Bind a call of host function `id`, which names an engine kernel, to the built-in node that runs
/// the kernel ([`host_call_node`]'s form for such a function). Its own never-inlined frame: a host
/// call node is built on the recursive path of an operator chain (spec/design/cost.md §7.1).
#[inline(never)]
pub(crate) fn engine_kernel_call_node(
    registry: &ExtensionRegistry,
    id: usize,
    label: &str,
    args: Vec<RExpr>,
    op: bool,
) -> (RExpr, ResolvedType) {
    let f = registry.function(id);
    let k = f.ekernel.expect("a function naming an engine kernel");
    let host_result = match &f.result {
        SigType::Host(_) => registry.sig_entry(&f.result),
        SigType::Scalar(_) => None,
    };
    let carrier = match (&host_result, &f.result) {
        (Some(e), _) => e.carrier(),
        (None, SigType::Scalar(s)) => *s,
        (None, SigType::Host(_)) => unreachable!("a host result has its entry"),
    };
    let kreg = Box::new(KernelBinding {
        func: id,
        label: label.to_string(),
        op,
        host_result,
        def: f.def.is_some(),
    });
    let binder = ENGINE_KERNEL_BINDERS
        .iter()
        .find(|(name, _)| *name == k.name)
        .map(|(_, b)| *b)
        .expect("every catalog kernel has a binder");
    (
        bind(binder, args, carrier, kreg),
        sig_resolved(registry, &f.result),
    )
}

impl KernelBinding {
    /// An integer kernel's result as the node's declared type: `n` bound to the host result type,
    /// whose own out-of-range error replaces the class carrier's (22003), as the type's class check
    /// reports it (host-types.md §2.1). `self.host_result` is set.
    #[inline(never)]
    pub(crate) fn int_result(&self, r: Result<i64>) -> Result<Value> {
        let e = self.host_result.as_ref().expect("a host result");
        match r {
            Ok(n) => Ok(crate::host_type::host_int_value_of(e, n)),
            Err(err) if err.state == SqlState::NumericValueOutOfRange => Err(e.out_of_range()),
            Err(err) => Err(err),
        }
    }
}

/// The integer a kernel argument holds: a built-in integer's, or an integer-class host value's
/// (the kernel computes over the class carrier).
pub(crate) fn kernel_int_arg(v: &Value) -> Option<i64> {
    match v {
        Value::Int(n) => Some(*n),
        Value::Host(h) => h.as_int(),
        _ => None,
    }
}

impl KernelBinding {
    /// An integer kernel's outcome as the node's declared type: a built-in integer's `Value::Int`,
    /// or a host result's [`int_result`](Self::int_result).
    fn finish_int(&self, r: Result<i64>) -> Result<Value> {
        if self.host_result.is_some() {
            self.int_result(r)
        } else {
            r.map(Value::Int)
        }
    }
}

/// An integer conversion kernel's evaluation (`int16_to_int32` …, an `RExpr::Cast` bound from a
/// registration) over a non-NULL value: the source's lane value, checked against the target class's
/// carrier `result` (22003, the host result type's own error over one), bound to the declared
/// result.
#[inline(never)]
pub(crate) fn eval_kernel_int_convert(
    k: &KernelBinding,
    v: &Value,
    result: ScalarType,
) -> Result<Value> {
    let n = kernel_int_arg(v).expect("an integer conversion kernel's operand");
    k.finish_int(
        Some(n)
            .filter(|x| result.in_range(*x))
            .ok_or_else(|| overflow(result)),
    )
}

/// `-v` for an integer kernel (`int*_neg`): computed and range-checked at the class carrier
/// `result`, exactly as `RExpr::Neg` over an integer, then bound to the declared result type.
#[inline(never)]
pub(crate) fn eval_kernel_neg(k: &KernelBinding, v: Value, result: ScalarType) -> Result<Value> {
    if matches!(v, Value::Null) {
        return Ok(Value::Null);
    }
    let n = kernel_int_arg(&v).expect("an integer kernel's operand");
    k.finish_int(
        n.checked_neg()
            .filter(|x| result.in_range(*x))
            .ok_or_else(|| overflow(result)),
    )
}

/// `a op b` for an integer kernel (`int*_add`, …): the operands' integers, computed and
/// range-checked at the class carrier `result` exactly as `RExpr::Arith` over integers, then bound
/// to the declared result type. Neither operand is NULL.
#[inline(never)]
pub(crate) fn eval_kernel_arith(
    k: &KernelBinding,
    op: ArithOp,
    a: &Value,
    b: &Value,
    result: ScalarType,
) -> Result<Value> {
    let x = kernel_int_arg(a).expect("an integer kernel's operand");
    let y = kernel_int_arg(b).expect("an integer kernel's operand");
    k.finish_int(eval_arith(op, x, y, result).map(|v| match v {
        Value::Int(n) => n,
        _ => unreachable!("integer arithmetic yields an integer"),
    }))
}

/// A scalar function kernel's call over its evaluated, non-NULL arguments: an integer-class host
/// argument is read as its integer (the kernel computes over the class carrier), and `abs`
/// (`int*_abs`) is computed here, range-checked at the class carrier `result` exactly as the
/// built-in's, then bound to the declared result type. `None` for every other function, which the
/// built-in arm then runs over the converted arguments.
#[inline(never)]
pub(crate) fn eval_kernel_scalar(
    k: &KernelBinding,
    func: ScalarFunc,
    vals: &mut [Value],
    result: ScalarType,
) -> Option<Result<Value>> {
    for v in vals.iter_mut() {
        if let Value::Host(h) = v
            && let Some(n) = h.as_int()
        {
            *v = Value::Int(n);
        }
    }
    if !matches!(func, ScalarFunc::Abs) {
        return None;
    }
    let n = kernel_int_arg(&vals[0]).expect("an integer kernel's operand");
    Some(
        k.finish_int(
            n.checked_abs()
                .filter(|x| result.in_range(*x))
                .ok_or_else(|| overflow(result)),
        ),
    )
}

impl RExpr {
    /// The engine-kernel registration this built-in node was bound from, if any.
    pub(crate) fn kreg(&self) -> Option<&KernelBinding> {
        match self {
            RExpr::Arith { kreg, .. }
            | RExpr::Neg { kreg, .. }
            | RExpr::ScalarFunc { kreg, .. }
            | RExpr::Casing { kreg, .. }
            | RExpr::Cast { kreg, .. } => kreg.as_deref(),
            _ => None,
        }
    }
}

/// Whether two nodes' kernel bindings are the same registration (or both absent), so an index
/// expression over one host function's kernel call never matches another's.
pub(crate) fn kreg_equal(a: &RExpr, b: &RExpr) -> bool {
    match (a.kreg(), b.kreg()) {
        (None, None) => true,
        (Some(x), Some(y)) => x.func == y.func,
        _ => false,
    }
}

/// A kernel-bound node's arguments in call order: an operator node's operands, a unary node's
/// operand, a function node's arguments.
pub(crate) fn kernel_args(e: &RExpr) -> Vec<&RExpr> {
    match e {
        RExpr::Arith { lhs, rhs, .. } => vec![lhs, rhs],
        RExpr::Neg { operand, .. } => vec![operand],
        RExpr::Casing { arg, .. } => vec![arg],
        RExpr::Cast { inner, .. } => vec![inner],
        RExpr::ScalarFunc { args, .. } => args.iter().collect(),
        _ => Vec::new(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    // The hand-written binders bind exactly the kernels the shared catalog lists.
    #[test]
    fn engine_kernel_binders_match_catalog() {
        let mut catalog: Vec<&str> = crate::kernels_gen::ENGINE_KERNEL_ROWS
            .iter()
            .map(|k| k.name)
            .collect();
        let mut bound: Vec<&str> = ENGINE_KERNEL_BINDERS.iter().map(|(n, _)| *n).collect();
        catalog.sort_unstable();
        bound.sort_unstable();
        assert_eq!(bound, catalog);
    }
}

/// Run function `f` (id `id`), which names an engine kernel, over evaluated values: a database
/// aggregate's transition or final function (executor/opdef.rs), called per row outside a call
/// node. It computes and charges exactly what the kernel's built-in node does over column
/// references (no argument charges a thing): the node's own weight, then its arm over the values.
/// `host_result` is the entry of its host result type, if any; `prop` the environment's casing
/// table, which a casing kernel reads.
pub(crate) fn engine_kernel_values(
    f: &crate::extension::HostFunction,
    id: usize,
    host_result: Option<HostEntry>,
    mut vals: Vec<Value>,
    prop: Option<&crate::collation::PropertyTable>,
    m: &mut Meter,
) -> Result<Value> {
    let k = f.ekernel.expect("a function naming an engine kernel");
    let carrier = match (&host_result, &f.result) {
        (Some(e), _) => e.carrier(),
        (None, SigType::Scalar(s)) => *s,
        (None, SigType::Host(_)) => unreachable!("a host result has its entry"),
    };
    let kb = KernelBinding {
        func: id,
        label: f.name.clone(),
        op: false,
        host_result,
        def: f.def.is_some(),
    };
    let binder = ENGINE_KERNEL_BINDERS
        .iter()
        .find(|(name, _)| *name == k.name)
        .map(|(_, b)| *b)
        .expect("every catalog kernel has a binder");
    let any_null = vals.iter().any(|v| matches!(v, Value::Null));
    match binder {
        Binder::Arith(op) => {
            m.charge(operator_cost(op.op_name()));
            if any_null {
                return Ok(Value::Null);
            }
            eval_kernel_arith(&kb, op, &vals[0], &vals[1], carrier)
        }
        Binder::Neg => {
            m.charge(operator_cost("neg"));
            let v = std::mem::replace(&mut vals[0], Value::Null);
            eval_kernel_neg(&kb, v, carrier)
        }
        Binder::Casing(upper) => {
            m.charge(COSTS.operator_eval);
            match &vals[0] {
                Value::Null => Ok(Value::Null),
                Value::Text(s) => Ok(Value::Text(crate::collation::fold_case(s, upper, prop))),
                _ => unreachable!("a casing kernel takes text"),
            }
        }
        Binder::IntConvert => {
            m.charge(COSTS.operator_eval);
            if any_null {
                return Ok(Value::Null);
            }
            eval_kernel_int_convert(&kb, &vals[0], carrier)
        }
        Binder::Scalar(func, result) => {
            m.charge(COSTS.operator_eval);
            if any_null {
                return Ok(Value::Null);
            }
            let result = result.unwrap_or(carrier);
            if let Some(r) = eval_kernel_scalar(&kb, func, &mut vals, result) {
                return r;
            }
            kernel_scalar_values(func, &vals, m)
        }
    }
}

/// A text kernel's built-in function over its non-NULL values (the arms `RExpr::ScalarFunc`
/// evaluates for the kernels kernels.toml binds), its arguments never constant.
fn kernel_scalar_values(func: ScalarFunc, vals: &[Value], m: &mut Meter) -> Result<Value> {
    let trim = |left: bool, right: bool| -> Result<Value> {
        if let (Value::Bytea(b), Some(Value::Bytea(set))) = (&vals[0], vals.get(1)) {
            return Ok(Value::Bytea(trim_bytes(b, set, left, right)));
        }
        let s = match &vals[0] {
            Value::Text(s) => s,
            _ => unreachable!("a trim kernel takes text or bytea"),
        };
        let set = match vals.get(1) {
            Some(Value::Text(c)) => c.as_str(),
            Some(_) => unreachable!("a trim kernel's set is text"),
            None => " ",
        };
        Ok(Value::Text(trim_chars(s, set, left, right)))
    };
    match func {
        ScalarFunc::Length => match &vals[0] {
            Value::Text(s) => Ok(Value::Int(s.chars().count() as i64)),
            Value::Bpchar(s) => Ok(Value::Int(
                crate::value::bpchar_trim(s).chars().count() as i64
            )),
            Value::Bytea(b) => Ok(Value::Int(b.len() as i64)),
            _ => unreachable!("a length kernel takes text or bytea"),
        },
        ScalarFunc::Substr => {
            let start = int_value(&vals[1]);
            let count = vals.get(2).map(int_value);
            match &vals[0] {
                Value::Text(s) => Ok(Value::Text(substr_chars(s, start, count)?)),
                Value::Bytea(b) => Ok(Value::Bytea(substr_bytes(b, start, count)?)),
                _ => unreachable!("a substr kernel takes text or bytea"),
            }
        }
        ScalarFunc::Btrim => trim(true, true),
        ScalarFunc::Ltrim => trim(true, false),
        ScalarFunc::Rtrim => trim(false, true),
        ScalarFunc::TextConcat => {
            let out = match (&vals[0], &vals[1]) {
                (Value::Text(a), Value::Text(b)) => {
                    let mut out = String::with_capacity(a.len() + b.len());
                    out.push_str(a);
                    out.push_str(b);
                    Value::Text(out)
                }
                _ => unreachable!("a concatenation kernel takes (text, text)"),
            };
            charge_output(m, &out)?;
            Ok(out)
        }
        _ => unreachable!("kernels.toml binds no other scalar function"),
    }
}
