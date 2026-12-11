//! A host operand of a built-in operator and a host argument of a built-in aggregate converted
//! through an implicit cast into the operand's (argument's) family (spec/design/host-types.md §5.2,
//! extensibility.md §4.2.2 step 3): what the corpus (types/host_operator_slot_jed.test, over the
//! layouts extension's label → text) cannot reach — a cast into a numeric family (the arithmetic,
//! unary minus, sum), the family choosing among two casts, two casts into one family admitting
//! neither, and a string literal the host type's input rejects. Mirrors
//! impl/go/host_operator_slot_test.go.

use jed::value::Value;
use jed::{
    CastContext, Database, EngineError, Environment, HostCast, HostFunction, HostIntClass,
    HostType, MemoryOptions, Outcome, SessionOptions, SqlState, Volatility,
};

/// Three int64-class host types: amt with an implicit cast to i64, dual with implicit casts to i64
/// and text, and twin with implicit casts to i32 and i64.
pub(crate) fn operator_slot_env() -> Environment {
    let mut b = Environment::builder();
    for name in ["amt", "dual", "twin"] {
        let ty = HostType::new_int(
            name,
            format!("test/{name}"),
            HostIntClass::Int64,
            |s: &str| {
                s.strip_prefix('$')
                    .unwrap_or(s)
                    .parse::<i64>()
                    .map_err(|_| {
                        EngineError::new(SqlState::InvalidTextRepresentation, "bad amount")
                    })
            },
            |v: i64| format!("${v}"),
        );
        b = b
            .register_type(ty)
            .unwrap_or_else(|e| panic!("register type: {}", e.message));
    }
    let casts = [
        ("amt_i64", "amt", "i64"),
        ("dual_i64", "dual", "i64"),
        ("dual_text", "dual", "text"),
        ("twin_i32", "twin", "i32"),
        ("twin_i64", "twin", "i64"),
    ];
    for (func, src, dst) in casts {
        let to_text = dst == "text";
        let f = HostFunction::new(
            func,
            vec![src],
            dst,
            Box::new(
                move |_ctx: &mut jed::HostContext<'_>, a: &[Value]| -> jed::Result<Value> {
                    let n = a[0].as_host_int().expect("an integer-class host value");
                    Ok(if to_text {
                        Value::Text(n.to_string())
                    } else {
                        Value::Int(n)
                    })
                },
            ),
        )
        .volatility(Volatility::Immutable)
        .component_id(format!("test/{func}"));
        b = b
            .register_function(f)
            .unwrap_or_else(|e| panic!("register function: {}", e.message));
    }
    for (func, src, dst) in casts {
        b = b
            .register_cast(HostCast::new(src, dst, func, CastContext::Implicit))
            .unwrap_or_else(|e| panic!("register cast: {}", e.message));
    }
    b.build()
}

