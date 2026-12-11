//! The cast registry (spec/design/layout-classes.md §13.9, host-types.md §5.2) and the json types in
//! host signatures: what the corpus cannot express — the registry equal to the engine over every pair
//! of built-in scalar types, registered casts in the same registry with their coercion cost
//! (builtin-registration.md D9), and json, jsonb and jsonpath as a host function's result and a host
//! operator's and aggregate's argument. Mirrors impl/go/cast_registry_test.go and
//! impl/go/host_probe_test.go.

use jed::value::Value;
use jed::{
    CastContext, Database, Decimal, EngineError, Environment, HostCast, HostFunction, HostIntClass,
    HostType, MemoryOptions, Outcome, ScalarType, Session, SessionOptions, SqlState, Volatility,
};

use crate::cast_registry::preloaded_cast;
use crate::host_type::SigType;

/// Every built-in scalar type: the preloaded types the registry's preloaded entries name.
const BUILTIN_CAST_TYPES: &[&str] = &[
    "i16",
    "i32",
    "i64",
    "decimal",
    "f32",
    "f64",
    "boolean",
    "text",
    "bpchar",
    "bytea",
    "uuid",
    "timestamp",
    "timestamptz",
    "date",
    "time",
    "interval",
    "json",
    "jsonb",
    "jsonpath",
];

