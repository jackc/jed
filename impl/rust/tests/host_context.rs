//! The host kernel context, non-strict registration and size-scaled cost
//! (spec/design/builtin-registration.md §3.2 items 1–2, §3.1 item 3; extensibility.md §4.2.4) — the
//! host seams the corpus (types/host_context_jed.test) cannot see: the registration defaults, that a
//! call charges through its context, every gating error, a failure the kernel ignores, how a NULL
//! reaches each kernel form, that a registered cast stays strict, and that a speculative prefetch
//! that uses its context is replayed row by row with a one-row call's rows and cost. A context is
//! built on the caller's stack for each call (no `Box`, no `Vec`), so a call allocates nothing for
//! it by construction; Go's TestHostContextAllocatesNothingPerCall counts allocations. Mirrors
//! impl/go/host_context_test.go.

use std::sync::{Arc, Mutex};

use jed::value::Value;
use jed::{
    CastContext, DeclaredType, EngineError, Environment, HostAggregate, HostCast, HostContext,
    HostFunction, HostIntClass, HostType, Lane, LaneError, LaneOut, MemoryOptions, Outcome,
    ScalarType, Session, SessionOptions, SqlState, Volatility,
};

fn db_ext(environment: Environment, stmts: &[&str]) -> Session {
    let mut db = jed::Database::create_memory(MemoryOptions {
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

fn env_with(funcs: Vec<HostFunction>) -> Environment {
    let mut b = Environment::builder();
    for f in funcs {
        b = b
            .register_function(f)
            .unwrap_or_else(|e| panic!("register: {}", e.message()));
    }
    b.build()
}

/// A table `t(id i64 PRIMARY KEY, a i64)` of `n` rows `(g, g)`, with `a` NULL where `g % 10 = 0`.
fn batch_db(f: HostFunction, n: i64) -> Session {
    db_ext(
        env_with(vec![f]),
        &[
            "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
            &format!(
                "INSERT INTO t SELECT g, CASE WHEN g % 10 = 0 THEN NULL ELSE g END \
                 FROM generate_series(1, {n}) AS g"
            ),
        ],
    )
}

fn err_of(db: &mut Session, sql: &str) -> EngineError {
    match db.query_outcome(sql, &[]) {
        Ok(_) => panic!("{sql:?}: expected an error, got success"),
        Err(e) => e,
    }
}

fn rows_of(db: &mut Session, sql: &str) -> Vec<Vec<Value>> {
    match db
        .query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()))
    {
        Outcome::Query { rows, .. } => rows,
        Outcome::Statement { .. } => panic!("expected a query result for {sql:?}"),
    }
}

/// Rows rendered as `[[v …] …]` for comparison.
fn render_rows(rows: &[Vec<Value>]) -> String {
    let rows: Vec<String> = rows
        .iter()
        .map(|r| {
            let vals: Vec<String> = r.iter().map(Value::render).collect();
            format!("[{}]", vals.join(" "))
        })
        .collect();
    format!("[{}]", rows.join(" "))
}

/// A statement's outcome (rows + cost, or error code + message), rendered for comparison.
fn batch_run(db: &mut Session, sql: &str) -> String {
    match db.query_outcome(sql, &[]) {
        Ok(Outcome::Query { rows, cost, .. }) => format!("rows {rows:?} cost {cost}"),
        Ok(Outcome::Statement {
            cost,
            rows_affected,
        }) => format!("affected {rows_affected:?} cost {cost}"),
        Err(e) => format!("error {} {}", e.code(), e.message()),
    }
}

/// A statement's outcome followed by the table's contents afterwards.
fn site_run(db: &mut Session, sql: &str, after: &str) -> String {
    let mut r = batch_run(db, sql);
    if !after.is_empty() {
        r += " | ";
        r += &batch_run(db, after);
    }
    r
}

fn int(v: &Value) -> i64 {
    match v {
        Value::Int(n) => *n,
        _ => 0,
    }
}

#[test]
fn host_context_registration_defaults() {
    let row = HostFunction::new(
        "f",
        vec![ScalarType::Int64],
        ScalarType::Int64,
        |_ctx, a: &[Value]| Ok(a[0].clone()),
    );
    let batch = HostFunction::batched(
        "f",
        vec![ScalarType::Int64],
        ScalarType::Int64,
        Box::new(
            |_ctx: &mut HostContext<'_>, a: &[Vec<Value>], out: &mut Vec<Value>| {
                out.extend(a[0].iter().cloned());
                Ok(())
            },
        ),
    );
    let lane = HostFunction::lanes(
        "f",
        vec![ScalarType::Int64],
        ScalarType::Int64,
        Box::new(|_: &mut HostContext<'_>, _: &[Lane<'_>], _: &mut LaneOut<'_>| Ok(())),
    );
    for f in [&row, &batch, &lane] {
        assert!(
            f.strict && f.per_byte == 0,
            "defaults: strict {} per_byte {}, want strict and no size cost",
            f.strict,
            f.per_byte
        );
    }
    let env = env_with(vec![
        HostFunction::new(
            "g",
            vec![ScalarType::Int64],
            ScalarType::Int64,
            |_ctx, a: &[Value]| Ok(a[0].clone()),
        )
        .strict(false)
        .size_cost(3),
    ]);
    let hf = env.functions().function(0);
    assert!(
        !hf.strict && hf.per_byte == 3,
        "declared: strict {} per_byte {}",
        hf.strict,
        hf.per_byte
    );
    let e = Environment::builder()
        .register_function(
            HostFunction::new(
                "h",
                vec![ScalarType::Int64],
                ScalarType::Int64,
                |_ctx, a: &[Value]| Ok(a[0].clone()),
            )
            .size_cost(-1),
        )
        .err()
        .expect("a negative size cost is refused");
    assert_eq!(e.code(), "22023");
}

