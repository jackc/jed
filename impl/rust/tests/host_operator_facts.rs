//! The host operator registration API's planner facts (builtin-registration.md §3.3 items 5, 6;
//! extensibility.md §4.2.2): defaults, the commutator / negator validation PostgreSQL's CREATE
//! OPERATOR applies, the link recorded both ways, and a failed registration changing nothing. The
//! planner's use of the facts — a commuted GiST bound, a declared selectivity in an estimate — is in
//! the corpus (query/host_operator_facts_jed.test). Mirrors impl/go/host_operator_facts_test.go.

use jed::value::Value;
use jed::{Environment, HostFunction, HostOperator, Selectivity};

use crate::extension::ExtensionRegistry;

/// The registered entry of `l sym r` in `reg`.
fn entry<'a>(
    reg: &'a ExtensionRegistry,
    sym: &str,
    l: &str,
    r: &str,
) -> Option<&'a crate::host_type::HostOperatorEntry> {
    let lt = reg.hosts.operator_slot(l).unwrap();
    let rt = reg.hosts.operator_slot(r).unwrap();
    reg.hosts
        .operator_index(sym, &lt, &rt)
        .map(|i| &reg.hosts.operators[i])
}

#[test]
fn host_operator_facts_registration() {
    let mut reg = ExtensionRegistry::default();
    let k = || Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| Ok(Value::Bool(true)));
    for f in [
        HostFunction::new("f_ti", vec!["text", "i64"], "bool", k()),
        HostFunction::new("f_it", vec!["i64", "text"], "bool", k()),
        HostFunction::new("f_tt", vec!["text", "text"], "bool", k()),
        HostFunction::new("f_int", vec!["text", "i64"], "i64", k()),
    ] {
        reg.register_function(f).unwrap();
    }
    let op = HostOperator::new;
    for (o, want) in [
        // The commutator over (i64, text) is not registered yet.
        (op("##", "f_ti", "text", "i64").commutator("##"), "42883"),
        (op("##", "f_ti", "text", "i64"), ""),
        // The later of a pair names the earlier: both get the link.
        (op("##", "f_it", "i64", "text").commutator("##"), ""),
        // An operator over one type may commute with itself.
        (op("##", "f_tt", "text", "text").commutator("##"), ""),
        // Over two types, naming itself means a (right, left) operator, which must exist.
        (op("#@#", "f_ti", "text", "i64").commutator("#@#"), "42883"),
        // ## over (text, i64) is already the commutator of ## over (i64, text).
        (op("#@#", "f_it", "i64", "text").commutator("##"), "42P13"),
        (
            op("#@#", "f_ti", "text", "i64").selectivity(Selectivity::Matching),
            "",
        ),
        (op("#!#", "f_ti", "text", "i64").negator("#!#"), "42P13"),
        (op("#!#", "f_ti", "text", "i64").negator("#?#"), "42883"),
        (op("#!#", "f_ti", "text", "i64").negator("#@#"), ""),
        // #@# is already #!#'s negator.
        (op("#?#", "f_ti", "text", "i64").negator("#@#"), "42P13"),
        // Only a boolean operator has a negator or a selectivity class.
        (op("#%#", "f_int", "text", "i64").negator("##"), "42P13"),
        (
            op("#%#", "f_int", "text", "i64").selectivity(Selectivity::Match),
            "42P13",
        ),
        (op("#%#", "f_int", "text", "i64"), ""),
    ] {
        let desc = format!("{o:?}");
        let before = reg.hosts.operators.clone();
        let got = reg
            .register_operator(o)
            .err()
            .map_or(String::new(), |e| e.code().to_string());
        assert_eq!(got, want, "register_operator({desc})");
        if !got.is_empty() {
            let unchanged = before.len() == reg.hosts.operators.len()
                && before.iter().zip(&reg.hosts.operators).all(|(a, b)| {
                    a.symbol == b.symbol
                        && a.commutator == b.commutator
                        && a.negator == b.negator
                        && a.selectivity == b.selectivity
                });
            assert!(
                unchanged,
                "failed register_operator({desc}) changed the registry"
            );
        }
    }
    for (sym, l, r, commutator, negator, selectivity) in [
        ("##", "text", "i64", Some("##"), None, Selectivity::Opaque),
        ("##", "i64", "text", Some("##"), None, Selectivity::Opaque),
        ("##", "text", "text", Some("##"), None, Selectivity::Opaque),
        (
            "#@#",
            "text",
            "i64",
            None,
            Some("#!#"),
            Selectivity::Matching,
        ),
        ("#!#", "text", "i64", None, Some("#@#"), Selectivity::Opaque),
        ("#%#", "text", "i64", None, None, Selectivity::Opaque),
    ] {
        let e = entry(&reg, sym, l, r).unwrap_or_else(|| panic!("{l} {sym} {r}: not registered"));
        assert_eq!(
            (e.commutator.as_deref(), e.negator.as_deref(), e.selectivity),
            (commutator, negator, selectivity),
            "{l} {sym} {r}"
        );
    }
    for (s, want) in [
        (Selectivity::Opaque, "opaque"),
        (Selectivity::Match, "match"),
        (Selectivity::Matching, "matching"),
    ] {
        assert_eq!(s.class(), want);
    }
    assert_eq!(
        HostOperator::new("+", "f", "a", "b").selectivity,
        Selectivity::Opaque
    );
}

/// The facts survive the public builder and `build`, and are what the planner reads.
#[test]
fn host_operator_facts_survive_build() {
    let k = || Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| Ok(Value::Bool(true)));
    let env = Environment::builder()
        .register_function(HostFunction::new("f_ti", vec!["text", "i64"], "bool", k()))
        .unwrap()
        .register_operator(HostOperator::new("#@#", "f_ti", "text", "i64"))
        .unwrap()
        .register_operator(
            HostOperator::new("#!#", "f_ti", "text", "i64")
                .negator("#@#")
                .selectivity(Selectivity::Matching),
        )
        .unwrap()
        .build();
    let reg = env.functions();
    let e = entry(reg, "#@#", "text", "i64").expect("#@# registered");
    let o = reg
        .hosts
        .operator_of("#@#", e.func)
        .expect("operator_of(#@#)");
    assert_eq!(o.negator.as_deref(), Some("#!#"));
    let o = entry(reg, "#!#", "text", "i64").expect("#!# registered");
    assert_eq!(
        (o.negator.as_deref(), o.selectivity),
        (Some("#@#"), Selectivity::Matching)
    );
}