#[test]
fn host_operand_conversion() {
    let mut db = Database::create_memory(MemoryOptions {
        environment: operator_slot_env(),
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default());
    for sql in [
        "CREATE TABLE m (id i32 PRIMARY KEY, a amt, d dual, w twin)",
        "INSERT INTO m VALUES (1, '$5', '$7', '$9'), (2, NULL, NULL, NULL), (3, '$-2', '$3', '$1')",
    ] {
        db.query_outcome(sql, &[])
            .unwrap_or_else(|e| panic!("{sql}: {}", e.message));
    }
    // (sql, want rows joined by ";" with cells joined by "|", or want SQLSTATE).
    let cases: &[(&str, Result<&str, &str>)] = &[
        // amt → i64 reaches the arithmetic families: + - * / %, unary minus, and the integer
        // aggregates convert.
        (
            "SELECT a + 1, a * a, -a, 10 - a FROM m WHERE id = 1",
            Ok("6|25|-5|5"),
        ),
        (
            "SELECT sum(a), max(a), count(DISTINCT a) FROM m",
            Ok("3|$5|2"),
        ),
        ("SELECT string_agg(a, ',') FROM m", Err("42883")),
        // dual reaches i64 and text: + takes the integer family's, || the text family's.
        ("SELECT d + 1, d || d FROM m WHERE id = 1", Ok("8|77")),
        // A string literal dual's input rejects is read as text once d converts.
        (
            "SELECT d LIKE '7%', d ~ '^7' FROM m WHERE id = 1",
            Ok("true|true"),
        ),
        (
            "SELECT string_agg(d, ',' ORDER BY id), sum(d) FROM m",
            Ok("7,3|10"),
        ),
        // twin reaches i32 and i64, two types of the integer family: neither is chosen.
        ("SELECT w + 1 FROM m", Err("42883")),
        ("SELECT -w FROM m", Err("42883")),
        // An aggregate registered per type, as abs: twin reaches sum(i32) and sum(i64) alike,
        // 42725 (builtin-registration.md §8 item 20 (a)).
        ("SELECT sum(w) FROM m", Err("42725")),
        // One implicit cast to a statistics aggregate's (f64, f64), as sin(amt) is: amt → i64 does
        // not reach f64 (§8 items 15 and 20).
        ("SELECT corr(a, 1.5) FROM m", Err("42883")),
        ("SELECT sin(a) FROM m", Err("42883")),
        // Each argument one implicit cast to text: bpchar → text, dual → text.
        (
            "SELECT string_agg(CAST(d AS text)::char(2), d ORDER BY id) FROM m",
            Ok("733"),
        ),
        // With no cast into text, the literal's input error stands.
        ("SELECT w LIKE '1%' FROM m", Err("22P02")),
        // A comparison keeps its own rule: amt and i64 reconcile through amt → i64.
        ("SELECT a = 5 FROM m WHERE id = 1", Ok("true")),
        // A resolver-routed function (host-types.md §5.2 "A resolver-routed function's argument")
        // retries with amt → i64 once the call as written declines.
        (
            "SELECT gcd(a, 15), lcm(a, 3), mod(a, 3), width_bucket(a, 0, 10, 5) FROM m WHERE id = 1",
            Ok("5|15|2|3"),
        ),
        // div's rows register as signatures (builtin-registration.md §7 step 6c item 4): a host
        // argument reaches its decimal slot by one implicit cast or not at all, as for any function
        // (and PostgreSQL's can_coerce_type); amt → i64 → decimal is two.
        ("SELECT div(a, 2) FROM m WHERE id = 1", Err("42883")),
        ("SELECT gcd(a, 15) FROM m WHERE id = 2", Ok("NULL")),
        (
            "SELECT count(*) FROM m, LATERAL generate_series(1, m.a) g WHERE m.id = 1",
            Ok("5"),
        ),
        // With no catalog rows every built-in type is gcd's family, so dual's two casts admit
        // neither; generate_series's rows name the integer family, which only dual → i64 reaches.
        ("SELECT gcd(d, 14) FROM m", Err("42883")),
        (
            "SELECT count(*) FROM m, LATERAL generate_series(1, m.d) g WHERE m.id = 1",
            Ok("7"),
        ),
        ("SELECT gcd(w, 3) FROM m", Err("42883")),
    ];
    for (sql, want) in cases {
        let got = db.query_outcome(sql, &[]);
        match (want, got) {
            (Ok(want), Ok(Outcome::Query { rows, .. })) => {
                let got: Vec<String> = rows
                    .iter()
                    .map(|r| r.iter().map(Value::render).collect::<Vec<_>>().join("|"))
                    .collect();
                assert_eq!(got.join(";"), *want, "{sql}");
            }
            (Ok(_), Ok(_)) => panic!("{sql}: not a query"),
            (Ok(_), Err(e)) => panic!("{sql}: {} {}", e.code(), e.message),
            (Err(code), Err(e)) => assert_eq!(e.code(), *code, "{sql}: {}", e.message),
            (Err(code), Ok(_)) => panic!("{sql}: succeeded, want {code}"),
        }
    }
}

// D1 items 2–3 for operators (builtin-registration.md §7 step 6c item 3): a host operand that both
// a host operator (by coercing the other operand) and the reserved operators (through its implicit
// cast into a built-in type, extensibility.md §4.2.2 step 3) take is ranked by the coercion pass
// over both, the cheaper winning and a tie going to the reserved tier; an exact host match takes
// the call before any coercion. Mirrors impl/go/host_operator_rank_test.go.
#[test]
fn host_operator_ranked_with_reserved() {
    let cases: &[(i64, &str, &str)] = &[
        // dual + 2.5: the host +(dual, f64) costs decimal → f64 (4); the reserved i64 + decimal
        // costs the cast dual → i64 plus i64 → decimal (3).
        (1, "SELECT d + 2.5 FROM m", "9.5"), // a tie (1 + 3 = 4): the reserved tier
        (2, "SELECT d + 2.5 FROM m", "host"), // host: 4 < 2 + 3
        // dual + i32: the host costs i32 → f64 (4), the reserved the cast alone: the reserved.
        (2, "SELECT d + CAST(2 AS i32) FROM m", "9"),
        (1, "SELECT d + 2.5::f64 FROM m", "host"), // an exact host match
    ];
    for &(cast_cost, sql, want) in cases {
        let ty = HostType::new_int(
            "dual",
            "test/dual",
            HostIntClass::Int64,
            |s: &str| {
                s.strip_prefix('$')
                    .unwrap_or(s)
                    .parse::<i64>()
                    .map_err(|_| EngineError::new(SqlState::InvalidTextRepresentation, "bad"))
            },
            |v: i64| format!("${v}"),
        );
        let env = Environment::builder()
            .register_type(ty)
            .and_then(|b| {
                b.register_function(
                    HostFunction::new(
                        "dual_i64",
                        vec!["dual"],
                        "i64",
                        Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                            Ok(Value::Int(a[0].as_host_int().expect("a dual")))
                        }),
                    )
                    .volatility(Volatility::Immutable),
                )
            })
            .and_then(|b| {
                b.register_cast(
                    HostCast::new("dual", "i64", "dual_i64", CastContext::Implicit).cost(cast_cost),
                )
            })
            .and_then(|b| {
                b.register_function(
                    HostFunction::new(
                        "dual_plus_f64",
                        vec!["dual", "f64"],
                        "text",
                        Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| {
                            Ok(Value::Text("host".to_string()))
                        }),
                    )
                    .volatility(Volatility::Immutable),
                )
            })
            .and_then(|b| {
                b.register_operator(jed::HostOperator::new("+", "dual_plus_f64", "dual", "f64"))
            })
            .unwrap_or_else(|e| panic!("register: {}", e.message))
            .build();
        let mut db = Database::create_memory(MemoryOptions {
            environment: env,
            ..Default::default()
        })
        .unwrap()
        .session(SessionOptions::default());
        for s in [
            "CREATE TABLE m (id i32 PRIMARY KEY, d dual)",
            "INSERT INTO m VALUES (1, '$7')",
        ] {
            db.query_outcome(s, &[])
                .unwrap_or_else(|e| panic!("{s}: {}", e.message));
        }
        let got = match db.query_outcome(sql, &[]) {
            Ok(Outcome::Query { rows, .. }) => rows
                .iter()
                .map(|r| r[0].render())
                .collect::<Vec<_>>()
                .join(","),
            Ok(_) => panic!("{sql}: not a query"),
            Err(e) => panic!("cast cost {cast_cost}: {sql}: {}", e.message),
        };
        assert_eq!(got, want, "cast cost {cast_cost}: {sql}");
    }
}

