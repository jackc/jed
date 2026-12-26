//! The reserved component's operators registered through the public path (builtin-registration.md
//! §7 step 6c item 3; mirrors impl/go reserved_operators.go): every catalog.toml operator row with a
//! symbol is registered once per type tuple it runs at (`RESERVED_OPERATOR_ROWS`, generated from
//! catalog.toml and kernels.toml) as a host registers an operator — a function naming the row's
//! engine kernel and the operator naming that function — under the reserved component, while the
//! reserved tier's scratch registry seeds. The comparison and pattern rows register closed (D8):
//! their signatures keep their built-in meaning even alongside a host infix predicate.
//! Built once per process on first use and shared by every environment.
//!
//! The operator matcher ([`ReservedTier::match_binary_operator`]) chooses among a symbol's operators
//! as PostgreSQL's `oper_select_candidate` does, and every built-in operator resolves through it.

use std::sync::atomic::{AtomicU32, Ordering};

use super::*;
use crate::extension::ExtensionRegistry;
use crate::host_type::HostOperatorEntry;
use crate::kernels_gen::{EngineKernelRow, RESERVED_OPERATOR_ROWS};

/// The reserved component's operators and the functions they name, which no call by name reaches
/// (an operator's function is named by its kernel), with what binding one needs precomputed.
pub(crate) struct ReservedOperators {
    /// The operators, in registration order; an index is a reserved operator's id. The functions
    /// they name (registered on the same scratch registry) are kept only as their kernels, in
    /// `info`: no call by name reaches them.
    pub(crate) ops: Vec<HostOperatorEntry>,
    /// Per operator: its kernel, binder, the types it runs at and its result.
    info: Vec<OperatorInfo>,
    /// The operators of each symbol (binary and prefix), in registration order, with the symbol's
    /// place in `memo`.
    by_symbol: HashMap<&'static str, (usize, Vec<usize>)>,
    /// The matcher's outcome per symbol and pair of memoizable operand types ([`memo_slot`]): 0 not
    /// yet decided, [`MEMO_NONE`], [`MEMO_AMBIGUOUS`], else a concrete operator's id plus
    /// [`MEMO_BASE`] in the low 16 bits and the choice's coercion cost above them. Deterministic and
    /// never iterated: a cache of what the matcher answers.
    memo: Box<[AtomicU32]>,
    /// The memo's operand-type dimension ([`memo_type`](Self::memo_type)).
    memo_types: usize,
    /// The built-in types with no scalar member (`uuid`, `bytea`, `json`, `jsonb`, `jsonpath`:
    /// builtin-registration.md §3.6 item 5), each a memo operand type after the scalars and the
    /// unknown type.
    scalarless: Vec<&'static str>,
}

/// What binding a reserved operator needs.
struct OperatorInfo {
    kernel: &'static EngineKernelRow,
    bind: Binder,
    /// The operand types a concrete operator runs at (a prefix operator's left, and a polymorphic
    /// operand, are the NULL placeholder).
    at: [ResolvedType; 2],
    /// A concrete result type: the function's fixed one; `None` for a polymorphic result.
    result: Option<ResolvedType>,
}

const MEMO_NONE: u32 = 1;
const MEMO_AMBIGUOUS: u32 = 2;
const MEMO_BASE: u32 = 3;

/// The memo index of the unknown type: after every built-in scalar type.
const MEMO_UNKNOWN: usize = ScalarType::all().len();

/// The matcher's choice for a binary call: the reserved operator's id and the operand types it runs
/// at — its operand types, a polymorphic operand's bound type.
#[derive(Clone)]
pub(crate) struct OperatorChoice {
    pub(crate) id: usize,
    pub(crate) at: [ResolvedType; 2],
    /// The coercion pass's cost of the choice: 0 for an exact match (ranked against the host
    /// operators by D1 item 2).
    pub(crate) cost: u32,
}

/// How the operator matcher answered: one operator, none, or several equally good.
pub(crate) enum OperatorMatch {
    Matched(OperatorChoice),
    None,
    Ambiguous,
}

