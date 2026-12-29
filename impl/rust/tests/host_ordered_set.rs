//! Host ordered-set and hypothetical-set aggregates (builtin-registration.md §3.4 item 4,
//! extensibility.md §4.2.11) on the surface the corpus cannot express (CLAUDE.md §7): registration
//! errors, what the step and final functions see through the API, and a file whose ordered-set
//! definition's kernel is missing. Behavior is the corpus's (query/host_ordered_set_jed.test,
//! ddl/create_aggregate_ordered_set_jed.test and the resource query-memory files). The v81 aggregate
//! entry's bytes and corruption checks are in fileformat_golden.rs. Mirrors
//! impl/go/host_ordered_set_test.go.

use std::sync::Arc;
use std::sync::atomic::{AtomicUsize, Ordering};

use jed::{
    ArrayVal, Database, EngineError, Environment, HostAggregate, Kernel, KernelSlot, MemoryOptions,
    Outcome, Result, Session, SessionOptions, SqlState, Value, Volatility,
};

const PAGE_SIZE: u32 = 4096;

fn memory_db(env: Environment) -> Database {
    Database::create_memory(MemoryOptions {
        environment: env,
        page_size: PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
}

fn run(s: &mut Session, sql: &str) {
    s.query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()));
}

fn joined(s: &mut Session, sql: &str) -> String {
    match s
        .query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()))
    {
        Outcome::Query { rows, .. } => rows
            .iter()
            .map(|r| r.iter().map(Value::render).collect::<Vec<_>>().join("|"))
            .collect::<Vec<_>>()
            .join("; "),
        other => panic!("expected rows from {sql:?}, got {other:?}"),
    }
}

fn err_code(s: &mut Session, sql: &str) -> String {
    match s.query_outcome(sql, &[]) {
        Ok(_) => panic!("{sql:?}: want an error"),
        Err(e) => e.code().to_string(),
    }
}

fn code_of<T>(r: Result<T>) -> String {
    match r {
        Ok(_) => String::new(),
        Err(e) => e.code().to_string(),
    }
}

fn step() -> jed::HostAggregateStep {
    Box::new(|_ctx, state, _args| Ok(state.clone()))
}

fn os_final() -> jed::HostOrderedSetFinal {
    Box::new(|_ctx, state, _direct| Ok(state.clone()))
}

fn osa(name: &str, direct: Vec<&str>, aggregated: Vec<&str>) -> HostAggregate {
    HostAggregate::ordered_set(name, direct, aggregated, "i64", "i64", step())
}