#[test]
fn host_context_charges_through_a_batch_of_one_call() {
    // A batch-of-one call that charges, reserves and checks cancellation through its context, made
    // the way the evaluator makes it: the context lives on the caller's stack, borrowing the meter.
    let env = env_with(vec![
        HostFunction::new(
            "f",
            vec![ScalarType::Int64],
            ScalarType::Int64,
            |ctx: &mut HostContext<'_>, a: &[Value]| {
                ctx.charge(2)?;
                ctx.reserve_scalar(8)?;
                ctx.check_cancel()?;
                Ok(a[0].clone())
            },
        )
        .volatility(Volatility::Immutable),
    ]);
    let hf = env.functions().function(0);
    let mut m = jed::cost::Meter::new();
    for _ in 0..101 {
        let mut args = [Value::Int(7)];
        let mut ctx = HostContext::for_func(
            hf,
            None,
            None,
            Some(&mut m),
            None,
            jed::executor::HostCallView::of(hf, None),
        );
        let out = hf.call_one(&mut ctx, &mut args, &hf.arg_types).unwrap();
        assert_eq!(out, Value::Int(7));
    }
    assert_eq!(m.accrued, 101 * 2);
}

/// A host function (volatility `v`) whose kernel reads one session input: the time zone, the input
/// collation, the transaction clock or the random source.
fn context_reader(name: &str, v: Volatility, input: &'static str) -> HostFunction {
    let (args, result) = match input {
        "collation" => (vec![ScalarType::Text], DeclaredType::from(ScalarType::Text)),
        "clock" => (vec![], DeclaredType::from("timestamptz")),
        _ => (
            vec![ScalarType::Int64],
            DeclaredType::from(ScalarType::Int64),
        ),
    };
    HostFunction::new(
        name,
        args,
        result,
        move |ctx: &mut HostContext<'_>, a: &[Value]| match input {
            "zone" => Ok(Value::Int(i64::from(ctx.time_zone_offset(int(&a[0]))?))),
            "collation" => Ok(Value::Text(ctx.collation()?)),
            "clock" => Ok(Value::Timestamptz(ctx.transaction_time()?)),
            _ => {
                let mut b = [0u8; 2];
                ctx.random_fill(&mut b)?;
                Ok(Value::Int(i64::from(b[0]) << 8 | i64::from(b[1])))
            }
        },
    )
    .volatility(v)
}

