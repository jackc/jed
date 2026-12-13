//! Host functions with family, polymorphic and container signatures (builtin-registration.md §3.1
//! items 1–2; extensibility.md §4.2.6): what the corpus (types/host_signature_jed.test) cannot
//! express — the registration's rejections, the values a kernel receives, the checked result, and
//! the candidate tie rule. Mirrors impl/go/host_signature_test.go.

use std::sync::{Arc, Mutex};

use jed::value::{ArrayVal, Value};
use jed::{
    EngineError, Environment, EnvironmentBuilder, HostFunction, HostIntClass, HostKernel,
    HostOperator, HostType, MemoryOptions, Outcome, Session, SessionOptions, SqlState,
};

fn identity() -> HostKernel {
    Box::new(|_ctx, args| Ok(args[0].clone()))
}

fn db_ext(environment: Environment) -> Session {
    jed::Database::create_memory(MemoryOptions {
        environment,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
}

fn register(fs: Vec<HostFunction>) -> Environment {
    fs.into_iter()
        .fold(Environment::builder(), |b, f| {
            let name = f.name.clone();
            b.register_function(f)
                .unwrap_or_else(|e| panic!("register {name}: {}", e.message))
        })
        .build()
}

/// The one value of a one-row, one-column query over `params`, rendered.
fn one_val_p(db: &mut Session, sql: &str, params: &[Value]) -> String {
    match db
        .query_outcome(sql, params)
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message))
    {
        Outcome::Query { rows, .. } => {
            assert_eq!(rows.len(), 1, "{sql}");
            rows[0][0].render()
        }
        Outcome::Statement { .. } => panic!("expected a query result for {sql:?}"),
    }
}

fn one_val(db: &mut Session, sql: &str) -> String {
    one_val_p(db, sql, &[])
}

fn err_of_p(db: &mut Session, sql: &str, params: &[Value]) -> EngineError {
    match db.query_outcome(sql, params) {
        Ok(_) => panic!("{sql:?}: expected an error, got success"),
        Err(e) => e,
    }
}

fn err_of(db: &mut Session, sql: &str) -> EngineError {
    err_of_p(db, sql, &[])
}

fn want_code(r: jed::Result<EnvironmentBuilder>, code: &str) -> EngineError {
    match r {
        Ok(_) => panic!("registered, want {code}"),
        Err(e) => {
            assert_eq!(e.state.code(), code, "{}", e.message);
            e
        }
    }
}

#[test]
fn checked_array_shape() {
    let empty = ArrayVal::try_new(vec![], vec![], vec![]).unwrap();
    assert_eq!(empty, ArrayVal::empty());
    let a = ArrayVal::try_new(vec![1, 2], vec![-1, 0], vec![Value::Int(7), Value::Null]).unwrap();
    assert_eq!(Value::Array(a).render(), "[-1:-1][0:1]={{7,NULL}}");
    let six = ArrayVal::try_new(vec![1; 6], vec![i32::MIN; 6], vec![Value::Null]).unwrap();
    assert_eq!(six.ndim(), 6);
    assert!(ArrayVal::try_new(vec![1], vec![i32::MAX - 1], vec![Value::Null]).is_ok());

    for (dims, lbs, n, code) in [
        (vec![1; 7], vec![], 1, "54000"),
        (vec![1], vec![], 1, "2202E"),
        (vec![], vec![0], 0, "2202E"),
        (vec![], vec![], 1, "2202E"),
        (vec![0], vec![1], 0, "2202E"),
        (vec![2, 2], vec![1, 1], 3, "2202E"),
        (vec![1], vec![1], 2, "2202E"),
        (vec![usize::MAX, usize::MAX], vec![0, 0], 1, "2202E"),
        (vec![1], vec![i32::MAX], 1, "54000"),
    ] {
        let e = ArrayVal::try_new(dims, lbs, vec![Value::Null; n]).unwrap_err();
        assert_eq!(e.code(), code, "{}", e.message);
    }
    // Exercise the count limit without allocating a huge input.
    assert!(jed::value::check_array_size(134_217_727).is_ok());
    assert_eq!(
        jed::value::check_array_size(134_217_728)
            .unwrap_err()
            .code(),
        "54000"
    );
}

