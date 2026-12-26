//! The partial-index predicate-implication prover (spec/design/indexes.md §9.1): does a query's
//! WHERE (a list of filter expressions, each an AND-chain) imply a partial index's predicate? A
//! deterministic, bounded subset of PostgreSQL's `predtest.c`. Sound-if-incomplete: `false` means
//! "not proven", which only costs the index (a correct full scan + residual filter).
//!
//! The filter is in GLOBAL column coordinates; the predicate is table-local and is matched shifted by
//! `offset` (the relation's global column base), exactly as [`rexpr_eq_shifted`] does.

use super::*;
use std::borrow::Cow;
use std::cmp::Ordering;

/// The prover's step budget (indexes.md §9.1): every invocation of one of its three procedures
/// consumes one step, and an exhausted budget answers "not proven".
const IMPLICATION_STEP_BUDGET: usize = 10_000;
/// The largest `x = ANY(array)` premise the prover expands (PostgreSQL's `MAX_SAOP_ARRAY_SIZE`).
const IMPLICATION_MAX_ARRAY: usize = 100;

/// Does the conjunction of `filters` imply the partial-index predicate `pred` (indexes.md §9.1)?
pub(crate) fn filters_imply_predicate(filters: &[&RExpr], pred: &RExpr, offset: usize) -> bool {
    let mut conjuncts = Vec::new();
    for f in filters {
        flatten_and(f, &mut conjuncts);
    }
    let mut prover = Prover {
        offset,
        steps: IMPLICATION_STEP_BUDGET,
    };
    prover.implied_by_conjuncts(&conjuncts, pred)
}

/// The single-filter form of [`filters_imply_predicate`].
pub(crate) fn filter_implies_predicate(filter: &RExpr, pred: &RExpr, offset: usize) -> bool {
    filters_imply_predicate(&[filter], pred, offset)
}

/// Whether `pred` (table-local) is NULL-rejecting (indexes.md §9.3): never TRUE for a row whose every
/// column is NULL, as for a NULL-extended outer-join row. A syntactic, conservative test.
pub(crate) fn predicate_rejects_null(pred: &RExpr) -> bool {
    let bare = |e: &RExpr| matches!(e, RExpr::Column(_));
    match pred {
        RExpr::And(a, b, _) => predicate_rejects_null(a) || predicate_rejects_null(b),
        RExpr::Or(a, b, _) => predicate_rejects_null(a) && predicate_rejects_null(b),
        RExpr::InList(operands) => operands.iter().all(predicate_rejects_null),
        RExpr::Compare { lhs, rhs, .. } => bare(lhs) || bare(rhs),
        RExpr::IsNull {
            operand,
            negated: true,
            ..
        } => bare(operand),
        RExpr::Column(_) => true,
        RExpr::Not(inner, _) => bare(inner),
        RExpr::Quantified {
            all: false, lhs, ..
        } => bare(lhs),
        RExpr::Like { lhs, .. } | RExpr::Regex { lhs, .. } => bare(lhs),
        _ => false,
    }
}

fn flatten_and<'a>(e: &'a RExpr, out: &mut Vec<&'a RExpr>) {
    if let RExpr::And(l, r, _) = e {
        flatten_and(l, out);
        flatten_and(r, out);
    } else {
        out.push(e);
    }
}

