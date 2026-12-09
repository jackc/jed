//! A host function's call notation (builtin-registration.md §3.1 items 4–5; extensibility.md
//! §4.2.7): what the corpus (types/host_call_notation_jed.test) cannot express — the registration's
//! rejections, the values a kernel receives through a default or a variadic spread, and resolutions
//! over function sets the layouts extension does not register. Mirrors
//! impl/go/host_call_form_test.go.

use std::sync::{Arc, Mutex};

use jed::value::{ArrayVal, Value};
use jed::{
    Environment, EnvironmentBuilder, HostFunction, HostKernel, MemoryOptions, Outcome, Session,
    SessionOptions, Volatility,
};

/// A kernel rendering its arguments joined by '|', NULL as "∅".
fn join_kernel() -> HostKernel {
    Box::new(|_ctx, args| Ok(Value::Text(join(args))))
}

fn join(args: &[Value]) -> String {
    args.iter()
        .map(|a| match a {
            Value::Null => "∅".to_string(),
            v => v.render(),
        })
        .collect::<Vec<_>>()
        .join("|")
}

/// A kernel returning a constant text.
fn text_kernel(s: &'static str) -> HostKernel {
    Box::new(move |_ctx, _args| Ok(Value::Text(s.to_string())))
}

fn db_ext(environment: Environment, setup: &[&str]) -> Session {
    let mut db = jed::Database::create_memory(MemoryOptions {
        environment,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default());
    for sql in setup {
        db.query_outcome(sql, &[])
            .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message));
    }
    db
}