#[test]
fn raw_array_shape_checked_at_host_boundaries() {
    let malformed = ArrayVal {
        dims: vec![2],
        lbounds: vec![1],
        elements: vec![Value::Int(7)],
    };
    let bad = malformed.clone();
    let mut db = db_ext(register(vec![
        HostFunction::new(
            "malformed",
            vec!["i32"],
            "i32[]",
            Box::new(move |_, _| Ok(Value::Array(bad.clone()))),
        ),
        HostFunction::new("echo_array", vec!["i32[]"], "i32[]", identity()),
    ]));
    let e = err_of_p(&mut db, "SELECT $1::i32[]", &[Value::Array(malformed)]);
    assert_eq!(e.code(), "2202E");
    assert_eq!(err_of(&mut db, "SELECT malformed(1)").code(), "2202E");

    // A SQL prepend can reach the last i32 subscript. An existing value of
    // that shape must still cross both boundaries without modification.
    let mut last = ArrayVal {
        dims: vec![2],
        lbounds: vec![i32::MAX - 1],
        elements: vec![Value::Int(1), Value::Int(2)],
    };
    let sql = "SELECT echo_array($1::i32[])";
    assert_eq!(
        one_val_p(&mut db, sql, &[Value::Array(last.clone())]),
        "[2147483646:2147483647]={1,2}"
    );
    last.lbounds[0] = i32::MAX;
    assert_eq!(
        err_of_p(&mut db, sql, &[Value::Array(last)]).code(),
        "54000"
    );
}

#[test]
fn host_array_operator_registration() {
    // Two array signatures occupy distinct overloads, even though their scalar
    // placeholders are identical. Array dimensions do not change the type.
    let mut b = Environment::builder();
    for ty in ["integer[]", "text[]"] {
        b = b
            .register_function(HostFunction::new("keep", vec![ty, ty], ty, identity()))
            .unwrap()
            .register_operator(HostOperator::new("##", "keep", ty, ty))
            .unwrap();
    }
    for (sym, left, right, code) in [
        ("##", "i32[][]", "i32[]", "42723"),
        ("##", "text[]", "i32[]", "42883"),
        ("##", "text", "text[]", "42883"),
        ("##", "missing[]", "text[]", "42704"),
        ("||", "text[]", "text[]", "42723"),
        ("@>", "text[]", "text[]", "42723"),
    ] {
        want_code(
            b.clone()
                .register_operator(HostOperator::new(sym, "keep", left, right)),
            code,
        );
    }
    for (input, result) in [("anyarray", "anyarray"), ("text[]", "same_as_input")] {
        let generic = b
            .clone()
            .register_function(HostFunction::new("gen", vec![input], result, identity()))
            .unwrap();
        want_code(
            generic.register_operator(HostOperator::prefix("!!", "gen", "text[]")),
            "42883",
        );
    }
    let custom = b
        .clone()
        .register_type(HostType::new_int(
            "stamp",
            "test/stamp",
            HostIntClass::Int64,
            |s| {
                s.parse()
                    .map_err(|_| EngineError::new(SqlState::InvalidTextRepresentation, "bad"))
            },
            |v| v.to_string(),
        ))
        .unwrap()
        .register_function(HostFunction::new(
            "keep",
            vec!["stamp[]", "stamp[]"],
            "stamp[]",
            identity(),
        ))
        .unwrap();
    want_code(
        custom.register_operator(HostOperator::new("@>", "keep", "stamp[]", "stamp[]")),
        "42723",
    );
    // With one unknown, an exact same-type signature wins over a mixed one.
    for (left, right) in [("i32[]", "text"), ("text", "i32[]")] {
        b = b
            .register_function(HostFunction::new(
                "mixed",
                vec![left, right],
                "text",
                Box::new(|_, _| Ok(Value::Text("mixed".into()))),
            ))
            .unwrap()
            .register_operator(HostOperator::new("##", "mixed", left, right))
            .unwrap();
    }
    let b = b
        .register_function(HostFunction::new(
            "take",
            vec!["text[]"],
            "text[]",
            identity(),
        ))
        .unwrap()
        .register_operator(HostOperator::prefix("!!", "take", "text[][]"))
        .unwrap();
    let mut db = db_ext(b.build());
    assert_eq!(one_val(&mut db, "SELECT !! ARRAY['v']"), "{v}");
    assert_eq!(one_val(&mut db, "SELECT ARRAY[42] ## ARRAY[77]"), "{42}");
    assert_eq!(one_val(&mut db, "SELECT ARRAY['a'] ## ARRAY['b']"), "{a}");
    assert_eq!(one_val(&mut db, "SELECT ARRAY[42] ## '{7}'::text"), "mixed");
    assert_eq!(one_val(&mut db, "SELECT ARRAY[42] ## '{7}'"), "{42}");
    assert_eq!(one_val(&mut db, "SELECT '{7}' ## ARRAY[42]"), "{7}");
    assert_eq!(one_val(&mut db, "SELECT ARRAY[42] ## NULL"), "NULL");
    assert_eq!(
        one_val_p(
            &mut db,
            "SELECT $1 ## ARRAY[42]",
            &[Value::Array(ArrayVal::one_dim(vec![Value::Int(7)]))]
        ),
        "{7}"
    );
}

