//! A json, jsonb or jsonpath value from the host — a bind parameter or a host function's result — is
//! read through its type's input (api.md §5, extensibility.md §4.2, jsonpath.md §1): json_in checks
//! a json text (22P02), jsonb_in rebuilds a jsonb value from its text, and jsonpath_in compiles a
//! path and keeps its canonical text (42601 for a malformed one). These bind host value kinds the
//! corpus's `# params:` directive does not spell (a json, jsonb or jsonpath `Value`) and host
//! kernels the corpus cannot register; the text-parameter cases are in
//! suites/types/host_json_args_jed.test. Mirrors impl/go/host_json_input_test.go.

use jed::value::{ArrayVal, Value};
use jed::{
    Decimal, Environment, HostFunction, Lane, LaneOut, MemoryOptions, Outcome, ScalarType, Session,
    SessionOptions, Volatility,
};

use crate::json::JsonNode;

fn db_ext(environment: Environment, stmts: &[&str]) -> Session {
    let mut db = jed::Database::create_memory(MemoryOptions {
        environment,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default());
    for s in stmts {
        run(&mut db, s);
    }
    db
}

fn run(db: &mut Session, sql: &str) {
    db.query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message));
}

fn rows_p(db: &mut Session, sql: &str, params: &[Value]) -> Vec<Vec<Value>> {
    match db
        .query_outcome(sql, params)
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message))
    {
        Outcome::Query { rows, .. } => rows,
        Outcome::Statement { .. } => panic!("expected a query result for {sql:?}"),
    }
}

fn one_val_p(db: &mut Session, sql: &str, params: &[Value]) -> Value {
    let rows = rows_p(db, sql, params);
    assert!(
        rows.len() == 1 && rows[0].len() == 1,
        "{sql:?}: expected exactly one scalar row"
    );
    rows.into_iter().next().unwrap().into_iter().next().unwrap()
}

fn one_val(db: &mut Session, sql: &str) -> Value {
    one_val_p(db, sql, &[])
}

/// The SQLSTATE of running `sql` with `params`; the statement must fail.
fn err_code_p(db: &mut Session, sql: &str, params: &[Value]) -> String {
    match db.query_outcome(sql, params) {
        Ok(_) => panic!("{sql:?}: expected an error, got success"),
        Err(e) => e.code().to_string(),
    }
}

/// A statement's outcome (rows, or error code + message), rendered for comparison.
fn outcome(db: &mut Session, sql: &str) -> String {
    match db.query_outcome(sql, &[]) {
        Ok(Outcome::Query { rows, .. }) => format!("rows {rows:?}"),
        Ok(Outcome::Statement { rows_affected, .. }) => format!("affected {rows_affected:?}"),
        Err(e) => format!("error {} {}", e.code(), e.message),
    }
}

/// A varbytes lane's rows as text.
fn lane_strings(l: &Lane<'_>) -> Vec<String> {
    (0..l.len())
        .map(|i| String::from_utf8(l.row(i).to_vec()).unwrap())
        .collect()
}

fn text_of(v: &Value) -> String {
    match v {
        Value::Text(s) => s.clone(),
        v => panic!("expected a text argument, got {v:?}"),
    }
}