fn session(environment: Environment, stmts: &[&str]) -> Session {
    let mut s = Database::create_memory(MemoryOptions {
        environment,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default());
    for q in stmts {
        s.query_outcome(q, &[])
            .unwrap_or_else(|e| panic!("setup {q:?}: {}", e.message));
    }
    s
}

/// The signature type of built-in type `name`: a scalar member's, or a scalarless built-in's entry
/// (builtin-registration.md §3.6 item 5).
fn sig(name: &str) -> SigType {
    SigType::builtin_named(name).unwrap_or_else(|| panic!("unknown type {name}"))
}

/// §13.9 item 3: over every ordered pair of built-in scalar types, the cast the engine admits in each
/// context is exactly the registry's preloaded entry. Explicit is CAST of a non-literal operand;
/// assignment is a store, by INSERT … SELECT and by UPDATE (both must agree); implicit is
/// unification, a CASE in either arm order whose result is the target (the conversion the implicit
/// sites make without a written cast). A jsonpath target has no column, so it has no store to probe;
/// casts.toml lists no assignment cast to it.
#[test]
fn cast_registry_matches_the_engine() {
    let mut cols = String::new();
    for n in BUILTIN_CAST_TYPES {
        if *n != "jsonpath" {
            cols.push_str(&format!(", c_{n} {n}"));
        }
    }
    let env = Environment::default();
    let mut s = session(
        env.clone(),
        &[&format!("CREATE TABLE t (id i32 PRIMARY KEY{cols})")],
    );
    let operand = |n: &str| {
        if n == "jsonpath" {
            "(c_text::jsonpath)".to_string()
        } else {
            format!("c_{n}")
        }
    };
    let hosts = &env.functions().hosts;
    let mut failures = Vec::new();
    for a in BUILTIN_CAST_TYPES {
        for b in BUILTIN_CAST_TYPES {
            if a == b {
                continue;
            }
            let (from, to) = (sig(a), sig(b));
            let entry = hosts.lookup_cast(&from, &to);
            if entry.is_some_and(|e| !e.preloaded()) {
                panic!("{a} -> {b}: a registered entry in an environment that registers none");
            }
            let bare = preloaded_cast(&from, &to);
            if bare.map(|e| e.context) != entry.map(|e| e.context) {
                failures.push(format!(
                    "{a} -> {b}: the environment's registry and the preloaded entries disagree"
                ));
            }
            let want = |ctx: CastContext| entry.is_some_and(|e| e.applies_in(ctx));
            let mut admits = |sql: &str| s.query_outcome(sql, &[]).is_ok();

            let explicit = admits(&format!("SELECT CAST({} AS {b}) FROM t", operand(a)));
            if explicit != want(CastContext::Explicit) {
                failures.push(format!(
                    "{a} -> {b} explicit: engine admits {explicit}, registry {}",
                    want(CastContext::Explicit)
                ));
            }
            if *b != "jsonpath" {
                let ins = admits(&format!(
                    "INSERT INTO t (id, c_{b}) SELECT 1, {} FROM t",
                    operand(a)
                ));
                let upd = admits(&format!("UPDATE t SET c_{b} = {}", operand(a)));
                let w = want(CastContext::Assignment);
                if ins != w || upd != w {
                    failures.push(format!(
                        "{a} -> {b} assignment: INSERT … SELECT {ins}, UPDATE {upd}, registry {w}"
                    ));
                }
            } else if want(CastContext::Assignment) {
                failures.push(format!(
                    "{a} -> jsonpath: an assignment entry to a type with no store"
                ));
            }
            let mut implicit = false;
            for q in [
                format!(
                    "SELECT CASE WHEN id = 1 THEN {} ELSE {} END FROM t",
                    operand(a),
                    operand(b)
                ),
                format!(
                    "SELECT CASE WHEN id = 1 THEN {} ELSE {} END FROM t",
                    operand(b),
                    operand(a)
                ),
            ] {
                if let Ok(out) = s.query_outcome(&q, &[])
                    && out.column_types()[0] == sig(b).canonical_name()
                {
                    implicit = true;
                }
            }
            if implicit != want(CastContext::Implicit) {
                failures.push(format!(
                    "{a} -> {b} implicit: engine unifies {implicit}, registry {}",
                    want(CastContext::Implicit)
                ));
            }
        }
    }
    assert!(failures.is_empty(), "{}", failures.join("\n"));
}

/// A registered cast is an entry of the same registry, beside the preloaded ones, with its declared
/// coercion cost.
#[test]
fn cast_registry_holds_registered_casts() {
    let money = HostType::new_int(
        "money",
        "test/money",
        HostIntClass::Int64,
        |s: &str| {
            s.trim_start_matches('$')
                .parse::<i64>()
                .map_err(|_| EngineError::new(SqlState::InvalidTextRepresentation, "bad amount"))
        },
        |v: i64| format!("${v}"),
    );
    let env = Environment::builder()
        .register_type(money)
        .unwrap()
        .register_function(HostFunction::new(
            "m2d",
            vec!["money"],
            "decimal",
            Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| {
                Ok(Value::Decimal(Decimal::from_i64(0)))
            }),
        ))
        .unwrap()
        .register_cast(HostCast::new("money", "numeric", "m2d", CastContext::Implicit).cost(4))
        .unwrap()
        .build();
    let reg = env.functions();
    let money = reg.hosts.sig_type("money").unwrap();
    let e = reg
        .hosts
        .lookup_cast(&money, &SigType::Scalar(ScalarType::Decimal))
        .expect("money -> decimal");
    let hc = e.host.expect("a registered entry");
    assert_eq!(e.context, CastContext::Implicit);
    assert_eq!(reg.function(hc.func).name, "m2d");
    assert_eq!(hc.cost, 4);
    let p = reg
        .hosts
        .lookup_cast(
            &SigType::Scalar(ScalarType::Int16),
            &SigType::Scalar(ScalarType::Int32),
        )
        .expect("i16 -> i32");
    assert!(p.preloaded() && p.context == CastContext::Implicit);
}