#[test]
fn host_context_gates_session_inputs_by_volatility() {
    let mut b = Environment::builder();
    for f in [
        context_reader("imm_zone", Volatility::Immutable, "zone"),
        context_reader("imm_coll", Volatility::Immutable, "collation"),
        context_reader("imm_clock", Volatility::Immutable, "clock"),
        context_reader("imm_rand", Volatility::Immutable, "random"),
        context_reader("stable_zone", Volatility::Stable, "zone"),
        context_reader("stable_coll", Volatility::Stable, "collation"),
        context_reader("stable_clock", Volatility::Stable, "clock"),
        context_reader("stable_rand", Volatility::Stable, "random"),
        context_reader("vol_rand", Volatility::Volatile, "random"),
        context_reader("vol_zone", Volatility::Volatile, "zone"),
    ] {
        b = b.register_function(f).unwrap();
    }
    // An aggregate declares no volatility, so it reads no session input.
    let agg = HostAggregate::new(
        "zone_agg",
        vec!["i64"],
        "i64",
        "i64",
        Box::new(|ctx: &mut HostContext<'_>, state: &Value, a: &[Value]| {
            let off = ctx.time_zone_offset(int(&a[0]))?;
            Ok(Value::Int(int(state) + i64::from(off)))
        }),
    )
    .initial(Value::Int(0));
    b = b.register_aggregate(agg).unwrap();
    let mut s = db_ext(
        b.build(),
        &[
            "CREATE TABLE t (id i64 PRIMARY KEY, s text)",
            "INSERT INTO t VALUES (1, 'x'), (2, 'y')",
        ],
    );
    for (sql, code) in [
        ("SELECT imm_zone(id) FROM t", "38004"),
        ("SELECT imm_coll(s) FROM t", "38004"),
        ("SELECT imm_clock()", "38004"),
        ("SELECT imm_rand(id) FROM t", "38004"),
        ("SELECT stable_rand(id) FROM t", "38004"),
        ("SELECT zone_agg(id) FROM t", "38004"),
        // A constant call of an immutable reader is not folded (its read fails) and fails at run
        // time.
        ("SELECT imm_zone(1)", "38004"),
    ] {
        let e = err_of(&mut s, sql);
        assert_eq!(e.code(), code, "{sql}: {}", e.message());
        assert!(
            e.message().contains("may read"),
            "{sql}: message {:?}",
            e.message()
        );
    }
    for (sql, want) in [
        ("SELECT stable_zone(id) FROM t ORDER BY id", "[[0] [0]]"),
        ("SELECT vol_zone(id) FROM t ORDER BY id", "[[0] [0]]"),
        ("SELECT stable_coll(s) FROM t ORDER BY id", "[[C] [C]]"),
        (
            r#"SELECT stable_coll(s COLLATE "C") FROM t ORDER BY id"#,
            "[[C] [C]]",
        ),
        ("SELECT stable_clock() = now()", "[[true]]"),
    ] {
        assert_eq!(render_rows(&rows_of(&mut s, sql)), want, "{sql}");
    }
    // The random source is readable from a VOLATILE function.
    rows_of(&mut s, "SELECT vol_rand(id) FROM t");
}

#[test]
fn host_context_failure_the_kernel_ignores_still_fails() {
    let ignore = HostFunction::new(
        "ignore",
        vec![ScalarType::Int64],
        ScalarType::Int64,
        |ctx: &mut HostContext<'_>, a: &[Value]| {
            let _ = ctx.charge(int(&a[0])); // the error is dropped
            Ok(a[0].clone())
        },
    )
    .volatility(Volatility::Immutable);
    let negative = HostFunction::new(
        "negative",
        vec![ScalarType::Int64],
        ScalarType::Int64,
        |ctx: &mut HostContext<'_>, a: &[Value]| {
            ctx.charge(-1)?;
            Ok(a[0].clone())
        },
    )
    .volatility(Volatility::Immutable);
    let ignore_zone = HostFunction::new(
        "ignore_zone",
        vec![ScalarType::Int64],
        ScalarType::Int64,
        |ctx: &mut HostContext<'_>, a: &[Value]| {
            let _ = ctx.time_zone_offset(0);
            Ok(a[0].clone())
        },
    )
    .volatility(Volatility::Immutable);
    let mut s = db_ext(
        env_with(vec![ignore, negative, ignore_zone]),
        &[
            "CREATE TABLE t (id i64 PRIMARY KEY)",
            "INSERT INTO t VALUES (1000)",
        ],
    );
    s.set_max_cost(crate::Limit::At(100)).unwrap();
    assert_eq!(err_of(&mut s, "SELECT ignore(id) FROM t").code(), "54P01");
    assert_eq!(err_of(&mut s, "SELECT negative(id) FROM t").code(), "22023");
    assert_eq!(
        err_of(&mut s, "SELECT ignore_zone(id) FROM t").code(),
        "38004"
    );
}