// A signature the slots cannot decide, or a name no type or family spells, is rejected at
// registration.
#[test]
fn generic_signature_registration_errors() {
    for (args, result, code, message) in [
        (
            vec!["family:nope"],
            "i64",
            "42704",
            "unknown argument type family:nope",
        ),
        (
            vec!["nope[]"],
            "i64",
            "42704",
            "unknown argument type nope[]",
        ),
        (vec!["i64"], "nope[]", "42704", "unknown result type nope[]"),
        (
            vec!["i32"],
            "anyelement",
            "42P13",
            "requires at least one input of type anyelement, anyarray, anyenum or anyrange",
        ),
        (
            vec!["anycompatible"],
            "anyarray",
            "42P13",
            "requires at least one input of type anyelement",
        ),
        (
            vec!["anyelement"],
            "anyrange",
            "42P13",
            "requires at least one input of type anyrange",
        ),
        (
            vec!["anyarray"],
            "anycompatible",
            "42P13",
            "requires at least one input of type anycompatible",
        ),
        (
            vec!["i32"],
            "promoted",
            "42P13",
            "requires at least one family slot",
        ),
        (
            vec!["family:integer", "family:float"],
            "promoted",
            "42P13",
            "from one family",
        ),
        (
            vec!["i32"],
            "same_as_input:2",
            "42P13",
            "names argument 2 of 1",
        ),
        (
            vec!["i32"],
            "same_as_input:0",
            "42P13",
            "names argument 0 of 1",
        ),
        (vec!["i32"], "same_as_input:x", "42P13", "names no argument"),
        (
            vec!["family:integer"],
            "family:integer",
            "42P13",
            "a family is not a result type",
        ),
    ] {
        let label = format!("{args:?} -> {result}");
        let e = want_code(
            Environment::builder().register_function(HostFunction::new(
                "f",
                args,
                result,
                identity(),
            )),
            code,
        );
        assert!(
            e.message.contains(message),
            "{label}: message {:?}, want it to contain {message:?}",
            e.message
        );
    }
    // The signatures PostgreSQL's CREATE FUNCTION accepts are accepted.
    let mut b = Environment::builder();
    for (args, result) in [
        (vec!["anyelement"], "anyarray"),
        (vec!["anyarray"], "anyelement"),
        (vec!["anyrange"], "anyelement"),
        (vec!["anyenum"], "anyelement"),
        (vec!["anycompatiblearray"], "anycompatible"),
        (vec!["family:integer", "family:integer"], "promoted"),
        (vec!["i32", "text"], "same_as_input:2"),
        (vec!["i32[][]"], "i32range"),
        (vec!["family:float"], "text"),
    ] {
        let label = format!("{args:?} -> {result}");
        b = b
            .register_function(HostFunction::new("ok", args, result, identity()))
            .unwrap_or_else(|e| panic!("{label}: {}", e.message));
    }
    // One signature per name: a one-member family is its type, and T[][] is T[].
    let dup = |b: &EnvironmentBuilder, args: Vec<&str>, result: &str| {
        b.clone()
            .register_function(HostFunction::new("ok", args, result, identity()))
    };
    want_code(dup(&b, vec!["anyelement"], "anyelement"), "42723");
    want_code(dup(&b, vec!["i32[]"], "i64"), "42723");
    b = b
        .register_function(HostFunction::new("one", vec!["text"], "text", identity()))
        .unwrap();
    want_code(
        b.clone().register_function(HostFunction::new(
            "one",
            vec!["family:text"],
            "text",
            identity(),
        )),
        "42723",
    );
    // A lane kernel and an engine kernel take concrete scalar types only.
    let lane = || -> jed::HostLaneKernel { Box::new(|_ctx, _lanes, _out| Ok(())) };
    want_code(
        b.clone().register_function(HostFunction::lanes(
            "l",
            vec!["family:integer"],
            "i64",
            lane(),
        )),
        "22023",
    );
    want_code(
        b.clone()
            .register_function(HostFunction::lanes("l", vec!["i64"], "i64[]", lane())),
        "22023",
    );
    want_code(
        b.clone().register_function(HostFunction::engine_kernel(
            "k",
            vec!["anyelement", "anyelement"],
            "anyelement",
            "int64_add",
        )),
        "22023",
    );
    // A polymorphic pseudo-type name is no host type's.
    want_code(
        b.clone().register_type(HostType::new_int(
            "anyelement",
            "test/anyelement",
            HostIntClass::Int64,
            |s: &str| {
                s.parse::<i64>()
                    .map_err(|_| EngineError::new(SqlState::InvalidTextRepresentation, "bad"))
            },
            |v: i64| v.to_string(),
        )),
        "42710",
    );
    // A cast or operator binds a concrete function only.
    b = b
        .register_function(HostFunction::new(
            "to_text",
            vec!["anyelement"],
            "text",
            identity(),
        ))
        .unwrap();
    want_code(
        b.register_operator(HostOperator::new("+", "ok", "i32", "i32")),
        "42883",
    );
}