/// Each registration error's code, what registers, and one kind per name between host aggregates.
#[test]
fn host_ordered_set_registration_errors() {
    let none: Vec<&str> = Vec::new();
    let cases: Vec<(&str, HostAggregate, &str)> = vec![
        (
            "no aggregated argument",
            osa("a", vec!["i64"], none.clone()).initial(Value::Int(0)),
            "22023",
        ),
        (
            "final_fn",
            osa("a", none.clone(), vec!["i64"]).final_fn(Box::new(|_ctx, s| Ok(s.clone()))),
            "22023",
        ),
        (
            "moving implementation",
            osa("a", none.clone(), vec!["i64"]).moving("i64", step(), step()),
            "22023",
        ),
        (
            "ordered_set_final on a plain aggregate",
            HostAggregate::new("a", vec!["i64"], "i64", "i64", step())
                .ordered_set_final(os_final()),
            "22023",
        ),
        (
            "lane step",
            HostAggregate::lanes(
                "a",
                vec!["i64"],
                "i64",
                "i64",
                Box::new(|_ctx, state, _lanes| Ok(state.clone())),
            )
            .ordered_set_final(os_final()),
            "22023",
        ),
        (
            "strict, no initial, first aggregated argument not the state",
            osa("a", vec!["i64"], vec!["i32"]),
            "22023",
        ),
        (
            "hypothetical on a plain aggregate",
            HostAggregate::new("a", vec!["i64"], "i64", "i64", step()).hypothetical(),
            "42P13",
        ),
        (
            "hypothetical, mismatched direct type",
            osa("a", vec!["text"], vec!["i64"]).hypothetical(),
            "42P13",
        ),
        (
            "hypothetical, too few direct arguments",
            osa("a", vec!["i64"], vec!["i64", "i64"])
                .initial(Value::Int(0))
                .hypothetical(),
            "42P13",
        ),
        (
            "built-in plain aggregate name",
            osa("sum", none.clone(), vec!["i64"]),
            "42723",
        ),
        (
            "built-in hypothetical-set (window) name",
            osa("rank", vec!["i64"], vec!["i64"]),
            "42723",
        ),
    ];
    for (what, a, want) in cases {
        assert_eq!(
            code_of(Environment::builder().register_aggregate(a)),
            want,
            "{what}"
        );
    }

    // What registers: no direct argument, a hypothetical one, a polymorphic one, one with an array
    // state, and one over a built-in ordered-set aggregate's name (the same kind, D10).
    let registers: Vec<(&str, HostAggregate)> = vec![
        ("plain_osa", osa("plain_osa", none.clone(), vec!["i64"])),
        (
            "hypo",
            osa("hypo", vec!["text", "i64"], vec!["i64"])
                .initial(Value::Int(0))
                .hypothetical()
                .ordered_set_final(os_final()),
        ),
        (
            "poly",
            HostAggregate::ordered_set(
                "poly",
                vec!["i64"],
                vec!["anyelement"],
                "anyelement",
                "anyelement",
                step(),
            ),
        ),
        (
            "arr",
            HostAggregate::ordered_set("arr", none.clone(), vec!["i64"], "i64[]", "i64", step())
                .initial(Value::Array(ArrayVal::one_dim(Vec::new())))
                .ordered_set_final(os_final()),
        ),
        ("mode", osa("mode", none.clone(), vec!["i64"])),
    ];
    for (name, a) in registers {
        if let Err(e) = Environment::builder().register_aggregate(a) {
            panic!("{name}: {}", e.message());
        }
    }

    // One kind per name between host aggregates, both ways.
    let b = Environment::builder()
        .register_aggregate(osa("both", none.clone(), vec!["i64"]))
        .unwrap();
    assert_eq!(
        code_of(b.register_aggregate(HostAggregate::new(
            "both",
            vec!["text"],
            "text",
            "text",
            step()
        ))),
        "42723",
        "plain over ordered-set"
    );
    let b = Environment::builder()
        .register_aggregate(osa("both", none.clone(), vec!["i64"]))
        .unwrap();
    assert_eq!(
        code_of(
            b.register_aggregate(osa("both", none.clone(), vec!["text"]).initial(Value::Int(0)))
        ),
        "",
        "ordered-set overload"
    );
    let b = Environment::builder()
        .register_aggregate(HostAggregate::new(
            "both",
            vec!["text"],
            "text",
            "text",
            step(),
        ))
        .unwrap();
    assert_eq!(
        code_of(b.register_aggregate(osa("both", none.clone(), vec!["i64"]))),
        "42723",
        "ordered-set over plain"
    );
}