/// A comparison constant the prover can order: one scalar family, compared within its own variant
/// (and integer against decimal, by value). A bound parameter's value is owned; a literal's is
/// borrowed.
enum ProverConst<'a> {
    Int(i64),
    Text(Cow<'a, str>),
    Decimal(Cow<'a, Decimal>),
    Date(i32),
    Time(i64),
    Timestamp(i64),
    Timestamptz(i64),
    Bool(bool),
    /// A host type's constant (named by its type), ordered by its class: an integer class
    /// numerically, a bytes class by its body (layout-classes.md §13.1).
    HostInt(Cow<'a, str>, i64),
    HostBytes(Cow<'a, str>, Cow<'a, [u8]>),
}

impl<'a> ProverConst<'a> {
    fn from_rexpr(e: &'a RExpr) -> Option<Self> {
        Some(match e {
            RExpr::ConstInt(n, _) => ProverConst::Int(*n),
            RExpr::ConstText(s) => ProverConst::Text(Cow::Borrowed(s)),
            RExpr::ConstDecimal(d) => ProverConst::Decimal(Cow::Borrowed(d)),
            RExpr::ConstDate(d) => ProverConst::Date(*d),
            RExpr::ConstTime(t) => ProverConst::Time(*t),
            RExpr::ConstTimestamp(t) => ProverConst::Timestamp(*t),
            RExpr::ConstTimestamptz(t) => ProverConst::Timestamptz(*t),
            RExpr::ConstBool(b) => ProverConst::Bool(*b),
            RExpr::ConstHost(v) => return Self::from_value(v),
            _ => return None,
        })
    }

    fn from_value(v: &'a Value) -> Option<Self> {
        Some(match v {
            Value::Int(n) => ProverConst::Int(*n),
            Value::Text(s) => ProverConst::Text(Cow::Borrowed(s)),
            Value::Decimal(d) => ProverConst::Decimal(Cow::Borrowed(d)),
            Value::Date(d) => ProverConst::Date(*d),
            Value::Time(t) => ProverConst::Time(*t),
            Value::Timestamp(t) => ProverConst::Timestamp(*t),
            Value::Timestamptz(t) => ProverConst::Timestamptz(*t),
            Value::Bool(b) => ProverConst::Bool(*b),
            // The preloaded uuid's inline value, a bytes-class host constant (host-types.md §2.2).
            Value::Uuid(u) => ProverConst::HostBytes(Cow::Borrowed("uuid"), Cow::Borrowed(u)),
            // A bytea constant is no prover constant, as before bytea was a preloaded type
            // (indexes.md §9.1 has no bytea family; layout-classes.md §13.7 item 4).
            Value::Bytea(_) => return None,
            // An integer- or bool-class host constant: its lane integer under its type's name.
            // A float, decimal, interval or jsonb class's value is no prover constant (a follow-on).
            Value::Host(h) if h.carried().is_some() => return None,
            Value::Host(h) => match h.inline_num() {
                Some(n) => ProverConst::HostInt(Cow::Borrowed(h.type_name()), n),
                // A custom-key value's bytes are not its order, and a non-comparable value has
                // none (host-types.md §2.3): no prover constant.
                None if h.ty.custom_key() || !h.ty.comparable() => return None,
                None => {
                    ProverConst::HostBytes(Cow::Borrowed(h.type_name()), Cow::Borrowed(h.body()))
                }
            },
            _ => return None,
        })
    }

    fn into_owned(self) -> ProverConst<'static> {
        use ProverConst::*;
        match self {
            Int(n) => Int(n),
            Text(s) => Text(Cow::Owned(s.into_owned())),
            Decimal(d) => Decimal(Cow::Owned(d.into_owned())),
            Date(d) => Date(d),
            Time(t) => Time(t),
            Timestamp(t) => Timestamp(t),
            Timestamptz(t) => Timestamptz(t),
            Bool(b) => Bool(b),
            HostInt(t, n) => HostInt(Cow::Owned(t.into_owned()), n),
            HostBytes(t, b) => HostBytes(Cow::Owned(t.into_owned()), Cow::Owned(b.into_owned())),
        }
    }

    /// The order of two constants of the same family, or of an integer and a decimal (by value);
    /// `None` across any other pair of families (never compared).
    fn cmp(&self, other: &Self) -> Option<Ordering> {
        use ProverConst::*;
        Some(match (self, other) {
            (Int(a), Int(b)) => a.cmp(b),
            (Text(a), Text(b)) => a.as_bytes().cmp(b.as_bytes()),
            (Decimal(a), Decimal(b)) => a.cmp_value(b),
            (Int(a), Decimal(b)) => crate::decimal::Decimal::from_i64(*a).cmp_value(b),
            (Decimal(a), Int(b)) => a.cmp_value(&crate::decimal::Decimal::from_i64(*b)),
            (Date(a), Date(b)) => a.cmp(b),
            (Time(a), Time(b)) => a.cmp(b),
            (Timestamp(a), Timestamp(b)) => a.cmp(b),
            (Timestamptz(a), Timestamptz(b)) => a.cmp(b),
            (Bool(a), Bool(b)) => a.cmp(b),
            (HostInt(ta, a), HostInt(tb, b)) if ta == tb => a.cmp(b),
            (HostBytes(ta, a), HostBytes(tb, b)) if ta == tb => a.cmp(b),
            _ => return None,
        })
    }
}

/// Where a premise atom's constant comes from: a literal, or a bound parameter `$N` read only when
/// the comparison needs its value (estimator.md §6.1).
#[derive(Clone, Copy)]
enum ConstSrc<'a> {
    Lit(&'a RExpr),
    Param(usize),
    /// The `true` / `false` of a bare boolean atom.
    Bool(bool),
}

impl<'a> ConstSrc<'a> {
    fn of(e: &'a RExpr) -> Option<Self> {
        match e {
            RExpr::Param(i) => Some(ConstSrc::Param(*i)),
            _ => ProverConst::from_rexpr(e).map(|_| ConstSrc::Lit(e)),
        }
    }

    /// The constant; a parameter reads its bound value (`None` in a probe frame, which marks the
    /// statement parameter-sensitive, and for a NULL or non-prover value).
    fn read(self) -> Option<ProverConst<'a>> {
        match self {
            ConstSrc::Lit(e) => ProverConst::from_rexpr(e),
            ConstSrc::Bool(b) => Some(ProverConst::Bool(b)),
            ConstSrc::Param(i) => {
                let v = plan_params::param_bound_value(i)?;
                ProverConst::from_value(&v).map(ProverConst::into_owned)
            }
        }
    }
}