#[test]
fn host_non_strict_null_reaches_every_kernel_form() {
    // Each form returns -1 for a NULL argument and the argument otherwise; the lane kernel records
    // whether its lane marked any row NULL.
    let lane_saw_nulls = Arc::new(Mutex::new(false));
    let saw = lane_saw_nulls.clone();
    let row = HostFunction::new(
        "nz",
        vec![ScalarType::Int64],
        ScalarType::Int64,
        |_ctx, a: &[Value]| {
            Ok(match a[0] {
                Value::Null => Value::Int(-1),
                ref v => v.clone(),
            })
        },
    );
    let batch = HostFunction::batched(
        "nz",
        vec![ScalarType::Int64],
        ScalarType::Int64,
        Box::new(
            |_ctx: &mut HostContext<'_>, a: &[Vec<Value>], out: &mut Vec<Value>| {
                for v in &a[0] {
                    out.push(match v {
                        Value::Null => Value::Int(-1),
                        v => v.clone(),
                    });
                }
                Ok(())
            },
        ),
    );
    let lane = HostFunction::lanes(
        "nz",
        vec![ScalarType::Int64],
        ScalarType::Int64,
        Box::new(
            move |ctx: &mut HostContext<'_>, a: &[Lane<'_>], out: &mut LaneOut<'_>| {
                let nulls = ctx.lane_nulls(0);
                let out = out.as_i64();
                for (i, &v) in a[0].as_i64().iter().enumerate() {
                    if nulls.is_some_and(|n| n[i]) {
                        if v != 0 {
                            return Err(LaneError::new(
                                i,
                                EngineError::new(
                                    SqlState::InvalidParameterValue,
                                    "a NULL lane row is not zero",
                                ),
                            ));
                        }
                        *saw.lock().unwrap() = true;
                        out[i] = -1;
                    } else {
                        out[i] = v;
                    }
                }
                Ok(())
            },
        ),
    );
    for (name, f) in [("row", row), ("batch", batch), ("lane", lane)] {
        let mut s = batch_db(f.volatility(Volatility::Immutable).strict(false), 200);
        for sql in [
            "SELECT id, nz(a) FROM t",             // in hand: prefetched
            "SELECT id, nz(a) FROM t ORDER BY id", // pulled
            "SELECT sum(nz(a)) FROM t",            // an aggregate operand
        ] {
            let rows = rows_of(&mut s, sql);
            if sql.starts_with("SELECT sum") {
                // 1..200 less the multiples of ten (2100), and -1 for each of the 20 NULLs.
                assert_eq!(rows[0][0].render(), "17980", "{name} {sql}");
                continue;
            }
            for r in &rows {
                let id = int(&r[0]);
                let want = if id % 10 == 0 { -1 } else { id };
                assert_eq!(r[1], Value::Int(want), "{name} {sql}: row {id}");
            }
        }
    }
    assert!(
        *lane_saw_nulls.lock().unwrap(),
        "the lane kernel never saw a NULL row"
    );
}

