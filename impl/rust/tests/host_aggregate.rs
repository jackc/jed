//! Host aggregates (spec/design/extensibility.md §4.2.3, layout-classes.md §13.6 step 6b) — the
//! host seams the corpus cannot see: every registration error, shared names on reopen,
//! that a lane step folds as the same row step does (rows, cost and
//! errors), that a grouped host aggregate gives the same rows and cost when its group table spills,
//! and that `order_dependent` and the declared cost are recorded. Mirrors
//! impl/go/host_aggregate_test.go.

use std::path::PathBuf;

use jed::value::Value;
use jed::{
    CreateOptions, Database, EngineError, Environment, HostAggregate, HostFunction, Lane,
    LaneError, MemoryOptions, OpenOptions, Outcome, ScalarType, Session, SessionOptions, SqlState,
};

fn int(v: &Value) -> i64 {
    match v {
        Value::Int(n) => *n,
        other => panic!("expected an int, got {other:?}"),
    }
}

fn refuses() -> EngineError {
    EngineError::new(SqlState::InvalidParameterValue, "step refuses 9999")
}

/// A host aggregate summing squares of i64, stepping one row at a time.
fn sum_sq_row(name: &str) -> HostAggregate {
    HostAggregate::new(
        name,
        vec!["i64"],
        "i64",
        "i64",
        Box::new(
            |_ctx: &mut jed::HostContext<'_>, state: &Value, args: &[Value]| {
                let x = int(&args[0]);
                if x == 9999 {
                    return Err(refuses());
                }
                Ok(Value::Int(int(state) + x * x))
            },
        ),
    )
    .initial(Value::Int(0))
}

/// `sum_sq_row` with a lane step: the engine hands it one-row lanes.
fn sum_sq_lane(name: &str) -> HostAggregate {
    HostAggregate::lanes(
        name,
        vec!["i64"],
        "i64",
        "i64",
        Box::new(
            |_ctx: &mut jed::HostContext<'_>, state: &Value, args: &[Lane<'_>]| {
                let a = args[0].as_i64();
                if a.len() != 1 {
                    return Err(LaneError::new(
                        0,
                        EngineError::new(
                            SqlState::DataException,
                            format!("lane of {} rows", a.len()),
                        ),
                    ));
                }
                let x = a[0];
                if x == 9999 {
                    return Err(LaneError::new(0, refuses()));
                }
                Ok(Value::Int(int(state) + x * x))
            },
        ),
    )
    .initial(Value::Int(0))
}

fn agg_env(aggs: Vec<HostAggregate>) -> Environment {
    let mut b = Environment::builder();
    for a in aggs {
        b = b
            .register_aggregate(a)
            .unwrap_or_else(|e| panic!("register: {}", e.message()));
    }
    b.build()
}