/// A comparison atom `operand op const` (indexes.md §9.1): a comparison with a prover constant or
/// a parameter on one side (normalized to the right, the operator flipped when it is on the left;
/// the right side tried first), `NOT` of one (the operator negated), a bare column (`col = true`),
/// or `NOT` of a bare column (`col = false`). `c_order` is whether the comparison carried no
/// collation — only then may an ordering operator take part in a proof.
#[derive(Clone, Copy)]
struct Atom<'a> {
    operand: &'a RExpr,
    op: CmpOp,
    value: ConstSrc<'a>,
    c_order: bool,
}

fn comparison_atom(w: &RExpr) -> Option<Atom<'_>> {
    match w {
        RExpr::Compare {
            op,
            lhs,
            rhs,
            collation,
            ..
        } => {
            let c_order = collation.is_none();
            if let Some(value) = ConstSrc::of(rhs) {
                return Some(Atom {
                    operand: lhs,
                    op: *op,
                    value,
                    c_order,
                });
            }
            ConstSrc::of(lhs).map(|value| Atom {
                operand: rhs,
                op: flip_cmp(*op),
                value,
                c_order,
            })
        }
        RExpr::Column(_) => Some(Atom {
            operand: w,
            op: CmpOp::Eq,
            value: ConstSrc::Bool(true),
            c_order: true,
        }),
        RExpr::Not(inner, _) => match inner.as_ref() {
            RExpr::Column(_) => Some(Atom {
                operand: inner,
                op: CmpOp::Eq,
                value: ConstSrc::Bool(false),
                c_order: true,
            }),
            RExpr::Compare { .. } => comparison_atom(inner).map(|a| Atom {
                op: negate_cmp(a.op),
                ..a
            }),
            _ => None,
        },
        _ => None,
    }
}