impl ReservedOperators {
    /// Register jed's operators (`RESERVED_OPERATOR_ROWS`) through the public registrations a host
    /// makes, on a scratch registry that seeds with `tier` as its reserved tier, and keep their
    /// functions and entries.
    fn register(tier: &'static ReservedTier) -> ReservedOperators {
        let mut r = ExtensionRegistry::seeding_reserved(tier);
        for row in RESERVED_OPERATOR_ROWS {
            if let Err(e) = r.register_reserved_operator(row) {
                panic!(
                    "BUG: registering the reserved operator {} {}: {e}",
                    row.symbol, row.kernel
                );
            }
        }
        let ops = std::mem::take(&mut r.hosts.operators);
        let mut by_symbol: HashMap<&'static str, (usize, Vec<usize>)> = HashMap::new();
        let mut info = Vec::with_capacity(ops.len());
        for (i, (o, row)) in ops.iter().zip(RESERVED_OPERATOR_ROWS).enumerate() {
            debug_assert_eq!(o.symbol, row.symbol);
            let n = by_symbol.len();
            by_symbol
                .entry(row.symbol)
                .or_insert((n, Vec::new()))
                .1
                .push(i);
            let f = &r.functions[o.func];
            let kernel = f
                .ekernel
                .expect("a reserved operator's function names a kernel");
            let resolved = |slot: &GenSlot| {
                if slot.concrete_scalar() {
                    builtin_sig_resolved(&slot.sig)
                } else {
                    ResolvedType::Null
                }
            };
            let at = if o.prefix {
                [ResolvedType::Null, resolved(&o.right)]
            } else {
                [resolved(&o.left), resolved(&o.right)]
            };
            let result = match &f.generic {
                None => Some(builtin_sig_resolved(&f.result)),
                Some(g) => match &g.rule {
                    GenResultRule::Fixed(sl) if sl.concrete_scalar() => {
                        Some(builtin_sig_resolved(&sl.sig))
                    }
                    _ => None,
                },
            };
            info.push(OperatorInfo {
                kernel,
                bind: kernel_binder(kernel.name).expect("every catalog kernel has a binder"),
                at,
                result,
            });
        }
        let scalarless: Vec<&'static str> = crate::host_type::builtin_types()
            .iter()
            .filter_map(|t| t.interned.as_ref())
            .filter(|e| e.scalarless_builtin())
            .map(|e| e.name.as_str())
            .collect();
        let memo_types = MEMO_UNKNOWN + 1 + scalarless.len();
        let memo = (0..by_symbol.len() * memo_types * memo_types)
            .map(|_| AtomicU32::new(0))
            .collect();
        ReservedOperators {
            ops,
            info,
            by_symbol,
            memo,
            memo_types,
            scalarless,
        }
    }

    /// The memo index of an operand type the matcher's outcome depends on by name alone: a
    /// built-in scalar type (a preloaded one included), the unknown type, or a built-in type with
    /// no scalar member; `None` for any other.
    fn memo_type(&self, t: &ResolvedType) -> Option<usize> {
        match t {
            ResolvedType::Null => Some(MEMO_UNKNOWN),
            ResolvedType::Host(e) if e.preloaded() => match e.family_scalar() {
                Some(_) => ScalarType::from_name(&e.name).map(|s| s as usize),
                None => self
                    .scalarless
                    .iter()
                    .position(|n| *n == e.name)
                    .map(|i| MEMO_UNKNOWN + 1 + i),
            },
            _ => match sig_of_resolved(t) {
                Some(SigType::Scalar(s)) => Some(s as usize),
                _ => None,
            },
        }
    }

    /// The ids of the operators of `symbol` (binary and prefix), in registration order, with the
    /// symbol's place in the memo.
    fn spelled(&self, symbol: &str) -> Option<&(usize, Vec<usize>)> {
        self.by_symbol.get(symbol)
    }