/// A value's kind, as a kernel sees it.
fn kind(v: &Value) -> &'static str {
    match v {
        Value::Null => "null",
        Value::Int(_) => "int",
        Value::Decimal(_) => "decimal",
        Value::Float32(_) => "f32",
        Value::Float64(_) => "f64",
        Value::Text(_) => "text",
        _ => "other",
    }
}

// The kernel receives each argument converted to the type its call's binding decided: an integer
// family member as itself, anycompatible arguments as their common type, an array whose elements
// widen with them widened.
#[test]
fn generic_kernel_receives_call_types() {
    let seen: Arc<Mutex<Vec<&'static str>>> = Arc::default();
    let record = || -> HostKernel {
        let seen = Arc::clone(&seen);
        Box::new(move |_ctx, args| {
            *seen.lock().unwrap() = args.iter().map(kind).collect();
            Ok(args[args.len() - 1].clone())
        })
    };
    let env = register(vec![
        HostFunction::new(
            "pick",
            vec!["anycompatible", "anycompatible"],
            "anycompatible",
            record(),
        ),
        HostFunction::new("fl", vec!["family:float"], "same_as_input", record()),
        HostFunction::new(
            "dec",
            vec!["family:decimal", "anyelement"],
            "same_as_input:2",
            record(),
        ),
    ]);
    let mut db = db_ext(env);
    for (sql, want) in [
        (
            "SELECT pick(CAST(1 AS i32), 2.5)",
            vec!["decimal", "decimal"],
        ),
        (
            "SELECT pick(2.5, CAST(1 AS i16))",
            vec!["decimal", "decimal"],
        ),
        (
            "SELECT pick(CAST(1 AS f32), CAST(2 AS f64))",
            vec!["f64", "f64"],
        ),
        ("SELECT fl(CAST(1 AS f32))", vec!["f32"]),
        ("SELECT fl(CAST(1 AS f64))", vec!["f64"]),
        // An integer fills a decimal (one-member family) slot converted to decimal.
        (
            "SELECT dec(CAST(3 AS i32), 'x'::text)",
            vec!["decimal", "text"],
        ),
    ] {
        one_val(&mut db, sql);
        assert_eq!(*seen.lock().unwrap(), want, "{sql}");
    }
}