/// Does `x op1 c1` (TRUE) imply `x op2 c2`, given `ord = cmp(c1, c2)`? PostgreSQL's btree
/// implication table (predtest.c `BT_implic_table`), over a total order.
fn comparison_implies(op1: CmpOp, op2: CmpOp, ord: Ordering) -> bool {
    use CmpOp::*;
    use Ordering::*;
    match op1 {
        Eq => match op2 {
            Eq => ord == Equal,
            Ne => ord != Equal,
            Lt => ord == Less,
            Le => ord != Greater,
            Gt => ord == Greater,
            Ge => ord != Less,
        },
        Lt => matches!(op2, Lt | Le | Ne) && ord != Greater,
        Le => match op2 {
            Lt | Ne => ord == Less,
            Le => ord != Greater,
            _ => false,
        },
        Gt => matches!(op2, Gt | Ge | Ne) && ord != Less,
        Ge => match op2 {
            Gt | Ne => ord == Greater,
            Ge => ord != Less,
            _ => false,
        },
        Ne => op2 == Ne && ord == Equal,
    }
}

/// Does `x op1 c1` (TRUE) make `x op2 c2` FALSE, given `ord = cmp(c1, c2)`? PostgreSQL's btree
/// refutation table (predtest.c `BT_refute_table`): `x` is non-NULL, so the predicate is FALSE
/// exactly when it is not TRUE.
fn comparison_refutes(op1: CmpOp, op2: CmpOp, ord: Ordering) -> bool {
    use CmpOp::*;
    use Ordering::*;
    match op1 {
        Eq => !comparison_implies(Eq, op2, ord),
        Lt => matches!(op2, Eq | Ge | Gt) && ord != Greater,
        Le => match op2 {
            Eq | Ge => ord == Less,
            Gt => ord != Greater,
            _ => false,
        },
        Gt => matches!(op2, Lt | Le | Eq) && ord != Less,
        Ge => match op2 {
            Lt => ord != Less,
            Le | Eq => ord == Greater,
            _ => false,
        },
        Ne => op2 == Eq && ord == Equal,
    }
}

struct Prover {
    offset: usize,
    steps: usize,
}

/// Whether the prover's descent through `p` (AND / OR / NOT / IN-list / comparison / NULL test)
/// reaches a sub-expression structurally equal to `x` — the gate before a parameter premise is
/// read: without such an atom no proof could use the value.
fn mentions(p: &RExpr, x: &RExpr, offset: usize) -> bool {
    if rexpr_eq_shifted(x, p, offset) {
        return true;
    }
    match p {
        RExpr::And(a, b, _) | RExpr::Or(a, b, _) => {
            mentions(a, x, offset) || mentions(b, x, offset)
        }
        RExpr::InList(operands) => operands.iter().any(|o| mentions(o, x, offset)),
        RExpr::Not(inner, _) => mentions(inner, x, offset),
        RExpr::Compare { lhs, rhs, .. } => {
            rexpr_eq_shifted(x, lhs, offset) || rexpr_eq_shifted(x, rhs, offset)
        }
        RExpr::IsNull { operand, .. } => rexpr_eq_shifted(x, operand, offset),
        _ => false,
    }
}

/// A premise's constant, read for a proof against `p`: a parameter is read only when `p` mentions
/// the premise's operand.
fn premise_value<'a>(a: &Atom<'a>, p: &RExpr, offset: usize) -> Option<ProverConst<'a>> {
    if matches!(a.value, ConstSrc::Param(_)) && !mentions(p, a.operand, offset) {
        return None;
    }
    a.value.read()
}

impl Prover {
    fn tick(&mut self) -> bool {
        if self.steps == 0 {
            return false;
        }
        self.steps -= 1;
        true
    }

    /// Procedure 1 — the filter's top-level conjunct list `ws` implies `p`.
    fn implied_by_conjuncts(&mut self, ws: &[&RExpr], p: &RExpr) -> bool {
        if !self.tick() {
            return false;
        }
        if let RExpr::And(a, b, _) = p {
            return self.implied_by_conjuncts(ws, a) && self.implied_by_conjuncts(ws, b);
        }
        for w in ws {
            if self.clause_implies(w, p) {
                return true;
            }
        }
        if let RExpr::Or(a, b, _) = p {
            return self.implied_by_conjuncts(ws, a) || self.implied_by_conjuncts(ws, b);
        }
        if let RExpr::InList(operands) = p {
            return operands.iter().any(|o| self.implied_by_conjuncts(ws, o));
        }
        if let RExpr::Not(q, _) = p {
            return self.refuted_by_conjuncts(ws, q);
        }
        false
    }