/// A step that keeps the state.
fn keep() -> jed::HostAggregateStep {
    Box::new(|_ctx: &mut jed::HostContext<'_>, state: &Value, _: &[Value]| Ok(state.clone()))
}

fn code_of(r: Result<jed::EnvironmentBuilder, EngineError>) -> String {
    match r {
        Ok(_) => "ok".to_string(),
        Err(e) => e.code().to_string(),
    }
}

#[test]
fn host_aggregate_registration_errors() {
    let lane_keep = || -> jed::HostAggregateLaneStep {
        Box::new(|_ctx: &mut jed::HostContext<'_>, state: &Value, _: &[Lane<'_>]| Ok(state.clone()))
    };
    let fin = || -> jed::HostAggregateFinal {
        Box::new(|_ctx: &mut jed::HostContext<'_>, state: &Value| Ok(state.clone()))
    };
    let none: Vec<&str> = Vec::new();
    let cases: Vec<(&str, HostAggregate, &str)> =
        vec![
            (
                "unknown arg type",
                HostAggregate::new("a", vec!["nope"], "i64", "i64", keep()),
                "42704",
            ),
            (
                "unknown state type",
                HostAggregate::new("a", vec!["i64"], "nope", "i64", keep()),
                "42704",
            ),
            (
                "unknown result type",
                HostAggregate::new("a", vec!["i64"], "i64", "nope", keep()).final_fn(fin()),
                "42704",
            ),
            (
                "negative cost",
                HostAggregate::new("a", vec!["i64"], "i64", "i64", keep()).cost(-1),
                "22023",
            ),
            (
                "no args, strict, no initial",
                HostAggregate::new("a", none.clone(), "i64", "i64", keep()),
                "22023",
            ),
            (
                "polymorphic result, no polymorphic argument",
                HostAggregate::new("a", vec!["i64"], "i64", "anyelement", keep()).final_fn(fin()),
                "42P13",
            ),
            (
                "polymorphic state, no polymorphic argument",
                HostAggregate::new("a", vec!["i64"], "anyarray", "i64", keep()).final_fn(fin()),
                "42P13",
            ),
            (
                "moving initial without moving",
                HostAggregate::new("a", vec!["i64"], "i64", "i64", keep())
                    .moving_initial(Value::Int(0)),
                "22023",
            ),
            (
                "unknown moving state type",
                HostAggregate::new("a", vec!["i64"], "i64", "i64", keep()).moving(
                    "nope",
                    keep(),
                    keep(),
                ),
                "42704",
            ),
            (
                "moving state is not result, no moving final",
                HostAggregate::new("a", vec!["i64"], "i64", "i64", keep())
                    .moving("text", keep(), keep())
                    .moving_initial(Value::Text(String::new())),
                "22023",
            ),
            (
                "moving, strict, no moving initial, first arg is not the moving state",
                HostAggregate::new("a", vec!["i64"], "i64", "i64", keep())
                    .moving("i32", keep(), keep())
                    .moving_final(fin()),
                "22023",
            ),
            (
                "NULL moving initial",
                HostAggregate::new("a", vec!["i64"], "i64", "i64", keep())
                    .moving("i64", keep(), keep())
                    .moving_initial(Value::Null),
                "22023",
            ),
            (
                "moving initial of another type",
                HostAggregate::new("a", vec!["i64"], "i64", "i64", keep())
                    .moving("i64", keep(), keep())
                    .moving_initial(Value::Text("x".into())),
                "22023",
            ),
            (
                "polymorphic with a moving implementation",
                HostAggregate::new("a", vec!["anyelement"], "anyelement", "anyelement", keep())
                    .moving("i64", keep(), keep()),
                "22023",
            ),
            (
                "lane step without lane form",
                HostAggregate::lanes("a", vec!["interval"], "interval", "interval", lane_keep()),
                "22023",
            ),
            (
                "no final, state is not result",
                HostAggregate::new("a", vec!["i64"], "i64", "text", keep()),
                "22023",
            ),
            (
                "no initial, first arg is not state",
                HostAggregate::new("a", vec!["i32"], "i64", "i64", keep()),
                "22023",
            ),
            (
                "NULL initial",
                HostAggregate::new("a", vec!["i64"], "i64", "i64", keep()).initial(Value::Null),
                "22023",
            ),
            (
                "initial of another type",
                HostAggregate::new("a", vec!["i64"], "i64", "i64", keep())
                    .initial(Value::Text("x".into())),
                "22023",
            ),
            (
                "built-in scalar name",
                HostAggregate::new("abs", vec!["i64"], "i64", "i64", keep()),
                "42723",
            ),
            (
                "hand-resolved built-in name",
                HostAggregate::new("timezone", vec!["i64"], "i64", "i64", keep()),
                "42723",
            ),
            (
                "window function name",
                HostAggregate::new("row_number", vec!["i64"], "i64", "i64", keep()),
                "42723",
            ),
            (
                "ordered-set name",
                HostAggregate::new("percentile_cont", vec!["i64"], "i64", "i64", keep()),
                "42723",
            ),
            (
                "set-returning name",
                HostAggregate::new("generate_series", vec!["i64"], "i64", "i64", keep()),
                "42723",
            ),
            (
                "grouping",
                HostAggregate::new("grouping", vec!["i64"], "i64", "i64", keep()),
                "42723",
            ),
        ];
    for (name, agg, want) in cases {
        let got = code_of(Environment::builder().register_aggregate(agg));
        assert_eq!(got, want, "{name}");
    }

    // The extras that register: name(*) with an initial state, a non-strict aggregate without one
    // (its state starts NULL), a polymorphic one and a moving one.
    for agg in [
        HostAggregate::new("star", none.clone(), "i64", "i64", keep()).initial(Value::Int(0)),
        HostAggregate::new("loose", vec!["i32"], "i64", "i64", keep()).strict(false),
        HostAggregate::new(
            "poly",
            vec!["anycompatible"],
            "anycompatiblearray",
            "anycompatiblearray",
            keep(),
        )
        .strict(false),
        HostAggregate::new("mov", vec!["i64"], "i64", "i64", keep())
            .moving("i64", keep(), keep())
            .keeps_inputs()
            .volatility(jed::Volatility::Stable),
    ] {
        assert_eq!(
            code_of(Environment::builder().register_aggregate(agg)),
            "ok"
        );
    }

    // A built-in plain aggregate's name is overloadable.
    assert_eq!(
        code_of(
            Environment::builder().register_aggregate(HostAggregate::new(
                "sum",
                vec!["text"],
                "text",
                "text",
                keep()
            ))
        ),
        "ok"
    );

    // Duplicate signature; a distinct signature overloads.
    let b = Environment::builder()
        .register_aggregate(HostAggregate::new("agg", vec!["i64"], "i64", "i64", keep()))
        .unwrap();
    let dup =
        b.clone()
            .register_aggregate(HostAggregate::new("agg", vec!["i64"], "i64", "i64", keep()));
    assert_eq!(code_of(dup), "42723");
    assert_eq!(
        code_of(b.register_aggregate(HostAggregate::new(
            "agg",
            vec!["text"],
            "text",
            "text",
            keep()
        ))),
        "ok"
    );

    // 42723 both ways between a scalar and an aggregate of the same arity.
    let both = || {
        HostFunction::new(
            "both",
            vec![ScalarType::Int64],
            ScalarType::Int64,
            |_ctx: &mut jed::HostContext<'_>, args: &[Value]| Ok(args[0].clone()),
        )
    };
    let b = Environment::builder().register_function(both()).unwrap();
    assert_eq!(
        code_of(b.register_aggregate(HostAggregate::new(
            "both",
            vec!["text"],
            "text",
            "text",
            keep()
        ))),
        "42723"
    );
    let b = Environment::builder()
        .register_aggregate(HostAggregate::new(
            "both",
            vec!["text"],
            "text",
            "text",
            keep(),
        ))
        .unwrap();
    assert_eq!(code_of(b.register_function(both())), "42723");
}

#[test]
fn host_aggregate_order_dependent_recorded() {
    let env = agg_env(vec![
        HostAggregate::new("plain_agg", vec!["i64"], "i64", "i64", keep()),
        HostAggregate::new("ordered_agg", vec!["i64"], "i64", "i64", keep())
            .order_dependent()
            .cost(7),
    ]);
    let mut got: Vec<(String, bool, i64)> = env
        .functions()
        .aggregates
        .iter()
        .map(|a| (a.name.clone(), a.order_dependent, a.cost))
        .collect();
    got.sort();
    assert_eq!(
        got,
        vec![
            ("ordered_agg".to_string(), true, 7),
            ("plain_agg".to_string(), false, 1)
        ]
    );
}

fn db_ext(environment: Environment, stmts: &[&str]) -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    for s in stmts {
        db.query_outcome(s, &[])
            .unwrap_or_else(|e| panic!("setup {s:?}: {}", e.message()));
    }
    db
}

