//! The host prefix operator registration API (builtin-registration.md §3.4 item 2, extensibility.md
//! §4.2.2): which symbols take a prefix form, the facts a prefix operator may declare, the negator
//! link recorded both ways, and the built-in negation keeping its operand types. Resolution and
//! EXPLAIN are in the corpus (types/host_prefix_operator_jed.test). Mirrors
//! impl/go/host_prefix_operator_test.go.

use jed::value::Value;
use jed::{
    Environment, HostFunction, HostOperator, MemoryOptions, Outcome, Selectivity, Session,
    SessionOptions,
};

use crate::extension::ExtensionRegistry;

#[test]
fn host_prefix_operator_registration() {
    let mut reg = ExtensionRegistry::default();
    let kb = || Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| Ok(Value::Bool(true)));
    let kt = || Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| Ok(a[0].clone()));
    for f in [
        HostFunction::new("p_t", vec!["text"], "bool", kb()),
        HostFunction::new("q_t", vec!["text"], "bool", kb()),
        HostFunction::new("id_t", vec!["text"], "text", kt()),
        HostFunction::new("id_i", vec!["i64"], "i64", kt()),
    ] {
        reg.register_function(f).unwrap();
    }
    let op = HostOperator::prefix;
    for (o, want) in [
        // A closed infix symbol's prefix form, a generic symbol, and unary minus over a type the
        // built-in negation does not take.
        (op("~", "p_t", "text"), ""),
        (
            op("!!", "q_t", "text")
                .negator("~")
                .selectivity(Selectivity::Matching),
            "",
        ),
        (op("-", "id_t", "text"), ""),
        // Unary minus over an integer is the built-in's; a second `~ text` is a duplicate.
        (op("-", "id_i", "i64"), "42723"),
        (op("~", "q_t", "text"), "42723"),
        // The grammar parses `+`, `*` and `<` only as infix.
        (op("+", "id_t", "text"), "0A000"),
        (op("<", "p_t", "text"), "0A000"),
        (op("=>", "p_t", "text"), "42601"),
        // No commutator; a negator and a selectivity class need a boolean result.
        (op("@@", "p_t", "text").commutator("@@"), "42P13"),
        (op("@@", "id_t", "text").negator("~"), "42P13"),
        (
            op("@@", "id_t", "text").selectivity(Selectivity::Match),
            "42P13",
        ),
        (op("@@", "p_t", "text").negator("@@"), "42P13"),
        // The negator must be registered, and not already linked to another operator.
        (op("@@", "p_t", "text").negator("@!"), "42883"),
        (op("@@", "p_t", "text").negator("~"), "42P13"),
        // The function takes exactly the operand type.
        (op("@@", "p_t", "i64"), "42883"),
        (op("@@", "p_t", "nosuch"), "42704"),
    ] {
        let label = format!("{} {}({})", o.symbol, o.function, o.right);
        let got = match reg.register_operator(o) {
            Ok(()) => String::new(),
            Err(e) => e.code().to_string(),
        };
        assert_eq!(got, want, "{label}");
    }
    let text = reg.hosts.operator_slot("text").unwrap();
    let tilde = &reg.hosts.operators[reg.hosts.prefix_operator_index("~", &text).unwrap()];
    let bang = &reg.hosts.operators[reg.hosts.prefix_operator_index("!!", &text).unwrap()];
    assert_eq!(tilde.negator.as_deref(), Some("!!"));
    assert_eq!(bang.negator.as_deref(), Some("~"));
    assert!(tilde.prefix);
    assert_eq!(bang.selectivity, Selectivity::Matching);
    assert!(
        reg.hosts.operator_index("~", &text, &text).is_none(),
        "a prefix operator was found as a binary one"
    );
}

#[test]
fn host_prefix_operator_resolves() {
    let wrap = Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
        Ok(Value::Text(format!("<{}>", a[0].render())))
    });
    let env = Environment::builder()
        .register_function(
            HostFunction::new("wrap", vec!["text"], "text", wrap)
                .volatility(jed::Volatility::Immutable),
        )
        .unwrap()
        .register_operator(HostOperator::prefix("-", "wrap", "text"))
        .unwrap()
        .build();
    let mut db: Session = jed::Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    for (sql, want) in [
        ("SELECT - 'a'::text", "<a>"),
        ("SELECT - 5::i64", "-5"),
        ("SELECT - - 'a'::text", "<<a>>"),
    ] {
        match db.query_outcome(sql, &[]).unwrap() {
            Outcome::Query { rows, .. } => assert_eq!(rows[0][0].render(), want, "{sql}"),
            Outcome::Statement { .. } => panic!("{sql}: expected rows"),
        }
    }
}