    /// Reserved operator `id`'s kernel.
    pub(crate) fn kernel(&self, id: usize) -> &'static EngineKernelRow {
        self.info[id].kernel
    }

    /// Bind the chosen reserved operator's kernel over its operands (the function the operator names,
    /// at the types it runs at), as a registration naming the kernel is bound, and give its result
    /// type: the function's, or a polymorphic result's binding (a range set operation's range type).
    /// `rr` is `None` for a prefix operator.
    pub(crate) fn bind(
        &self,
        ch: &OperatorChoice,
        rl: RExpr,
        rr: Option<RExpr>,
    ) -> (RExpr, ResolvedType) {
        let info = &self.info[ch.id];
        let range = ch.at.iter().find(|a| matches!(a, ResolvedType::Range(_)));
        let elem = range.and_then(|r| match r {
            ResolvedType::Range(e) => crate::range::RangeElem::of_resolved(e),
            _ => None,
        });
        let ty = match (&info.result, range) {
            (Some(t), _) => t.clone(),
            (None, Some(r)) => r.clone(),
            (None, None) => ch.at[0].clone(),
        };
        let result = kernel_result_scalar(&ty);
        let node = match rr {
            Some(rr) => bind_binary_binder(info.bind, info.kernel, rl, rr, result, elem, None),
            None => bind_unary_binder(info.bind, info.kernel, rl, result, None),
        };
        (node, ty)
    }

    /// The memo cell of `symbol`'s place `sym` over operand types `lt`, `rt`, when both are
    /// memoizable.
    fn memo_slot(&self, sym: usize, lt: &ResolvedType, rt: &ResolvedType) -> Option<&AtomicU32> {
        let (a, b) = (self.memo_type(lt)?, self.memo_type(rt)?);
        self.memo
            .get((sym * self.memo_types + a) * self.memo_types + b)
    }

    /// The operator matcher ([`ReservedTier::match_binary_operator`]), memoized per symbol and pair
    /// of memoizable operand types: over them it only ever chooses a concrete operator, which runs
    /// at its own operand types.
    fn match_binary(&self, symbol: &str, lt: &ResolvedType, rt: &ResolvedType) -> OperatorMatch {
        let Some((sym, ids)) = self.spelled(symbol) else {
            return OperatorMatch::None;
        };
        let cell = self.memo_slot(*sym, lt, rt);
        if let Some(cell) = cell {
            match cell.load(Ordering::Relaxed) {
                0 => {}
                MEMO_NONE => return OperatorMatch::None,
                MEMO_AMBIGUOUS => return OperatorMatch::Ambiguous,
                v => {
                    let id = ((v & 0xffff) - MEMO_BASE) as usize;
                    return OperatorMatch::Matched(OperatorChoice {
                        id,
                        at: self.info[id].at.clone(),
                        cost: v >> 16,
                    });
                }
            }
        }
        let m = self.match_unmemoized(ids, lt, rt);
        if let Some(cell) = cell {
            let v = match &m {
                OperatorMatch::None => Some(MEMO_NONE),
                OperatorMatch::Ambiguous => Some(MEMO_AMBIGUOUS),
                OperatorMatch::Matched(ch) if self.ops[ch.id].concrete() => {
                    Some((ch.id as u32 + MEMO_BASE) | (ch.cost << 16))
                }
                OperatorMatch::Matched(_) => None,
            };
            if let Some(v) = v {
                cell.store(v, Ordering::Relaxed);
            }
        }
        m
    }

    /// [`match_binary`](Self::match_binary) over the operators `ids` of a symbol, unmemoized.
    fn match_unmemoized(
        &self,
        ids: &[usize],
        lt: &ResolvedType,
        rt: &ResolvedType,
    ) -> OperatorMatch {
        let exact = |a: &ResolvedType, b: &ResolvedType| {
            ids.iter().find_map(|&id| {
                let o = &self.ops[id];
                if o.prefix {
                    return None;
                }
                operands_exactly(o, a, b).map(|at| OperatorChoice { id, at, cost: 0 })
            })
        };
        let l_null = matches!(lt, ResolvedType::Null);
        let r_null = matches!(rt, ResolvedType::Null);
        let found = match (l_null, r_null) {
            (false, false) => exact(lt, rt),
            (true, false) => exact(rt, rt),
            (false, true) => exact(lt, lt),
            (true, true) => None,
        };
        if let Some(ch) = found {
            return OperatorMatch::Matched(ch);
        }
        // The coercion pass.
        let mut best: Option<(usize, u32, u32)> = None;
        let mut tied = false;
        for &id in ids {
            let o = &self.ops[id];
            if o.prefix || !o.concrete() {
                continue;
            }
            let Some((c1, e1)) = operand_coercion(lt, &o.left.sig) else {
                continue;
            };
            let Some((c2, e2)) = operand_coercion(rt, &o.right.sig) else {
                continue;
            };
            let (cost, exact) = (c1 + c2, e1 + e2);
            match best {
                Some((_, bc, be)) if cost > bc || (cost == bc && exact < be) => {}
                Some((_, bc, be)) if cost == bc && exact == be => tied = true,
                _ => {
                    best = Some((id, cost, exact));
                    tied = false;
                }
            }
        }
        match best {
            None => OperatorMatch::None,
            Some(_) if tied => OperatorMatch::Ambiguous,
            Some((id, cost, _)) => OperatorMatch::Matched(OperatorChoice {
                id,
                at: self.info[id].at.clone(),
                cost,
            }),
        }
    }
}