fn register(fs: Vec<HostFunction>) -> Environment {
    fs.into_iter()
        .fold(Environment::builder(), |b, f| {
            b.register_function(f)
                .unwrap_or_else(|e| panic!("register: {}", e.message))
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

/// Assert `sql` fails with `code` and, when `message` is not empty, a message containing it.
fn want_err(db: &mut Session, sql: &str, code: &str, message: &str) {
    match db.query_outcome(sql, &[]) {
        Ok(_) => panic!("{sql:?}: expected {code}, got success"),
        Err(e) => {
            assert_eq!(e.state.code(), code, "{sql}: {}", e.message);
            assert!(
                e.message.contains(message),
                "{sql}: message {:?}, want it to contain {message:?}",
                e.message
            );
        }
    }
}

fn want_code(r: jed::Result<EnvironmentBuilder>, code: &str, message: &str) {
    match r {
        Ok(_) => panic!("registered, want {code}"),
        Err(e) => {
            assert_eq!(e.state.code(), code, "{}", e.message);
            assert!(
                e.message.contains(message),
                "message {:?}, want it to contain {message:?}",
                e.message
            );
        }
    }
}

fn f(name: &'static str, args: &[&'static str], result: &'static str) -> HostFunction {
    HostFunction::new(name, args.to_vec(), result, join_kernel())
}

// Names, defaults and VARIADIC are checked at registration as PostgreSQL's CREATE FUNCTION checks
// them.
#[test]
fn call_notation_registration_errors() {
    for (hf, code, message) in [
        (
            f("f", &["i64", "i64"], "text").param_names(&["a"]),
            "42P13",
            "1 parameter names for 2 parameters",
        ),
        (
            f("f", &["i64", "i64"], "text").param_names(&["a", "a"]),
            "42P13",
            "parameter name \"a\" used more than once",
        ),
        (
            f("f", &["i64"], "text").defaults(vec![Value::Int(1), Value::Int(2)]),
            "42P13",
            "2 defaults for 1 parameters",
        ),
        (
            f("f", &["i64"], "text").defaults(vec![Value::Text("x".to_string())]),
            "42804",
            "not a value of type i64",
        ),
        (
            f("f", &["i32"], "text").defaults(vec![Value::Int(1 << 40)]),
            "22003",
            "out of range",
        ),
        (
            f("f", &["i64[]"], "text").defaults(vec![Value::Int(1)]),
            "42804",
            "not a value of type i64[]",
        ),
        (
            f("f", &["anyelement"], "text").defaults(vec![Value::Int(1)]),
            "0A000",
            "parameter 1 of type anyelement",
        ),
        (
            f("f", &["family:integer"], "text").defaults(vec![Value::Int(1)]),
            "0A000",
            "family:integer",
        ),
        (
            f("f", &["i64"], "text").variadic(),
            "42P13",
            "VARIADIC parameter must be an array",
        ),
        (
            f("f", &["i64[]", "i64"], "text").variadic(),
            "42P13",
            "VARIADIC parameter must be an array",
        ),
        (
            f("f", &["anyelement"], "text").variadic(),
            "42P13",
            "VARIADIC parameter must be an array",
        ),
        (f("f", &[], "text").variadic(), "42P13", "needs a parameter"),
    ] {
        want_code(Environment::builder().register_function(hf), code, message);
    }
    // What PostgreSQL accepts is accepted: unnamed parameters among named ones, a NULL default, an
    // array default, and a VARIADIC T[], anyarray, anycompatiblearray or array-of-range parameter.
    let mut b = Environment::builder();
    for hf in [
        f("ok", &["i64", "text"], "text")
            .param_names(&["", "b"])
            .defaults(vec![Value::Null]),
        f("ok", &["i64[]"], "text")
            .variadic()
            .defaults(vec![Value::Array(ArrayVal::one_dim(vec![Value::Int(1)]))]),
        f("ok", &["text", "anyarray"], "text").variadic(),
        f("ok", &["anycompatiblearray"], "anycompatible").variadic(),
        f("ok", &["int4range[]"], "text").variadic(),
    ] {
        b = b
            .register_function(hf)
            .unwrap_or_else(|e| panic!("register: {}", e.message));
    }
    // VARIADIC is no part of a signature's identity, as in PostgreSQL: f(i64[]) is
    // f(VARIADIC i64[]).
    want_code(
        b.register_function(f("ok", &["i64[]"], "text")),
        "42723",
        "",
    );
}

// Named and mixed notation place each argument at its parameter, the omitted ones taking their
// defaults; a name no candidate has, a parameter given twice, or a required one omitted leaves no
// candidate (42883), and a name repeated or a positional argument after a named one is 42601.
#[test]
fn named_arguments_and_defaults() {
    let env = register(vec![
        f("nf", &["i64", "text", "i64"], "text")
            .param_names(&["a", "b", "c"])
            .defaults(vec![Value::Text("x".to_string()), Value::Int(0)]),
        f("pos", &["i64"], "text").param_names(&["x"]),
        f("pos", &["text"], "text").param_names(&["y"]),
        f("make_interval", &["text"], "text").param_names(&["label"]),
        f("amb", &["i64"], "text"),
        f("amb", &["i64", "i64"], "text").defaults(vec![Value::Int(7)]),
    ]);
    let mut db = db_ext(env, &[]);
    for (sql, want) in [
        ("SELECT nf(1)", "1|x|0"),
        ("SELECT nf(1, 'y')", "1|y|0"),
        ("SELECT nf(1, 'y', 2)", "1|y|2"),
        ("SELECT nf(c => 5, a => 2)", "2|x|5"),
        ("SELECT nf(1, c => 3)", "1|x|3"),
        ("SELECT nf(b => 'q', a => CAST(4 AS i32))", "4|q|0"),
        ("SELECT pos(x => 1)", "1"),
        ("SELECT pos(y => 'a')", "a"),
        // A name a dedicated resolver owns: make_interval's resolver declines the name, and the
        // host function takes the call (extensibility.md §4.2 "A name a dedicated resolver owns").
        ("SELECT make_interval(label => 'x')", "x"),
        ("SELECT make_interval(days => 2)::text", "2 days"),
        ("SELECT amb(1, 2)", "1|2"),
    ] {
        assert_eq!(one_val(&mut db, sql), want, "{sql}");
    }
    for (sql, code, message) in [
        ("SELECT nf(b => 'q')", "42883", ""),
        ("SELECT nf(1, a => 2)", "42883", ""),
        (
            "SELECT nf(1, d => 2)",
            "42883",
            "has no parameter named \"d\"",
        ),
        ("SELECT nf(a => 1, a => 2)", "42601", "used more than once"),
        (
            "SELECT nf(a => 1, 2)",
            "42601",
            "positional argument cannot follow named argument",
        ),
        ("SELECT nf()", "42883", ""),
        ("SELECT nf(1, 'y', 2, 3)", "42883", ""),
        // Both amb(i64) and amb(i64, i64 DEFAULT 7) take amb(1): ambiguous, as in PostgreSQL.
        ("SELECT amb(1)", "42725", ""),
        ("SELECT amb(CAST(1 AS i32))", "42725", ""),
        // amb has no parameter names.
        (
            "SELECT amb(a => 1)",
            "42883",
            "has no parameter named \"a\"",
        ),
    ] {
        want_err(&mut db, sql, code, message);
    }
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

// A variadic parameter collects its trailing arguments into an array of the bound element type —
// the kernel sees them converted as arguments are — or, with the VARIADIC keyword, takes an array as
// it is.
#[test]
fn variadic_arguments() {
    let seen: Arc<Mutex<Vec<&'static str>>> = Arc::default();
    let record = || -> HostKernel {
        let seen = Arc::clone(&seen);
        Box::new(move |_ctx, args| {
            *seen.lock().unwrap() = match &args[args.len() - 1] {
                Value::Array(a) => a.elements.iter().map(kind).collect(),
                _ => Vec::new(),
            };
            Ok(Value::Text(join(args)))
        })
    };
    let env = register(vec![
        // Immutable, so a call of constants folds: the folded constructor converts as the evaluated
        // one.
        HostFunction::new("vdec", vec!["decimal[]"], "text", record())
            .variadic()
            .volatility(Volatility::Immutable),
        HostFunction::new("vf", vec!["f64[]"], "text", record()).variadic(),
        HostFunction::new("vcat", vec!["text", "anyarray"], "text", record()).variadic(),
        HostFunction::new(
            "vpick",
            vec!["anycompatiblearray"],
            "anycompatiblearray",
            Box::new(|_ctx, args| Ok(args[0].clone())),
        )
        .variadic(),
        // A function taking the arguments as declared masks a variadic one's spread (PostgreSQL).
        HostFunction::new("vm", vec!["i64"], "text", text_kernel("plain")),
        HostFunction::new("vm", vec!["i64[]"], "text", text_kernel("variadic")).variadic(),
        // A variadic parameter with a default takes a call that omits it.
        f("vd", &["text", "i64[]"], "text")
            .variadic()
            .defaults(vec![Value::Array(ArrayVal::one_dim(Vec::new()))]),
    ]);
    let mut db = db_ext(env, &[]);
    for (sql, want, kinds) in [
        (
            "SELECT vdec(1, CAST(2 AS i16), 2.5)",
            "{1,2,2.5}",
            vec!["decimal", "decimal", "decimal"],
        ),
        (
            "SELECT vf(CAST(1 AS f32), 2.5)",
            "{1,2.5}",
            vec!["f64", "f64"],
        ),
        ("SELECT vcat('-', 1, 2)", "-|{1,2}", vec!["int", "int"]),
        (
            "SELECT vcat('-', VARIADIC ARRAY['a', 'b'])",
            "-|{a,b}",
            vec!["text", "text"],
        ),
        (
            "SELECT vdec(VARIADIC '{3,4}')",
            "{3,4}",
            vec!["decimal", "decimal"],
        ),
    ] {
        assert_eq!(one_val(&mut db, sql), want, "{sql}");
        assert_eq!(*seen.lock().unwrap(), kinds, "{sql}: the kernel's elements");
    }
    for (sql, want) in [
        ("SELECT vpick(1, 2.5)", "{1,2.5}"),
        ("SELECT vm(CAST(1 AS i32))", "plain"),
        ("SELECT vm(1, 2)", "variadic"),
        ("SELECT vm(VARIADIC ARRAY[1])", "variadic"),
        ("SELECT vd('a')", "a|{}"),
        ("SELECT vd('a', 1)", "a|{1}"),
    ] {
        assert_eq!(one_val(&mut db, sql), want, "{sql}");
    }
    for sql in [
        "SELECT vdec()",
        "SELECT vdec(VARIADIC 5)",
        "SELECT vcat('-', 1, 'x'::text)",
        "SELECT vcat(VARIADIC ARRAY['a'])",
        // Named notation does not reach a variadic function.
        "SELECT vd(a => 'x')",
        // The VARIADIC keyword reaches only a variadic function.
        "SELECT vm(VARIADIC 1)",
    ] {
        want_err(&mut db, sql, "42883", "");
    }
}

// A bare string literal adapts to an array or range slot by the type's input, as PostgreSQL coerces
// an unknown literal (builtin-registration.md §3.1 item 5), and a bind parameter takes the slot's
// type.
#[test]
fn literal_into_container_slot() {
    let empty_object = jed::json::jsonb_in("{}").unwrap();
    let env = register(vec![
        HostFunction::new(
            "alen",
            vec!["text[]"],
            "i64",
            Box::new(|_ctx, a| {
                Ok(match &a[0] {
                    Value::Array(arr) => Value::Int(arr.elements.len() as i64),
                    _ => Value::Null,
                })
            }),
        ),
        f("rshow", &["int8range"], "text"),
        // The jsonpath query functions' shape: a jsonb constant default, a bare literal as a path.
        f("jp", &["jsonb", "jsonpath", "jsonb", "boolean"], "text")
            .param_names(&["target", "path", "vars", "silent"])
            .defaults(vec![Value::Jsonb(empty_object), Value::Bool(false)]),
    ]);
    let mut db = db_ext(env, &[]);
    assert_eq!(one_val(&mut db, "SELECT alen('{a,b,c}')"), "3");
    assert_eq!(one_val(&mut db, "SELECT rshow('[1,5)')"), "[1,5)");
    assert_eq!(
        one_val_p(
            &mut db,
            "SELECT alen($1)",
            &[Value::Array(ArrayVal::one_dim(vec![Value::Text(
                "x".to_string()
            )]))]
        ),
        "1"
    );
    want_err(&mut db, "SELECT alen('{a,b')", "22P02", "");
    assert_eq!(
        one_val(&mut db, r#"SELECT jp('{"a":1}', '$.a', silent => true)"#),
        r#"{"a": 1}|$."a"|{}|true"#
    );
}

// The call node is the declared-order call: EXPLAIN prints a default as its constant and a spread
// as its ARRAY constructor; a defaulted or named call of a concrete function backs an index as the
// function does.
#[test]
fn call_notation_node_and_index() {
    let env = register(vec![
        f("dz", &["i64", "i64"], "text")
            .param_names(&["a", "b"])
            .defaults(vec![Value::Int(9)])
            .volatility(Volatility::Immutable)
            .component_id("test/dz"),
        f("vs", &["i64[]"], "text").variadic(),
    ]);
    let mut db = db_ext(
        env,
        &[
            "CREATE TABLE t (id i32 PRIMARY KEY, x i64)",
            "INSERT INTO t VALUES (1, 4), (2, 5)",
        ],
    );
    for (sql, explains) in [
        (
            "EXPLAIN (VERBOSE, COSTS FALSE) SELECT dz(x) FROM t",
            "dz(#1, 9)",
        ),
        (
            "EXPLAIN (VERBOSE, COSTS FALSE) SELECT dz(b => 1, a => x) FROM t",
            "dz(#1, 1)",
        ),
        (
            "EXPLAIN (VERBOSE, COSTS FALSE) SELECT vs(x, 2) FROM t",
            "vs(array[#1, 2])",
        ),
    ] {
        let Outcome::Query { rows, .. } = db
            .query_outcome(sql, &[])
            .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message))
        else {
            panic!("{sql}: expected rows");
        };
        let found = rows
            .iter()
            .flatten()
            .any(|v| !matches!(v, Value::Null) && v.render().contains(explains));
        assert!(found, "{sql}: EXPLAIN lacks {explains:?}: {rows:?}");
    }
    db.query_outcome("CREATE INDEX t_dz ON t (dz(x))", &[])
        .unwrap_or_else(|e| panic!("create index: {}", e.message));
    assert_eq!(
        one_val(&mut db, "SELECT id FROM t WHERE dz(x) = '5|9'"),
        "2"
    );
    assert_eq!(
        one_val(&mut db, "SELECT id FROM t WHERE dz(a => x) = '4|9'"),
        "1"
    );
}