// A generic call's result is checked against the type its rule decided for the call: another kind
// is 22000, an integer outside the decided width 22003, an array element or enum label not of the
// type 22000.
#[test]
fn generic_result_checked() {
    let env = register(vec![
        HostFunction::new(
            "as_text",
            vec!["anyelement"],
            "anyelement",
            Box::new(|_ctx, _args| Ok(Value::Text("x".into()))),
        ),
        HostFunction::new(
            "big",
            vec!["family:integer"],
            "same_as_input",
            Box::new(|_ctx, _args| Ok(Value::Int(40000))),
        ),
        HostFunction::new(
            "mixed",
            vec!["anyelement"],
            "anyarray",
            Box::new(|_ctx, _args| {
                Ok(Value::Array(ArrayVal::one_dim(vec![
                    Value::Int(1),
                    Value::Text("y".into()),
                ])))
            }),
        ),
        HostFunction::new(
            "fixed_arr",
            vec!["i32"],
            "i64[]",
            Box::new(|_ctx, _args| {
                Ok(Value::Array(ArrayVal::one_dim(vec![
                    Value::Int(1),
                    Value::Null,
                ])))
            }),
        ),
    ]);
    let mut db = db_ext(env);
    for (sql, code) in [
        ("SELECT as_text(CAST(1 AS i32))", "22000"),
        ("SELECT big(CAST(1 AS i16))", "22003"),
        ("SELECT mixed(CAST(1 AS i64))", "22000"),
    ] {
        let e = err_of(&mut db, sql);
        assert_eq!(e.state.code(), code, "{sql}: {}", e.message);
    }
    assert_eq!(one_val(&mut db, "SELECT as_text('a'::text)"), "x");
    assert_eq!(one_val(&mut db, "SELECT big(CAST(1 AS i32))"), "40000");
    assert_eq!(one_val(&mut db, "SELECT fixed_arr(1)"), "{1,NULL}");
}

// Among host candidates tied on cost, the one whose slots more arguments fill with their own type
// wins, a polymorphic slot never counting (PostgreSQL's func_select_candidate).
#[test]
fn generic_tie_most_exact() {
    let env = register(vec![
        HostFunction::new(
            "tie",
            vec!["i64", "i64"],
            "text",
            Box::new(|_ctx, _args| Ok(Value::Text("concrete".into()))),
        )
        .strict(false),
        HostFunction::new(
            "tie",
            vec!["anyelement", "anyelement"],
            "text",
            Box::new(|_ctx, _args| Ok(Value::Text("generic".into()))),
        )
        .strict(false),
    ]);
    let mut db = db_ext(env);
    for (sql, want) in [
        ("SELECT tie(CAST(1 AS i64), NULL)", "concrete"),
        ("SELECT tie(CAST(1 AS i32), CAST(2 AS i32))", "generic"),
        ("SELECT tie('a'::text, NULL)", "generic"),
    ] {
        assert_eq!(one_val(&mut db, sql), want, "{sql}");
    }
    // Two NULLs: both admit them at no cost, neither counts an exact argument, and the unknown
    // positions' categories (N against P) leave both: ambiguous (42725).
    assert_eq!(
        err_of(&mut db, "SELECT tie(NULL, NULL)").state.code(),
        "42725"
    );
}

// A bind parameter in a polymorphic slot takes the type the other arguments bind (PostgreSQL's
// rule for an unknown argument); alone in the anyelement family it cannot be typed (42804).
#[test]
fn generic_parameters() {
    let env = register(vec![
        HostFunction::new(
            "pick",
            vec!["anycompatible", "anycompatible"],
            "anycompatible",
            identity(),
        ),
        HostFunction::new("same", vec!["anyelement"], "anyelement", identity()),
        HostFunction::new(
            "twice",
            vec!["family:integer"],
            "same_as_input",
            Box::new(|_ctx, args| match &args[0] {
                Value::Int(n) => Ok(Value::Int(2 * n)),
                _ => Ok(Value::Null),
            }),
        ),
    ]);
    let mut db = db_ext(env);
    assert_eq!(
        one_val_p(&mut db, "SELECT pick($1, CAST(2 AS i64))", &[Value::Int(7)]),
        "7"
    );
    assert_eq!(
        one_val_p(&mut db, "SELECT twice($1)", &[Value::Int(21)]),
        "42"
    );
    assert_eq!(
        err_of_p(&mut db, "SELECT same($1)", &[Value::Int(1)])
            .state
            .code(),
        "42804"
    );
    assert_eq!(
        one_val_p(&mut db, "SELECT same(CAST($1 AS i32))", &[Value::Int(5)]),
        "5"
    );
}
