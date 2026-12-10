//! The built-in operators' commutators, negators and selectivity classes (builtin-registration.md
//! §3.3 items 5, 6), read from the catalog (spec/functions/catalog.toml's `commutator` / `negator`
//! / `selectivity` fields, codegen'd into [`OperatorDesc`](crate::operators::OperatorDesc)). The
//! comparisons are closed (builtin-registration.md D8), but their facts are data like any other
//! operator's: every place the planner turns `const op col` into `col op' const`, or
//! `NOT (x op c)` into `x op'' c`, reads these tables rather than a hand-written match. verify.rb
//! holds every overload of a symbol to one commutator and one negator, so a symbol-level table is
//! exact.

use super::*;

/// One binary symbol's facts: its commutator and negator symbols, `""` for none.
struct SymbolFacts {
    symbol: &'static str,
    commutator: &'static str,
    negator: &'static str,
}

/// Every binary built-in symbol that names a commutator or a negator, in catalog order (first row
/// of each symbol). They describe the built-in operators' own evaluation arms, the reserved tier's
/// in every environment, so they are read once from the process-wide built-in registry
/// (builtin-registration.md §2).
static SYMBOL_FACTS: LazyLock<Vec<SymbolFacts>> = LazyLock::new(|| {
    let mut out: Vec<SymbolFacts> = Vec::new();
    for d in &builtin_tier().operators {
        let Some(symbol) = d.symbol else { continue };
        if d.arity != 2 || (d.commutator.is_empty() && d.negator.is_empty()) {
            continue;
        }
        if out.iter().any(|f| f.symbol == symbol) {
            continue;
        }
        out.push(SymbolFacts {
            symbol,
            commutator: d.commutator,
            negator: d.negator,
        });
    }
    out
});

fn symbol_facts(symbol: &str) -> Option<&'static SymbolFacts> {
    SYMBOL_FACTS.iter().find(|f| f.symbol == symbol)
}

/// The commutator symbol of the built-in binary operator `symbol`: `a symbol b` is `b c a`.
pub(crate) fn commutator_symbol(symbol: &str) -> Option<&'static str> {
    symbol_facts(symbol)
        .map(|f| f.commutator)
        .filter(|c| !c.is_empty())
}

/// The negator symbol of the built-in binary operator `symbol`: `NOT (a symbol b)` is `a n b` for
/// non-NULL operands.
pub(crate) fn negator_symbol(symbol: &str) -> Option<&'static str> {
    symbol_facts(symbol)
        .map(|f| f.negator)
        .filter(|n| !n.is_empty())
}

/// A comparison's symbol.
fn cmp_symbol(op: CmpOp) -> &'static str {
    match op {
        CmpOp::Eq => "=",
        CmpOp::Ne => "<>",
        CmpOp::Lt => "<",
        CmpOp::Gt => ">",
        CmpOp::Le => "<=",
        CmpOp::Ge => ">=",
    }
}

/// The comparison a symbol spells.
fn cmp_of_symbol(symbol: &str) -> Option<CmpOp> {
    Some(match symbol {
        "=" => CmpOp::Eq,
        "<>" => CmpOp::Ne,
        "<" => CmpOp::Lt,
        ">" => CmpOp::Gt,
        "<=" => CmpOp::Le,
        ">=" => CmpOp::Ge,
        _ => return None,
    })
}

/// Swap a comparison's sense by its catalog commutator (for `const <op> col` ⇒
/// `col <commutator> const`). Every comparison has one (catalog data), so the fallback to `op`
/// itself is never taken.
pub(crate) fn flip_cmp(op: CmpOp) -> CmpOp {
    commutator_symbol(cmp_symbol(op))
        .and_then(cmp_of_symbol)
        .unwrap_or(op)
}

/// The comparison whose result is the negation of `op`'s for non-NULL operands: its catalog
/// negator.
pub(crate) fn negate_cmp(op: CmpOp) -> CmpOp {
    negator_symbol(cmp_symbol(op))
        .and_then(cmp_of_symbol)
        .unwrap_or(op)
}

/// The operator symbol of an array containment / overlap call; `None` for any other array function.
pub(crate) fn array_func_symbol(f: &ArrayFunc) -> Option<&'static str> {
    match f {
        ArrayFunc::Contains => Some("@>"),
        ArrayFunc::ContainedBy => Some("<@"),
        ArrayFunc::Overlaps => Some("&&"),
        _ => None,
    }
}

/// The operator symbol of a range-against-range operator (the element overloads of `@>` and `<@`
/// are not range-against-range, so they map to nothing).
pub(crate) fn range_op_symbol(op: RangeOp) -> Option<&'static str> {
    match op {
        RangeOp::Contains => Some("@>"),
        RangeOp::ContainedBy => Some("<@"),
        RangeOp::Overlaps => Some("&&"),
        RangeOp::Before => Some("<<"),
        RangeOp::After => Some(">>"),
        RangeOp::Overleft => Some("&<"),
        RangeOp::Overright => Some("&>"),
        RangeOp::Adjacent => Some("-|-"),
        RangeOp::ContainsElem | RangeOp::ElemContainedBy => None,
    }
}

/// A catalog operator's estimator selectivity class (estimator.md §4): the `selectivity` field of
/// its rows under `name` (verify.rb holds a name to one class); `"opaque"` when the catalog has no
/// such row. Read from the process-wide built-in registry, as the commutators are.
pub(crate) fn operator_selectivity_class(name: &str) -> &'static str {
    builtin_tier()
        .named_rows(name)
        .first()
        .map_or("opaque", |d| d.selectivity)
}

/// The pattern operators' classes, read once (estimator.md §7 "LIKE/ILIKE/regex/pattern class"):
/// LIKE, ILIKE, `~` and `~*`.
pub(crate) static PATTERN_SELECTIVITY: LazyLock<[&'static str; 4]> = LazyLock::new(|| {
    [
        operator_selectivity_class("like"),
        operator_selectivity_class("ilike"),
        operator_selectivity_class("regex_match"),
        operator_selectivity_class("regex_imatch"),
    ]
});

#[cfg(test)]
mod tests {
    use super::*;

    /// The comparison flips and negations, and the array/range commutators, come from the catalog's
    /// commutator and negator fields (builtin-registration.md §3.3 item 6), with PostgreSQL's pairs.
    #[test]
    fn builtin_operator_facts_from_catalog() {
        use CmpOp::*;
        for (op, flip, neg) in [
            (Eq, Eq, Ne),
            (Ne, Ne, Eq),
            (Lt, Gt, Ge),
            (Gt, Lt, Le),
            (Le, Ge, Gt),
            (Ge, Le, Lt),
        ] {
            let sym = cmp_symbol(op);
            assert!(flip_cmp(op) == flip, "flip {sym}");
            assert!(negate_cmp(op) == neg, "negate {sym}");
        }
        for (op, com) in [("@>", "<@"), ("<@", "@>"), ("&&", "&&")] {
            assert_eq!(commutator_symbol(op), Some(com), "commutator of {op}");
        }
        assert_eq!(operator_selectivity_class("like"), "match");
        assert_eq!(operator_selectivity_class("eq"), "opaque");
    }
}