#[test]
fn host_registered_cast_stays_strict() {
    let calls = Arc::new(Mutex::new(0));
    let c = calls.clone();
    let env = Environment::builder()
        .register_type(HostType::new_int(
            "small",
            "test/small",
            HostIntClass::Int16,
            |t: &str| {
                t.trim_start_matches('$').parse::<i64>().map_err(|_| {
                    EngineError::new(SqlState::InvalidTextRepresentation, "bad amount")
                })
            },
            |v: i64| format!("${v}"),
        ))
        .and_then(|b| {
            b.register_function(
                HostFunction::new(
                    "nz_bool",
                    vec!["small"],
                    "bool",
                    move |_ctx, a: &[Value]| {
                        *c.lock().unwrap() += 1;
                        Ok(Value::Bool(match &a[0] {
                            Value::Null => true,
                            v => v.as_host_int() != Some(0),
                        }))
                    },
                )
                .volatility(Volatility::Immutable)
                .strict(false),
            )
        })
        .and_then(|b| {
            b.register_cast(HostCast::new(
                "small",
                "bool",
                "nz_bool",
                CastContext::Explicit,
            ))
        })
        .unwrap_or_else(|e| panic!("register: {}", e.message()))
        .build();
    let mut s = db_ext(
        env,
        &[
            "CREATE TABLE t (id i64 PRIMARY KEY, v small)",
            "INSERT INTO t VALUES (1, NULL), (2, '$3')",
        ],
    );
    let rows = rows_of(&mut s, "SELECT CAST(v AS bool) FROM t ORDER BY id");
    assert_eq!(rows[0][0], Value::Null, "a NULL casts to NULL");
    assert_eq!(rows[1][0], Value::Bool(true));
    assert_eq!(
        *calls.lock().unwrap(),
        1,
        "the cast's function never runs for NULL"
    );
    // Called directly, the function receives the NULL.
    let rows = rows_of(&mut s, "SELECT nz_bool(v) FROM t WHERE id = 1");
    assert_eq!(rows[0][0], Value::Bool(true), "direct call");
}

#[test]
fn host_speculative_context_use_replays_row_by_row() {
    // A batch kernel that charges per row: the first prefetch is speculative and abandoned at its
    // first charge, and every later row is a one-row call, so rows and cost equal the row kernel's.
    type Calls = Arc<Mutex<Vec<usize>>>;
    let charging = |calls: Calls| {
        HostFunction::batched(
            "host_twice",
            vec![ScalarType::Int64],
            ScalarType::Int64,
            Box::new(
                move |ctx: &mut HostContext<'_>, a: &[Vec<Value>], out: &mut Vec<Value>| {
                    calls.lock().unwrap().push(a[0].len());
                    for v in &a[0] {
                        ctx.charge(3)?;
                        out.push(Value::Int(int(v) * 2));
                    }
                    Ok(())
                },
            ),
        )
        .volatility(Volatility::Immutable)
    };
    let charging_row = || {
        HostFunction::new(
            "host_twice",
            vec![ScalarType::Int64],
            ScalarType::Int64,
            |ctx: &mut HostContext<'_>, a: &[Value]| {
                ctx.charge(3)?;
                Ok(Value::Int(int(&a[0]) * 2))
            },
        )
        .volatility(Volatility::Immutable)
    };
    for (label, sql, after) in super::host_lane::LANE_SITE_QUERIES {
        for budget in [0, 400] {
            let calls: Calls = Arc::new(Mutex::new(Vec::new()));
            let mut batched = batch_db(charging(calls.clone()), 200);
            let mut single = batch_db(charging_row(), 200);
            batched
                .set_max_cost(crate::Limit::effective((budget) as u64))
                .unwrap();
            single
                .set_max_cost(crate::Limit::effective((budget) as u64))
                .unwrap();
            let (l, r) = (
                site_run(&mut batched, sql, after),
                site_run(&mut single, sql, after),
            );
            assert_eq!(
                l,
                r,
                "{label} (budget {budget}): batched vs single:\n{}\n{}",
                &l[..l.len().min(300)],
                &r[..r.len().min(300)]
            );
            // Each call site speculates once at most: its first prefetch is abandoned and the site
            // is disabled for the rest of the statement.
            let batches = calls.lock().unwrap().iter().filter(|&&n| n > 1).count();
            let sites = sql.matches("host_twice").count();
            assert!(
                batches <= sites,
                "{label}: {batches} multi-row calls over {sites} call sites: {:?}",
                calls.lock().unwrap()
            );
        }
    }
}