/// The step sees the aggregated arguments in the WITHIN GROUP order, ties in input order; the final
/// sees the state and the direct arguments converted to their declared types, once per group; a
/// strict final is not called for a NULL direct argument.
#[test]
fn host_ordered_set_api() {
    let finals = Arc::new(AtomicUsize::new(0));
    let counted = Arc::clone(&finals);
    let trace = HostAggregate::ordered_set(
        "trace",
        vec!["text", "i64"],
        vec!["i64", "text"],
        "text",
        "text",
        Box::new(|_ctx, state, args| {
            if args.len() != 2 {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    format!("step got {} arguments", args.len()),
                ));
            }
            let mut s = state.render();
            if !s.is_empty() {
                s.push(',');
            }
            Ok(Value::Text(format!(
                "{s}{}{}",
                args[0].render(),
                args[1].render()
            )))
        }),
    )
    .initial(Value::Text(String::new()))
    .ordered_set_final(Box::new(move |_ctx, state, direct| {
        counted.fetch_add(1, Ordering::SeqCst);
        let Some(Value::Int(n)) = direct.get(1) else {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                "final got bad direct arguments",
            ));
        };
        Ok(Value::Text(format!(
            "{}{n}:{}",
            direct[0].render(),
            state.render()
        )))
    }));
    let env = Environment::builder()
        .register_aggregate(trace)
        .unwrap()
        .build();
    let db = memory_db(env);
    let mut s = db.session(SessionOptions::default()).unwrap();
    run(
        &mut s,
        "CREATE TABLE t (id i32 PRIMARY KEY, g i32, x i64, s text)",
    );
    run(
        &mut s,
        "INSERT INTO t VALUES (1, 1, 2, 'a'), (2, 1, 1, 'b'), (3, 1, 2, 'c'), (4, 2, 7, 'd')",
    );
    assert_eq!(
        joined(
            &mut s,
            "SELECT g, trace('p', g) WITHIN GROUP (ORDER BY x DESC, s DESC) FROM t GROUP BY g ORDER BY g"
        ),
        "1|p1:2c,2a,1b; 2|p2:7d"
    );
    assert_eq!(
        finals.load(Ordering::SeqCst),
        2,
        "the final runs once per group"
    );
    assert_eq!(
        joined(
            &mut s,
            "SELECT trace('p', 0) WITHIN GROUP (ORDER BY x, id::text) FROM t"
        ),
        "p0:12,21,23,74"
    );
    finals.store(0, Ordering::SeqCst);
    assert_eq!(
        joined(
            &mut s,
            "SELECT trace(NULL, 1) WITHIN GROUP (ORDER BY x, s) FROM t"
        ),
        "NULL",
        "a NULL direct argument"
    );
    assert_eq!(
        finals.load(Ordering::SeqCst),
        0,
        "a strict final is not called for a NULL direct argument"
    );
}

/// A file opens without the kernel of an ordered-set definition's final function: a call is XX002
/// when it runs, and the definition can be dropped.
#[test]
fn ordered_set_definition_kernel_missing_on_reopen() {
    let t = KernelSlot::of_type;
    let plus = Kernel::new(
        "jed.test/k.plus",
        vec![t("i64"), t("i64")],
        t("i64"),
        Box::new(|_ctx, args| match (&args[0], &args[1]) {
            (Value::Int(a), Value::Int(b)) => Ok(Value::Int(a + b)),
            _ => Ok(Value::Null),
        }),
    )
    .volatility(Volatility::Immutable);
    let env = Environment::builder()
        .register_kernel(plus)
        .unwrap()
        .build();
    let db = memory_db(env);
    let mut s = db.session(SessionOptions::default()).unwrap();
    for sql in [
        "CREATE FUNCTION add8(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_add'",
        "CREATE FUNCTION plus(i64, i64) RETURNS i64 LANGUAGE internal AS 'jed.test/k.plus'",
        "CREATE AGGREGATE o(i64 ORDER BY i64) (SFUNC = add8, STYPE = i64, FINALFUNC = plus, INITCOND = '0')",
        "CREATE TABLE t (id i32 PRIMARY KEY, n i64)",
        "INSERT INTO t VALUES (1, 2), (2, 3)",
    ] {
        run(&mut s, sql);
    }
    assert_eq!(
        joined(&mut s, "SELECT o(10) WITHIN GROUP (ORDER BY n) FROM t"),
        "15",
        "before reopen"
    );
    let image = db.to_image(PAGE_SIZE, 1).unwrap();
    let reopened = Database::from_image(&image, Environment::builder().build())
        .unwrap_or_else(|e| panic!("the file must open: {}", e.message()));
    let mut e = reopened.session(SessionOptions::default()).unwrap();
    assert_eq!(
        err_code(&mut e, "SELECT o(10) WITHIN GROUP (ORDER BY n) FROM t"),
        "XX002",
        "call"
    );
    let args = joined(&mut e, "SELECT arguments FROM jed_aggregates");
    assert!(args.contains("i64 ORDER BY i64"), "jed_aggregates: {args}");
    run(&mut e, "DROP AGGREGATE o(i64 ORDER BY i64)");
    assert_eq!(
        err_code(&mut e, "SELECT o(10) WITHIN GROUP (ORDER BY n) FROM t"),
        "42883",
        "after DROP"
    );
}