    /// Procedure 1′ — the filter's top-level conjunct list `ws` makes `q` FALSE, so implies
    /// `NOT q` (PostgreSQL pushes `NOT` down before proving; this is that push, taken lazily).
    fn refuted_by_conjuncts(&mut self, ws: &[&RExpr], q: &RExpr) -> bool {
        if !self.tick() {
            return false;
        }
        match q {
            RExpr::Or(a, b, _) => {
                return self.refuted_by_conjuncts(ws, a) && self.refuted_by_conjuncts(ws, b);
            }
            RExpr::InList(operands) => {
                return operands.iter().all(|o| self.refuted_by_conjuncts(ws, o));
            }
            _ => {}
        }
        for w in ws {
            if self.clause_refutes(w, q) {
                return true;
            }
        }
        match q {
            RExpr::And(a, b, _) => {
                self.refuted_by_conjuncts(ws, a) || self.refuted_by_conjuncts(ws, b)
            }
            RExpr::Not(r, _) => self.implied_by_conjuncts(ws, r),
            _ => false,
        }
    }

    /// Procedure 2 — one filter clause `w` implies `p`.
    fn clause_implies(&mut self, w: &RExpr, p: &RExpr) -> bool {
        if !self.tick() {
            return false;
        }
        if rexpr_eq_shifted(w, p, self.offset) {
            return true;
        }
        if let RExpr::And(a, b, _) = p {
            return self.clause_implies(w, a) && self.clause_implies(w, b);
        }
        match w {
            RExpr::Or(a, b, _) => return self.clause_implies(a, p) && self.clause_implies(b, p),
            RExpr::InList(operands) => return operands.iter().all(|o| self.clause_implies(o, p)),
            RExpr::And(a, b, _) => return self.clause_implies(a, p) || self.clause_implies(b, p),
            _ => {}
        }
        if let Some((operand, elems, c_order)) = self.any_array_premise(w, p) {
            // `x = ANY(array)` is TRUE only when x equals some non-NULL element, so it implies `p`
            // iff every non-NULL element's `x = e` does (and at least one element is non-NULL).
            let mut any = false;
            for value in elems.into_iter().flatten() {
                any = true;
                if !self.atom_implies(operand, CmpOp::Eq, &value, c_order, p) {
                    return false;
                }
            }
            return any;
        }
        if let RExpr::Or(a, b, _) = p
            && (self.clause_implies(w, a) || self.clause_implies(w, b))
        {
            return true;
        }
        if let RExpr::InList(operands) = p
            && operands.iter().any(|o| self.clause_implies(w, o))
        {
            return true;
        }
        if let RExpr::Not(q, _) = p
            && self.clause_refutes(w, q)
        {
            return true;
        }
        match comparison_atom(w) {
            Some(a) => match premise_value(&a, p, self.offset) {
                Some(value) => self.atom_implies(a.operand, a.op, &value, a.c_order, p),
                None => false,
            },
            None => false,
        }
    }