/// json, jsonb and jsonpath are preloaded types, so a host function may return one and a host
/// operator or aggregate may take one (host-types.md §2.2): the corpus's layouts functions
/// (types/host_json_args_jed.test) take them as arguments; here the other sites. Mirrors impl/go
/// TestHostJSONFamilySignatures.
#[test]
fn host_json_family_signatures() {
    let mut b = Environment::builder();
    for f in [
        HostFunction::new(
            "mk_jsonb",
            vec!["i64"],
            "jsonb",
            Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| {
                Ok(Value::Jsonb(crate::json::jsonb_in(
                    r#"{"a": 1, "b": [1, 2]}"#,
                )?))
            }),
        ),
        HostFunction::new(
            "mk_json",
            vec!["i64"],
            "json",
            Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| {
                Ok(Value::Json(r#"{"a":  1}"#.into()))
            }),
        ),
        HostFunction::new(
            "mk_path",
            vec!["i64"],
            "jsonpath",
            Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| {
                Ok(Value::JsonPath(r#"$."a""#.into()))
            }),
        ),
        HostFunction::new(
            "jb_plus",
            vec!["jsonb", "i64"],
            "i64",
            Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                let n = match &a[0] {
                    Value::Jsonb(crate::json::JsonNode::Array(elems)) => elems.len(),
                    _ => 0,
                };
                let Value::Int(k) = a[1] else {
                    unreachable!("an i64 argument")
                };
                Ok(Value::Int(i64::try_from(n).unwrap() + k))
            }),
        ),
    ] {
        b = b
            .register_function(f.volatility(Volatility::Immutable))
            .unwrap();
    }
    let b = b
        .register_operator(jed::HostOperator::new("+", "jb_plus", "jsonb", "i64"))
        .unwrap()
        .register_aggregate(
            jed::HostAggregate::new(
                "jb_count",
                vec!["jsonb"],
                "i64",
                "i64",
                Box::new(|_ctx: &mut jed::HostContext<'_>, st: &Value, _: &[Value]| {
                    let Value::Int(n) = st else {
                        unreachable!("an i64 state")
                    };
                    Ok(Value::Int(n + 1))
                }),
            )
            .initial(Value::Int(0)),
        )
        .unwrap();
    let mut s = session(
        b.build(),
        &[
            "CREATE TABLE j (id i64 PRIMARY KEY, b jsonb, a json)",
            "INSERT INTO j VALUES (1, '[1, 2]', '[3]'), (2, '{}', NULL)",
        ],
    );
    let mut rows = |sql: &str| -> Vec<Vec<String>> {
        match s.query_outcome(sql, &[]) {
            Ok(Outcome::Query { rows, .. }) => rows
                .iter()
                .map(|r| r.iter().map(Value::render).collect())
                .collect(),
            Ok(Outcome::Statement { .. }) => Vec::new(),
            Err(e) => panic!("{sql}: {}: {}", e.code(), e.message),
        }
    };
    for (sql, want) in [
        (
            "SELECT mk_jsonb(1) -> 'b', jsonb_typeof(mk_jsonb(1))",
            vec![vec!["[1, 2]", "object"]],
        ),
        (
            "SELECT mk_json(1), mk_json(1) -> 'a'",
            vec![vec![r#"{"a":  1}"#, "1"]],
        ),
        (
            r#"SELECT jsonb_path_query_first('{"a": 2}', mk_path(1))"#,
            vec![vec!["2"]],
        ),
        (
            "SELECT b + 1 FROM j ORDER BY id",
            vec![vec!["3"], vec!["1"]],
        ),
        ("SELECT '[7]' + 1, '[7]'::jsonb + 2", vec![vec!["2", "3"]]),
        (
            "SELECT jb_count(b), jb_count(a::jsonb), jb_count('[1]') FROM j",
            vec![vec!["2", "1", "2"]],
        ),
    ] {
        assert_eq!(rows(sql), want, "{sql}");
    }
    rows("INSERT INTO j SELECT 3, mk_jsonb(1), mk_json(1)");
    assert_eq!(
        rows("SELECT b, a FROM j WHERE id = 3"),
        vec![vec![r#"{"a": 1, "b": [1, 2]}"#, r#"{"a":  1}"#]],
        "stored host results"
    );
}