/// Whether operator `o` takes operands of types `a` and `b` as they are, and the types it runs them
/// at: its concrete operand types, or a polymorphic operator's bound ones (two ranges of one element
/// type for anyrange × anyrange).
fn operands_exactly(
    o: &HostOperatorEntry,
    a: &ResolvedType,
    b: &ResolvedType,
) -> Option<[ResolvedType; 2]> {
    if o.concrete() {
        let (sa, sb) = (sig_of_resolved(a)?, sig_of_resolved(b)?);
        return (sa == o.left.sig && sb == o.right.sig).then(|| [a.clone(), b.clone()]);
    }
    if o.polymorphic_slots() == ["anyrange", "anyrange"]
        && matches!(a, ResolvedType::Range(_))
        && a == b
    {
        return Some([a.clone(), b.clone()]);
    }
    None
}

/// The cost of bringing an operand of type `t` to an operator's operand type `to` through an
/// implicit cast (arg-coercion.md §3) and whether it is taken as written (1) or not (0); an unknown
/// operand reaches any type at no cost. `None` when no implicit cast reaches it.
fn operand_coercion(t: &ResolvedType, to: &SigType) -> Option<(u32, u32)> {
    if matches!(t, ResolvedType::Null) {
        return Some((0, 0));
    }
    let own = sig_of_resolved(t)?;
    if own == *to {
        return Some((0, 1));
    }
    if own.is_host() || to.is_host() {
        return None;
    }
    cheapest_coercion(&ArgSource::Typed(resolved_to_scalar(t)), |s| {
        SigType::Scalar(s) == *to
    })
    .map(|(cost, _)| (cost, 0))
}