    /// Procedure 3 — a premise atom `x op₁ c₁` implies `p`.
    fn atom_implies(
        &mut self,
        x: &RExpr,
        op1: CmpOp,
        c1: &ProverConst<'_>,
        c_order1: bool,
        p: &RExpr,
    ) -> bool {
        if !self.tick() {
            return false;
        }
        match p {
            RExpr::And(a, b, _) => {
                return self.atom_implies(x, op1, c1, c_order1, a)
                    && self.atom_implies(x, op1, c1, c_order1, b);
            }
            RExpr::Or(a, b, _) => {
                return self.atom_implies(x, op1, c1, c_order1, a)
                    || self.atom_implies(x, op1, c1, c_order1, b);
            }
            RExpr::InList(operands) => {
                return operands
                    .iter()
                    .any(|o| self.atom_implies(x, op1, c1, c_order1, o));
            }
            // A TRUE comparison with a non-NULL scalar constant has a non-NULL operand.
            RExpr::IsNull {
                operand,
                negated: true,
                ..
            } => return rexpr_eq_shifted(x, operand, self.offset),
            RExpr::Not(q, _) => return self.atom_refutes(x, op1, c1, c_order1, q),
            _ => {}
        }
        self.atom_compare(x, op1, c1, c_order1, p, comparison_implies)
    }

    /// The comparison step shared by procedures 3 and 5: `p` is a comparison atom `y op₂ c₂` on the
    /// premise's operand, with an ordering operator only between uncollated comparisons, and
    /// `table(op₁, op₂, cmp(c₁, c₂))`.
    fn atom_compare(
        &self,
        x: &RExpr,
        op1: CmpOp,
        c1: &ProverConst<'_>,
        c_order1: bool,
        p: &RExpr,
        table: fn(CmpOp, CmpOp, Ordering) -> bool,
    ) -> bool {
        let Some(b) = comparison_atom(p) else {
            return false;
        };
        if !rexpr_eq_shifted(x, b.operand, self.offset) {
            return false;
        }
        let ordering = |op: CmpOp| !matches!(op, CmpOp::Eq | CmpOp::Ne);
        if (ordering(op1) || ordering(b.op)) && !(c_order1 && b.c_order) {
            return false;
        }
        // The predicate is stored DDL: its constants are literals, never parameters.
        let Some(c2) = b.value.read() else {
            return false;
        };
        match c1.cmp(&c2) {
            Some(ord) => table(op1, b.op, ord),
            None => false,
        }
    }

    /// Procedure 4 — one filter clause `w` makes `q` FALSE (strong refutation, so `w` implies
    /// `NOT q`).
    fn clause_refutes(&mut self, w: &RExpr, q: &RExpr) -> bool {
        if !self.tick() {
            return false;
        }
        match q {
            RExpr::Or(a, b, _) => return self.clause_refutes(w, a) && self.clause_refutes(w, b),
            RExpr::InList(operands) => return operands.iter().all(|o| self.clause_refutes(w, o)),
            RExpr::And(a, b, _) => return self.clause_refutes(w, a) || self.clause_refutes(w, b),
            _ => {}
        }
        match w {
            RExpr::And(a, b, _) => return self.clause_refutes(a, q) || self.clause_refutes(b, q),
            RExpr::Or(a, b, _) => return self.clause_refutes(a, q) && self.clause_refutes(b, q),
            RExpr::InList(operands) => return operands.iter().all(|o| self.clause_refutes(o, q)),
            _ => {}
        }
        // `NOT r` TRUE makes `r` FALSE.
        if let RExpr::Not(r, _) = w
            && rexpr_eq_shifted(r, q, self.offset)
        {
            return true;
        }
        // `x IS NULL` and `x IS NOT NULL` make each other FALSE.
        if let (
            RExpr::IsNull {
                operand: a,
                negated: na,
                ..
            },
            RExpr::IsNull {
                operand: b,
                negated: nb,
                ..
            },
        ) = (w, q)
            && na != nb
            && rexpr_eq_shifted(a, b, self.offset)
        {
            return true;
        }
        if let Some((operand, elems, c_order)) = self.any_array_premise(w, q) {
            let mut any = false;
            for value in elems.into_iter().flatten() {
                any = true;
                if !self.atom_refutes(operand, CmpOp::Eq, &value, c_order, q) {
                    return false;
                }
            }
            return any;
        }
        if let RExpr::Not(r, _) = q
            && self.clause_implies(w, r)
        {
            return true;
        }
        match comparison_atom(w) {
            Some(a) => match premise_value(&a, q, self.offset) {
                Some(value) => self.atom_refutes(a.operand, a.op, &value, a.c_order, q),
                None => false,
            },
            None => false,
        }
    }