/// A statement's outcome (rows + cost, or error code + message), rendered for comparison.
fn batch_run(db: &mut Session, sql: &str) -> String {
    match db.query_outcome(sql, &[]) {
        Ok(Outcome::Query { rows, cost, .. }) => format!("rows {rows:?} cost {cost}"),
        Ok(other) => panic!("{sql}: expected a query result, got {other:?}"),
        Err(e) => format!("error {} {}", e.code(), e.message()),
    }
}

#[test]
fn host_lane_aggregate_matches_row_aggregate() {
    let mut s = db_ext(
        agg_env(vec![sum_sq_row("sq_row"), sum_sq_lane("sq_lane")]),
        &[
            "CREATE TABLE t (id i64 PRIMARY KEY, g i64, a i64)",
            "INSERT INTO t SELECT x, x % 7, CASE WHEN x % 10 = 0 THEN NULL ELSE x % 50 END \
             FROM generate_series(1, 2500) AS x",
        ],
    );
    let queries = [
        "SELECT {}(a) FROM t",
        "SELECT g, {}(a) FROM t GROUP BY g ORDER BY g",
        "SELECT g, {}(DISTINCT a) FILTER (WHERE id % 3 = 0) FROM t GROUP BY ROLLUP (g) ORDER BY g",
        "SELECT id, {}(a) OVER (ORDER BY id ROWS BETWEEN 2 PRECEDING AND CURRENT ROW) FROM t \
         WHERE id < 200 ORDER BY id",
        "SELECT {}(a) FROM t WHERE id > 5000",
        // The step refuses 9999 at the second row: the same error either way.
        "SELECT {}(x) FROM (VALUES (1::i64), (9999::i64)) AS v(x)",
    ];
    for q in queries {
        let row = batch_run(&mut s, &q.replace("{}", "sq_row"));
        let lane = batch_run(&mut s, &q.replace("{}", "sq_lane"));
        assert_eq!(row, lane, "{q}");
        assert_eq!(
            q.contains("9999"),
            row.starts_with("error 22023"),
            "{q}: got {row}"
        );
    }
}