impl ReservedTier {
    /// The reserved operators and their functions, registered on first use.
    pub(crate) fn operator_registrations(&'static self) -> &'static ReservedOperators {
        self.ops.get_or_init(|| ReservedOperators::register(self))
    }

    /// The operator matcher: the reserved binary operator of `symbol` for operands of types `lt` and
    /// `rt` (`Null` for an unknown-typed operand: a bare NULL), as PostgreSQL's
    /// `oper_select_candidate` chooses among the operators of a name (builtin-registration.md §7
    /// step 6c item 3): an operator taking exactly the operand types; with one unknown operand, one
    /// taking the other operand's type for both (PostgreSQL's `binary_oper_exact`); then the
    /// implicit-coercion pass over the operators whose operands the arguments reach through their
    /// implicit casts (arg-coercion.md §3), the cheapest winning and, among equally cheap ones, the
    /// one with the most operands taken as written. A polymorphic operator binds its pseudo-types
    /// (two ranges of one element type for anyrange × anyrange).
    pub(crate) fn match_binary_operator(
        &'static self,
        symbol: &str,
        lt: &ResolvedType,
        rt: &ResolvedType,
    ) -> OperatorMatch {
        self.operator_registrations().match_binary(symbol, lt, rt)
    }

    /// The reserved prefix operator of `symbol` taking an operand of type `ty` exactly; `None` when
    /// none does.
    pub(crate) fn prefix_operator_for(
        &'static self,
        symbol: &str,
        ty: &ResolvedType,
    ) -> Option<OperatorChoice> {
        let regs = self.operator_registrations();
        let own = sig_of_resolved(ty)?;
        let (_, ids) = regs.spelled(symbol)?;
        ids.iter()
            .copied()
            .find(|&id| {
                let o = &regs.ops[id];
                o.prefix && o.right.sig == own
            })
            .map(|id| OperatorChoice {
                id,
                at: [ty.clone(), ResolvedType::Null],
                cost: 0,
            })
    }

    /// The reserved operator of `symbol` whose operands are the pseudo-types `f0` and `f1` (a
    /// containment or positional operator over arrays or ranges, the operand pair's binding already
    /// checked by its resolver), bound at the operand types `a` and `b`.
    pub(crate) fn polymorphic_operator(
        &'static self,
        symbol: &str,
        slots: [&str; 2],
        a: ResolvedType,
        b: ResolvedType,
    ) -> OperatorChoice {
        let regs = self.operator_registrations();
        regs.spelled(symbol)
            .and_then(|(_, ids)| {
                ids.iter()
                    .copied()
                    .find(|&id| !regs.ops[id].prefix && regs.ops[id].polymorphic_slots() == slots)
            })
            .map(|id| OperatorChoice {
                id,
                at: [a, b],
                cost: 0,
            })
            .unwrap_or_else(|| panic!("BUG: no reserved operator {symbol}{slots:?}"))
    }

    /// The first polymorphic reserved `||` operator, in registration order, whose pseudo-types bind
    /// the operand types `tys` ([`match_poly`]), with the element type it binds; `None` when none
    /// does (the array concatenations; array-functions.md §8.1).
    pub(crate) fn concat_operator(
        &'static self,
        tys: &[ResolvedType; 2],
    ) -> Option<(OperatorChoice, Option<ResolvedType>)> {
        let regs = self.operator_registrations();
        let (_, ids) = regs.spelled("||")?;
        ids.iter().copied().find_map(|id| {
            let o = &regs.ops[id];
            if o.prefix || o.concrete() {
                return None;
            }
            match_poly(&o.polymorphic_slots(), tys).map(|elem| {
                (
                    OperatorChoice {
                        id,
                        at: tys.clone(),
                        cost: 0,
                    },
                    elem,
                )
            })
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    // The reserved operators (builtin-registration.md §7 step 6c item 3): every generated row is
    // registered through `register_operator` in order, naming a function of its kernel at its
    // types; the comparison and pattern operators are closed (D8) and the rest open.
    #[test]
    fn reserved_operator_registrations() {
        let regs = builtin_tier().operator_registrations();
        assert_eq!(regs.ops.len(), RESERVED_OPERATOR_ROWS.len());
        let mut closed = 0;
        for (i, (o, row)) in regs.ops.iter().zip(RESERVED_OPERATOR_ROWS).enumerate() {
            assert!(
                o.reserved && o.symbol == row.symbol && o.prefix == row.left.is_empty(),
                "operator {i} for row {row:?}"
            );
            assert_eq!(regs.kernel(i).name, row.kernel, "operator {row:?}");
            // A closed symbol's prefix form is open: a prefix `~` is not the regular-expression
            // match.
            assert_eq!(
                o.closed,
                !o.prefix && !crate::host_type::overloadable_symbol(row.symbol),
                "operator {row:?}"
            );
            closed += usize::from(o.closed);
            assert!(regs.spelled(row.symbol).is_some(), "{row:?} not indexed");
        }
        assert!(closed > 0 && closed < regs.ops.len(), "{closed} closed");
    }

    // The memo answers what the matcher does: every symbol over every pair of built-in scalar types
    // and the unknown type, read twice (the second pass from the memo the first filled).
    #[test]
    fn operator_memo_agrees() {
        let regs = builtin_tier().operator_registrations();
        let mut types: Vec<ResolvedType> = ScalarType::all()
            .iter()
            .map(|&s| resolved_type_of(s))
            .collect();
        types.push(ResolvedType::Null);
        for e in ["uuid", "bytea", "json", "jsonb", "jsonpath"] {
            let e = crate::host_type::scalarless_builtin_named(e).expect("a scalarless built-in");
            types.push(ResolvedType::Host(e.clone()));
        }
        // Each has a memo row of its own (the json types' operators among them).
        for t in &types {
            assert!(regs.memo_type(t).is_some(), "{} memoized", t.type_name());
        }
        let key = |m: &OperatorMatch| match m {
            OperatorMatch::Matched(ch) => format!(
                "{} {} {} {}",
                ch.id,
                ch.cost,
                ch.at[0].type_name(),
                ch.at[1].type_name()
            ),
            OperatorMatch::None => "none".to_string(),
            OperatorMatch::Ambiguous => "ambiguous".to_string(),
        };
        let mut symbols: Vec<&str> = regs.by_symbol.keys().copied().collect();
        symbols.sort_unstable();
        for _ in 0..2 {
            for sym in &symbols {
                let (_, ids) = regs.spelled(sym).expect("indexed");
                for a in &types {
                    for b in &types {
                        assert_eq!(
                            key(&regs.match_binary(sym, a, b)),
                            key(&regs.match_unmemoized(ids, a, b)),
                            "{} {sym} {}",
                            a.type_name(),
                            b.type_name()
                        );
                    }
                }
            }
        }
    }
}
