//! Registration rules of builtin-registration.md §7 step 0 that are host-API surface (CLAUDE.md §7):
//! function kinds and callable arities (D10) and the reserved empty component (D5). The resolution, EXPLAIN
//! and collation halves are in the corpus (types/host_consistency_jed.test); the plan-time-constant
//! rule is a unit test beside `rexpr_available`. Mirrors impl/go/host_registration_test.go.

use jed::value::Value;
use jed::{EngineError, Environment, EnvironmentBuilder, HostAggregate, HostFunction};

fn code_of(r: Result<EnvironmentBuilder, EngineError>) -> String {
    match r {
        Ok(_) => String::new(),
        Err(e) => e.code().to_string(),
    }
}

fn echo(name: &str, arg: &str) -> HostFunction {
    HostFunction::new(
        name,
        vec![arg],
        arg,
        Box::new(|_ctx: &mut jed::HostContext<'_>, args: &[Value]| Ok(args[0].clone())),
    )
}

fn keep(name: &str) -> HostAggregate {
    HostAggregate::new(
        name,
        vec!["i64"],
        "i64",
        "i64",
        Box::new(|_ctx: &mut jed::HostContext<'_>, state: &Value, _: &[Value]| Ok(state.clone())),
    )
}

/// A host scalar function may take a built-in scalar function's name (an overload), never an
/// aggregate's, an ordered-set aggregate's, a window function's or a set-returning function's
/// (42723). A host aggregate also excludes a scalar at the same arity.
#[test]
fn host_function_name_kind() {
    let cases = [
        ("count", "42723"),               // a built-in aggregate
        ("sum", "42723"),                 // a built-in aggregate
        ("jsonb_object_agg", "42723"),    // a hand-resolved built-in aggregate
        ("percentile_cont", "42723"),     // an ordered-set aggregate
        ("row_number", "42723"),          // a window function
        ("rank", "42723"),                // a window (and hypothetical-set) function
        ("generate_series", "42723"),     // a [[set_returning]] function
        ("json_to_recordset", "42723"),   // a hand-resolved set-returning function
        ("jsonb_path_query_tz", "42723"), // a FROM-only set-returning function
        ("abs", ""),                      // a catalog scalar function: an overload
        ("lower", ""),                    // a dedicated resolver's name: an overload
        ("date_trunc", ""),               // a hand-resolved scalar name: an overload
        ("json_to_record", ""),           // a FROM-only record function: a scalar-kind name
        ("int4range", ""),                // a range constructor: an overload
        ("no_such_builtin", ""),          // a host-only name
    ];
    for (name, want) in cases {
        let got = code_of(Environment::builder().register_function(echo(name, "i64")));
        assert_eq!(got, want, "register_function({name})");
    }
    // A host aggregate may overload a built-in plain aggregate, never take another kind's name.
    let cases = [
        ("sum", ""),
        ("jsonb_object_agg", ""),
        ("no_such_builtin", ""),
        ("abs", "42723"),
        ("lower", "42723"),
        ("mode", "42723"),
        ("lag", "42723"),
        ("unnest", "42723"),
        ("json_to_record", "42723"),
        ("jsonb_populate_record", "42723"),
        ("jsonb_path_query_tz", "42723"),
    ];
    for (name, want) in cases {
        let got = code_of(Environment::builder().register_aggregate(keep(name)));
        assert_eq!(got, want, "register_aggregate({name})");
    }
    // Distinct types at the same arity still conflict (and the other way, host_aggregate.rs).
    let b = Environment::builder()
        .register_aggregate(keep("acc"))
        .expect("register acc");
    assert_eq!(code_of(b.register_function(echo("acc", "text"))), "42723");
}

/// Every scalar call form must be disjoint from every aggregate arity, independent of
/// registration order and component precedence.
#[test]
fn host_scalar_aggregate_arities() {
    let scalar =
        |args: Vec<&str>| HostFunction::new("acc", args, "i64", Box::new(|_, _| Ok(Value::Int(0))));
    let pair = || {
        HostAggregate::new(
            "acc",
            vec!["i64", "i64"],
            "i64",
            "i64",
            Box::new(|_, state, _| Ok(state.clone())),
        )
    };
    for aggregate_first in [false, true] {
        for (f, a, want) in [
            (scalar(vec!["i64", "i64"]), keep("acc"), ""),
            (
                scalar(vec!["i64", "i64"]).defaults(vec![Value::Int(0)]),
                keep("acc"),
                "42723",
            ),
            (
                scalar(vec!["i64"]).defaults(vec![Value::Int(0)]),
                HostAggregate::engine_kernel("acc", Vec::<&str>::new(), "i64", "star_count"),
                "42723",
            ),
            (scalar(vec!["i64", "i64[]"]).variadic(), keep("acc"), ""),
            (scalar(vec!["i64[]"]).variadic(), pair(), "42723"),
            (scalar(vec!["i64", "i64[]"]).variadic(), pair(), "42723"),
            (
                scalar(vec!["i64", "i64"]),
                HostAggregate::ordered_set(
                    "acc",
                    Vec::<&str>::new(),
                    vec!["i64"],
                    "i64",
                    "i64",
                    Box::new(|_, state, _| Ok(state.clone())),
                ),
                "42723",
            ),
            (
                HostFunction::window(
                    "acc",
                    Vec::<&str>::new(),
                    "i64",
                    Box::new(|_| Ok(Value::Int(0))),
                ),
                keep("acc"),
                "42723",
            ),
            (
                HostFunction::set_returning(
                    "acc",
                    Vec::<&str>::new(),
                    "i64",
                    Box::new(|_, _| Ok(None)),
                ),
                keep("acc"),
                "42723",
            ),
        ] {
            let function =
                |b: EnvironmentBuilder| b.component("test/f", |b| b.register_function(f));
            let aggregate =
                |b: EnvironmentBuilder| b.component("test/a", |b| b.register_aggregate(a));
            let b = Environment::builder();
            let got = if aggregate_first {
                function(aggregate(b).unwrap())
            } else {
                aggregate(function(b).unwrap())
            };
            assert_eq!(code_of(got), want, "aggregate first = {aggregate_first}");
        }
    }

    // A late scalar must be checked against more than the first aggregate.
    let b = Environment::builder()
        .register_aggregate(keep("acc"))
        .unwrap()
        .register_aggregate(pair())
        .unwrap()
        .register_function(scalar(vec!["i64", "i64", "i64"]))
        .unwrap();
    assert_eq!(
        code_of(b.register_function(scalar(vec!["text", "text"]))),
        "42723"
    );
}

/// The empty component identity is reserved for jed's own registrations, so a host function or
/// aggregate naming it is 22023, as a host type is.
#[test]
fn host_empty_component_rejected() {
    let got = code_of(Environment::builder().register_function(echo("f", "i64").component_id("")));
    assert_eq!(got, "22023", "function");
    let got = code_of(Environment::builder().register_aggregate(keep("a").component_id("")));
    assert_eq!(got, "22023", "aggregate");
    // A named component, or none, is accepted.
    let got =
        code_of(Environment::builder().register_function(echo("f", "i64").component_id("test/f")));
    assert_eq!(got, "");
    assert_eq!(
        code_of(Environment::builder().register_function(echo("f", "i64"))),
        ""
    );
}