/// A malformed json result of a host function — row, batch or lane kernel — is 22P02 at the call,
/// so no malformed json reaches an operator (json's `->` walks the text assuming it well formed), a
/// codec or a column.
#[test]
fn host_json_result_is_read_through_json_in() {
    fn doc(s: &str) -> String {
        if s == "bad" {
            r#"{"a": "#.to_string()
        } else {
            s.to_string()
        }
    }
    let row = HostFunction::new(
        "row_doc",
        vec![ScalarType::Text],
        ScalarType::Json,
        Box::new(
            |_ctx: &mut jed::HostContext<'_>, args: &[Value]| -> jed::Result<Value> {
                Ok(Value::Json(doc(&text_of(&args[0]))))
            },
        ),
    );
    let batch = HostFunction::batched(
        "batch_doc",
        vec![ScalarType::Text],
        ScalarType::Json,
        Box::new(
            |_ctx: &mut jed::HostContext<'_>,
             args: &[Vec<Value>],
             out: &mut Vec<Value>|
             -> jed::Result<()> {
                for v in &args[0] {
                    out.push(Value::Json(doc(&text_of(v))));
                }
                Ok(())
            },
        ),
    );
    let lane = HostFunction::lanes(
        "lane_doc",
        vec![ScalarType::Text],
        ScalarType::Json,
        Box::new(
            |_ctx: &mut jed::HostContext<'_>, args: &[Lane<'_>], out: &mut LaneOut<'_>| {
                for (o, v) in out.as_var().iter_mut().zip(lane_strings(&args[0])) {
                    o.extend_from_slice(doc(&v).as_bytes());
                }
                Ok(())
            },
        ),
    );
    let mut b = Environment::builder();
    for f in [row, batch, lane] {
        b = b
            .register_function(f.volatility(Volatility::Immutable))
            .unwrap_or_else(|e| panic!("register: {}", e.message));
    }
    let mut s = db_ext(
        b.build(),
        &[
            "CREATE TABLE d (id i32 PRIMARY KEY, src text)",
            r#"INSERT INTO d VALUES (1, '{"a": 1}'), (2, 'bad'), (3, '[2]')"#,
            "CREATE TABLE j (id i32 PRIMARY KEY, j json)",
        ],
    );
    for f in ["row_doc", "batch_doc", "lane_doc"] {
        let v = one_val(&mut s, &format!(r#"SELECT {f}('{{"a" :1}}') -> 'a'"#));
        assert_eq!(v.render(), "1", "{f} -> 'a'");
        for q in [
            format!("SELECT {f}(src) -> 'a' FROM d ORDER BY id"),
            format!("SELECT {f}('bad')"),
            format!("INSERT INTO j SELECT id, {f}(src) FROM d"),
        ] {
            assert_eq!(err_code_p(&mut s, &q, &[]), "22P02", "{q}");
        }
        assert_eq!(
            outcome(&mut s, &format!("SELECT {f}(src) FROM d ORDER BY id")),
            "error 22P02 invalid input syntax for type json",
            "{f}"
        );
    }
    assert_eq!(
        one_val(&mut s, "SELECT count(*) FROM j").render(),
        "0",
        "a malformed json result was stored"
    );
}

/// A host function's jsonpath result is compiled by jsonpath_in and replaced by its canonical text;
/// a malformed one is 42601 at the call.
#[test]
fn host_jsonpath_result_is_canonical() {
    let row = HostFunction::new(
        "row_path",
        vec![ScalarType::Text],
        ScalarType::JsonPath,
        Box::new(
            |_ctx: &mut jed::HostContext<'_>, args: &[Value]| -> jed::Result<Value> {
                Ok(Value::JsonPath(text_of(&args[0])))
            },
        ),
    );
    let lane = HostFunction::lanes(
        "lane_path",
        vec![ScalarType::Text],
        ScalarType::JsonPath,
        Box::new(
            |_ctx: &mut jed::HostContext<'_>, args: &[Lane<'_>], out: &mut LaneOut<'_>| {
                for (o, v) in out.as_var().iter_mut().zip(lane_strings(&args[0])) {
                    o.extend_from_slice(v.as_bytes());
                }
                Ok(())
            },
        ),
    );
    let mut b = Environment::builder();
    for f in [row, lane] {
        b = b
            .register_function(f.volatility(Volatility::Immutable))
            .unwrap_or_else(|e| panic!("register: {}", e.message));
    }
    let mut s = db_ext(
        b.build(),
        &["CREATE TABLE p (id i32 PRIMARY KEY, p jsonpath)"],
    );
    for f in ["row_path", "lane_path"] {
        let v = one_val(&mut s, &format!("SELECT {f}('lax $ . a [*]')"));
        assert!(
            matches!(&v, Value::JsonPath(t) if t == r#"$."a"[*]"#),
            "{f} = {v:?}"
        );
        let v = one_val(
            &mut s,
            &format!(r#"SELECT jsonb_path_query_first('{{"a": [5]}}', {f}('$ . a[0]'))"#),
        );
        assert_eq!(v.render(), "5", "{f} in a path function");
        assert_eq!(
            err_code_p(&mut s, &format!("SELECT {f}('$.(')"), &[]),
            "42601"
        );
        run(&mut s, "DELETE FROM p");
        run(&mut s, &format!("INSERT INTO p VALUES (1, {f}('$ . b'))"));
        assert_eq!(
            one_val(&mut s, "SELECT p FROM p").render(),
            r#"$."b""#,
            "{f} stored"
        );
    }
}

/// A json, jsonb or jsonpath parameter accepts the matching host value or its text form, read
/// through the type's input (api.md §5): a text value binds to a jsonpath parameter (42804 before
/// v75), a jsonpath value is canonicalized, a malformed json value is 22P02, and a jsonb value is
/// rebuilt by jsonb_in. Containers are read element by element.
#[test]
fn json_parameters_read_through_input() {
    let mut s = db_ext(
        Environment::default(),
        &["CREATE TABLE p (id i32 PRIMARY KEY, p jsonpath, ps jsonpath[], j json, b jsonb)"],
    );
    let doc = r#"{"a": [1, 2]}"#;
    for path in [
        Value::Text("$ . a[*] ? (@ > 1)".to_string()),
        Value::JsonPath("$ . a[*] ? (@ > 1)".to_string()),
    ] {
        let p = std::slice::from_ref(&path);
        let v = one_val_p(&mut s, &format!("SELECT jsonb_path_exists('{doc}', $1)"), p);
        assert_eq!(v, Value::Bool(true), "jsonb_path_exists with {path:?}");
        let v = one_val_p(&mut s, &format!("SELECT '{doc}'::jsonb @? $1"), p);
        assert_eq!(v, Value::Bool(true), "@? with {path:?}");
        let v = one_val_p(&mut s, "SELECT $1::jsonpath", p);
        assert!(
            matches!(&v, Value::JsonPath(t) if t == r#"$."a"[*]?(@ > 1)"#),
            "$1::jsonpath with {path:?} = {v:?}"
        );
    }
    for bad in [
        Value::Text("$.(".to_string()),
        Value::JsonPath("$.(".to_string()),
    ] {
        let p = std::slice::from_ref(&bad);
        assert_eq!(
            err_code_p(&mut s, "SELECT jsonb_path_exists('{}', $1)", p),
            "42601"
        );
        assert_eq!(
            err_code_p(&mut s, "INSERT INTO p (id, p) VALUES (9, $1)", p),
            "42601"
        );
    }
    run(&mut s, "DELETE FROM p");
    let n = |x: i64| JsonNode::Number(Decimal::from_i64(x));
    s.query_outcome(
        "INSERT INTO p VALUES (1, $1, $2, $3, $4)",
        &[
            Value::JsonPath("$ . x".to_string()),
            Value::Array(ArrayVal::one_dim(vec![
                Value::JsonPath("$ . y".to_string()),
                Value::Text("strict $.z".to_string()),
                Value::Null,
            ])),
            Value::Json(r#"{"k" : 1, "k": 2}"#.to_string()),
            Value::Jsonb(JsonNode::Object(vec![
                ("z".to_string(), n(1)),
                ("a".to_string(), n(2)),
                ("a".to_string(), n(3)),
            ])),
        ],
    )
    .unwrap_or_else(|e| panic!("insert: {}", e.message));
    let rows = rows_p(&mut s, "SELECT p, ps, j, b, b -> 'a' FROM p", &[]);
    let got: Vec<String> = rows[0].iter().map(Value::render).collect();
    assert_eq!(
        got,
        [
            r#"$."x""#,
            r#"{"$.\"y\"","strict $.\"z\"",NULL}"#,
            r#"{"k" : 1, "k": 2}"#,
            r#"{"a": 3, "z": 1}"#,
            "3",
        ]
    );
    let bad_json = [Value::Json(r#"{"a": "#.to_string())];
    assert_eq!(
        err_code_p(&mut s, "INSERT INTO p (id, j) VALUES (2, $1)", &bad_json),
        "22P02"
    );
    assert_eq!(
        err_code_p(&mut s, "SELECT $1::json -> 'a'", &bad_json),
        "22P02"
    );
    let bad_paths = [Value::Array(ArrayVal::one_dim(vec![Value::JsonPath(
        "$.(".to_string(),
    )]))];
    assert_eq!(
        err_code_p(&mut s, "INSERT INTO p (id, ps) VALUES (2, $1)", &bad_paths),
        "42601"
    );
}
