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
fn operator_slot_env() -> Environment {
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
        ("SELECT sum(w) FROM m", Err("42883")),
        // With no cast into text, the literal's input error stands.
        ("SELECT w LIKE '1%' FROM m", Err("22P02")),
        // A comparison keeps its own rule: amt and i64 reconcile through amt → i64.
        ("SELECT a = 5 FROM m WHERE id = 1", Ok("true")),
        // A resolver-routed function (host-types.md §5.2 "A resolver-routed function's argument")
        // retries with amt → i64 once the call as written declines.
        (
            "SELECT gcd(a, 15), lcm(a, 3), div(a, 2), mod(a, 3), width_bucket(a, 0, 10, 5) FROM m WHERE id = 1",
            Ok("5|15|2|2|3"),
        ),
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