// The cost a built-in operator chosen without the operator matcher reports (resolve_binary's
// ranking, D1 item 2): jsonb `-` is the delete operator, chosen by its left operand's type alone,
// so it costs 0 — a host `-(jsonb, decimal)` reaching `jsonb - i32` by coercion never takes the
// call. Before the fix the cost the nested `1.5::decimal + 1.0::f64` left behind (decimal → f64, 4)
// outranked the host operator's i32 → decimal. Mirrors impl/go TestJSONbDeleteRanksAtNoCost.
#[test]
fn jsonb_delete_ranks_at_no_cost() {
    let env = Environment::builder()
        .register_function(
            HostFunction::new(
                "jb_minus_dec",
                vec!["jsonb", "decimal"],
                "text",
                Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| {
                    Ok(Value::Text("host".to_string()))
                }),
            )
            .volatility(Volatility::Immutable),
        )
        .and_then(|b| {
            b.register_operator(jed::HostOperator::new(
                "-",
                "jb_minus_dec",
                "jsonb",
                "decimal",
            ))
        })
        .unwrap_or_else(|e| panic!("register: {}", e.message))
        .build();
    let mut db = Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default());
    for (sql, want) in [
        (
            "SELECT '[1, 2, 3, 4]'::jsonb - CAST(1.5::decimal + 1.0::f64 AS i32)",
            "[1, 2, 3]",
        ),
        ("SELECT '[1, 2, 3, 4]'::jsonb - 2", "[1, 2, 4]"),
        ("SELECT '[1, 2, 3, 4]'::jsonb - 2.5", "host"),
    ] {
        let got = match db.query_outcome(sql, &[]) {
            Ok(Outcome::Query { rows, .. }) => rows
                .iter()
                .map(|r| r[0].render())
                .collect::<Vec<_>>()
                .join(","),
            Ok(_) => panic!("{sql}: not a query"),
            Err(e) => panic!("{sql}: {}", e.message),
        };
        assert_eq!(got, want, "{sql}");
    }
}