/// A process-unique temp path (tests in parallel processes must not share one).
fn tmp(name: &str) -> PathBuf {
    std::env::temp_dir().join(format!("{}-{name}", std::process::id()))
}

/// A database's binary aggregate predates the shared name in its new environment. It
/// cannot change a call of the preloaded binary scalar into an aggregate on reopen.
#[test]
fn host_scalar_aggregate_reopen() {
    let path = tmp("host_scalar_aggregate.jed");
    let _ = std::fs::remove_file(&path);
    let db = Database::create(&path, CreateOptions::default()).unwrap();
    db.session(SessionOptions::default())
        .unwrap()
        .query_outcome(
            "CREATE AGGREGATE mix(text, text) (KERNEL = 'text_string_agg')",
            &[],
        )
        .unwrap();
    db.close().unwrap();

    let join = || -> jed::HostKernel {
        Box::new(|_, args| {
            Ok(Value::Text(
                args.iter().map(Value::render).collect::<Vec<_>>().join("|"),
            ))
        })
    };
    let environment = Environment::builder()
        .register_aggregate(sum_sq_row("mix"))
        .unwrap()
        .register_aggregate(HostAggregate::engine_kernel(
            "mix",
            Vec::<&str>::new(),
            "i64",
            "star_count",
        ))
        .unwrap()
        .register_function(
            HostFunction::new("mix", vec!["text", "text", "text"], "text", join())
                .param_names(&["x", "y", "z"])
                .defaults(vec![Value::Text("z".into())]),
        )
        .unwrap()
        .register_function(
            HostFunction::new("mix", vec!["i64", "i64[]"], "text", join()).variadic(),
        )
        .unwrap()
        .build();
    let db = Database::open_with_options(
        &path,
        OpenOptions {
            environment,
            ..Default::default()
        },
    )
    .unwrap();
    let mut s = db.session(SessionOptions::default()).unwrap();
    let text = |v: &str| Value::Text(v.into());
    assert_eq!(
        run(&mut s, "SELECT mix('a'::text, 'b'::text), mix(2), mix(*)").0,
        vec![vec![text("a|b|z"), Value::Int(4), Value::Int(1)]]
    );
    assert_eq!(
        run(&mut s, "SELECT mix(y => 'b', x => 'a'), mix(1, 2, 3, 4)").0,
        vec![vec![text("a|b|z"), text("1|{2,3,4}")]]
    );
    for sql in [
        "SELECT mix(VARIADIC 2)",
        "SELECT mix(VARIADIC 2) OVER ()",
        "SELECT mix(x => 2) OVER ()",
    ] {
        assert_eq!(
            s.query_outcome(sql, &[]).unwrap_err().code(),
            "42883",
            "{sql}"
        );
    }
    drop(s);
    db.close().unwrap();
    let _ = std::fs::remove_file(&path);
}