    /// Procedure 5 — a premise atom `x op₁ c₁` makes `q` FALSE.
    fn atom_refutes(
        &mut self,
        x: &RExpr,
        op1: CmpOp,
        c1: &ProverConst<'_>,
        c_order1: bool,
        q: &RExpr,
    ) -> bool {
        if !self.tick() {
            return false;
        }
        match q {
            RExpr::Or(a, b, _) => {
                return self.atom_refutes(x, op1, c1, c_order1, a)
                    && self.atom_refutes(x, op1, c1, c_order1, b);
            }
            RExpr::InList(operands) => {
                return operands
                    .iter()
                    .all(|o| self.atom_refutes(x, op1, c1, c_order1, o));
            }
            RExpr::And(a, b, _) => {
                return self.atom_refutes(x, op1, c1, c_order1, a)
                    || self.atom_refutes(x, op1, c1, c_order1, b);
            }
            // The premise's operand is non-NULL.
            RExpr::IsNull {
                operand,
                negated: false,
                ..
            } => return rexpr_eq_shifted(x, operand, self.offset),
            RExpr::Not(r, _) => return self.atom_implies(x, op1, c1, c_order1, r),
            _ => {}
        }
        self.atom_compare(x, op1, c1, c_order1, q, comparison_refutes)
    }

    /// `x = ANY(array)` over a constant array — or a bound array parameter, read only when `p`
    /// mentions `x` — of at most [`IMPLICATION_MAX_ARRAY`] elements, as its operand and the elements
    /// (`None` for a NULL element, which never makes the ANY TRUE; any other non-prover element makes
    /// the whole premise unusable), plus whether the quantifier carried no collation.
    #[allow(clippy::type_complexity)]
    fn any_array_premise<'a>(
        &self,
        w: &'a RExpr,
        p: &RExpr,
    ) -> Option<(&'a RExpr, Vec<Option<ProverConst<'a>>>, bool)> {
        let RExpr::Quantified {
            op: CmpOp::Eq,
            all: false,
            row_wise: false,
            lhs,
            array,
            collation,
            ..
        } = w
        else {
            return None;
        };
        let mut out = Vec::new();
        match array.as_ref() {
            RExpr::ConstArray(a) => out = array_elems(&a.elements)?,
            RExpr::Param(i) => {
                if !mentions(p, lhs, self.offset) {
                    return None;
                }
                let Value::Array(a) = plan_params::param_bound_value(*i)? else {
                    return None;
                };
                out = array_elems(&a.elements)?
                    .into_iter()
                    .map(|e| e.map(ProverConst::into_owned))
                    .collect();
            }
            RExpr::Array {
                elems,
                nested: false,
                ..
            } => {
                if elems.len() > IMPLICATION_MAX_ARRAY {
                    return None;
                }
                for e in elems {
                    match e {
                        RExpr::ConstNull => out.push(None),
                        RExpr::Param(i) => {
                            if !mentions(p, lhs, self.offset) {
                                return None;
                            }
                            match plan_params::param_bound_value(*i)? {
                                Value::Null => out.push(None),
                                v => out.push(Some(ProverConst::from_value(&v)?.into_owned())),
                            }
                        }
                        _ => out.push(Some(ProverConst::from_rexpr(e)?)),
                    }
                }
            }
            _ => return None,
        }
        Some((lhs, out, collation.is_none()))
    }
}

/// The elements of a constant array premise, at most [`IMPLICATION_MAX_ARRAY`].
fn array_elems(elements: &[Value]) -> Option<Vec<Option<ProverConst<'_>>>> {
    if elements.len() > IMPLICATION_MAX_ARRAY {
        return None;
    }
    elements
        .iter()
        .map(|v| match v {
            Value::Null => Some(None),
            _ => ProverConst::from_value(v).map(Some),
        })
        .collect()
}