/// Run a query, returning `(rows, cost)`.
fn run(db: &mut Session, sql: &str) -> (Vec<Vec<Value>>, i64) {
    match db.query_outcome(sql, &[]) {
        Ok(Outcome::Query { rows, cost, .. }) => (rows, cost),
        Ok(other) => panic!("{sql}: expected a query result, got {other:?}"),
        Err(e) => panic!("{sql}: {}", e.message()),
    }
}

/// Mirrors the blocking spill tests: a grouped host aggregate, with and without a state that starts
/// NULL, gives the same rows and cost when its group table spills under a tiny work_mem.
#[test]
fn host_aggregate_spill_matches_resident() {
    let text = |v: &Value| match v {
        Value::Text(s) => s.clone(),
        other => panic!("expected text, got {other:?}"),
    };
    let join_agg = HostAggregate::new(
        "join_agg",
        vec!["i64"],
        "text",
        "text",
        Box::new(
            move |_ctx: &mut jed::HostContext<'_>, state: &Value, args: &[Value]| {
                let x = int(&args[0]);
                if x < 0 {
                    return Ok(Value::Null);
                }
                Ok(Value::Text(format!("{},{x}", text(state))))
            },
        ),
    )
    .initial(Value::Text(String::new()))
    .final_fn(Box::new(
        move |_ctx: &mut jed::HostContext<'_>, state: &Value| {
            Ok(Value::Text(format!("[{}]", text(state))))
        },
    ))
    .order_dependent();
    let first_sum = HostAggregate::new(
        "first_sum",
        vec!["i64"],
        "i64",
        "i64",
        Box::new(
            |_ctx: &mut jed::HostContext<'_>, state: &Value, args: &[Value]| {
                let x = int(&args[0]);
                if x < 0 {
                    return Ok(Value::Null);
                }
                Ok(Value::Int(int(state) + x))
            },
        ),
    );
    let dir = tmp("host_agg_spill");
    let _ = std::fs::remove_dir_all(&dir);
    std::fs::create_dir_all(&dir).unwrap();
    let path = tmp("host_agg.jed");
    let _ = std::fs::remove_file(&path);
    let db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                skip_fsync: true,
                environment: agg_env(vec![join_agg, first_sum, sum_sq_row("sq_row")]),
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    db.set_spill_dir_for_test(dir.clone());
    let mut s = db.session(SessionOptions::default()).unwrap();
    s.query_outcome("CREATE TABLE a(id i32 PRIMARY KEY, k i32, v i64)", &[])
        .unwrap();
    for i in 0..120 {
        let k = if i % 13 == 0 {
            "NULL".to_string()
        } else {
            (i % 17).to_string()
        };
        let v = if i % 11 == 0 {
            "NULL".to_string()
        } else if i == 50 || i == 77 {
            "-1".to_string()
        } else {
            i.to_string()
        };
        s.query_outcome(&format!("INSERT INTO a VALUES ({i},{k},{v})"), &[])
            .unwrap();
    }
    let queries = [
        "SELECT k, first_sum(v), sq_row(v), join_agg(v ORDER BY id) FROM a GROUP BY k",
        "SELECT k, first_sum(v), count(*) FROM a GROUP BY GROUPING SETS ((k),()) HAVING count(*)>0",
        "SELECT k, first_sum(DISTINCT v) FROM a GROUP BY k ORDER BY k",
        "SELECT first_sum(v), join_agg(v ORDER BY v DESC) FROM a",
    ];
    for q in queries {
        s.set_work_mem(crate::Limit::Unlimited).unwrap();
        let (want, want_cost) = run(&mut s, q);
        for budget in [1 << 20, 128] {
            s.set_work_mem(crate::Limit::effective((budget) as u64))
                .unwrap();
            let (got, got_cost) = run(&mut s, q);
            assert_eq!(got, want, "{q}: budget {budget} rows differ");
            assert_eq!(got_cost, want_cost, "{q}: budget {budget} cost differs");
            assert_eq!(
                std::fs::read_dir(&dir).unwrap().count(),
                0,
                "{q}: budget {budget} left spill scratch"
            );
        }
    }
    drop(s);
    drop(db);
    let _ = std::fs::remove_file(&path);
    std::fs::remove_dir_all(&dir).unwrap();
}
