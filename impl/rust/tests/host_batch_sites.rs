//! Host seams of layout-classes step 0 (second half, spec/design/layout-classes.md §13) that the
//! corpus cannot see: which rows a kernel is called with at the batching sites of extensibility.md
//! §4.2.1 (in-hand mutation sites, per-value cast loops, the WHERE over rows in hand, aggregate
//! operands), the call path's floor, `HostType::handle`, and a registered assignment cast into a
//! built-in target (host-types.md §5.2). Every batching test checks the batch kernel against the
//! single-row kernel — rows, cost, errors and table state identical — and that the batch kernel was
//! really called over more than one row. Mirrors impl/go/host_batch_sites_test.go one-for-one.

use std::sync::{Arc, Mutex};

use jed::value::Value;
use jed::{
    CastContext, Decimal, EngineError, Environment, HostCast, HostFunction, HostType,
    HostTypeHandle, MemoryOptions, Outcome, ScalarType, Session, SessionOptions, SqlState,
    Volatility,
};

/// The largest chunk a site prefetches (extensibility.md §4.2.1).
const HOST_BATCH_ROWS: usize = 1024;

/// Records the row count of every kernel call.
type Calls = Arc<Mutex<Vec<usize>>>;

fn new_calls() -> Calls {
    Arc::new(Mutex::new(Vec::new()))
}

fn calls_of(c: &Calls) -> Vec<usize> {
    c.lock().unwrap().clone()
}

/// The largest batch a kernel was called with.
fn largest(sizes: &[usize]) -> usize {
    sizes.iter().copied().max().unwrap_or(0)
}

fn refuses(x: i64) -> EngineError {
    EngineError::new(
        SqlState::InvalidParameterValue,
        format!("host_twice refuses {x}"),
    )
}

/// `host_twice(i64) -> i64` as a BATCH kernel, raising at the row whose value is `fail_at`.
fn twice_batched(calls: Calls, vol: Volatility, fail_at: Option<i64>) -> HostFunction {
    HostFunction::batched(
        "host_twice",
        vec![ScalarType::Int64],
        ScalarType::Int64,
        Box::new(
            move |_ctx: &mut jed::HostContext<'_>,
                  args: &[Vec<Value>],
                  out: &mut Vec<Value>|
                  -> jed::Result<()> {
                calls.lock().unwrap().push(args[0].len());
                for v in &args[0] {
                    let Value::Int(x) = v else {
                        unreachable!("strict + resolved i64 arg")
                    };
                    if Some(*x) == fail_at {
                        return Err(refuses(*x));
                    }
                    out.push(Value::Int(x * 2));
                }
                Ok(())
            },
        ),
    )
    .volatility(vol)
    .cost(5)
}

/// The same function as a SINGLE-ROW kernel — the batch-of-one reference.
fn twice_row(calls: Calls, fail_at: Option<i64>) -> HostFunction {
    HostFunction::new(
        "host_twice",
        vec![ScalarType::Int64],
        ScalarType::Int64,
        move |_ctx: &mut jed::HostContext<'_>, args: &[Value]| -> jed::Result<Value> {
            calls.lock().unwrap().push(1);
            let Value::Int(x) = &args[0] else {
                unreachable!("strict + resolved i64 arg")
            };
            if Some(*x) == fail_at {
                return Err(refuses(*x));
            }
            Ok(Value::Int(x * 2))
        },
    )
    .volatility(Volatility::Immutable)
    .cost(5)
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

/// The cost of a statement that must succeed.
fn cost_of(db: &mut Session, sql: &str) -> i64 {
    match db.query_outcome(sql, &[]) {
        Ok(Outcome::Query { cost, .. }) | Ok(Outcome::Statement { cost, .. }) => cost,
        Err(e) => panic!("{sql:?}: {}", e.message()),
    }
}

fn run(db: &mut Session, sql: &str) {
    db.query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()));
}

fn rows_of(db: &mut Session, sql: &str, params: &[Value]) -> Vec<Vec<Value>> {
    match db
        .query_outcome(sql, params)
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()))
    {
        Outcome::Query { rows, .. } => rows,
        Outcome::Statement { .. } => panic!("expected a query result for {sql:?}"),
    }
}

fn want_err(db: &mut Session, sql: &str, code: &str) {
    match db.query_outcome(sql, &[]) {
        Ok(_) => panic!("{sql:?}: expected {code}, got success"),
        Err(e) => assert_eq!(e.code(), code, "{sql:?}: {}", e.message()),
    }
}

/// Short for the head of a long rendering in a failure message.
fn head(s: &str) -> &str {
    &s[..s.len().min(300)]
}

/// Statements whose host call sits at one of the new batching sites. Each runs against a fresh `t`
/// of 200 rows; the follow-up query reads the resulting table state.
const BATCH_SITE_STATEMENTS: &[(&str, &str, &str)] = &[
    (
        "update set",
        "UPDATE t SET a = host_twice(a) WHERE id > 3",
        "SELECT * FROM t ORDER BY id",
    ),
    (
        "update set two calls",
        "UPDATE t SET a = host_twice(a) + host_twice(id)",
        "SELECT * FROM t ORDER BY id",
    ),
    (
        "update returning",
        "UPDATE t SET a = a + 1 WHERE id % 3 = 0 RETURNING id, host_twice(a), host_twice(old.a)",
        "SELECT * FROM t ORDER BY id",
    ),
    (
        "delete returning",
        "DELETE FROM t WHERE id < 150 RETURNING host_twice(a)",
        "SELECT * FROM t ORDER BY id",
    ),
    (
        "insert select returning",
        "INSERT INTO t SELECT g + 1000, g FROM generate_series(1, 120) AS g RETURNING host_twice(a)",
        "SELECT count(*) FROM t",
    ),
    (
        "on conflict returning",
        "INSERT INTO t SELECT g, g FROM generate_series(150, 260) AS g ON CONFLICT (id) DO UPDATE SET a = 7 RETURNING host_twice(a)",
        "SELECT * FROM t ORDER BY id",
    ),
    (
        "merge source",
        "MERGE INTO t USING (SELECT g AS id, g * 3 AS v FROM generate_series(1, 250) AS g) AS s ON t.id = s.id \
         WHEN MATCHED AND s.id % 7 <> 0 THEN UPDATE SET a = host_twice(s.v) WHEN NOT MATCHED THEN INSERT VALUES (s.id, s.v)",
        "SELECT * FROM t ORDER BY id",
    ),
    (
        "where over joined rows",
        "SELECT x.id FROM t AS x JOIN t AS y ON x.id = y.id WHERE host_twice(x.a) > 100",
        "",
    ),
    (
        "single-relation where",
        "SELECT id, a + 1 FROM t WHERE host_twice(a) > 100",
        "",
    ),
    (
        "aggregate operand",
        "SELECT sum(host_twice(a)), max(host_twice(id)) FROM t",
        "",
    ),
    (
        "grouped operand",
        "SELECT id % 4, sum(host_twice(a)) FROM t GROUP BY id % 4 ORDER BY 1",
        "",
    ),
    (
        "grouping sets",
        "SELECT id % 2, id % 3, count(host_twice(a)) FROM t GROUP BY ROLLUP (id % 2, id % 3) ORDER BY 1, 2",
        "",
    ),
];

#[test]
fn direct_fold_batches_keys_and_operands_with_both_cost_limits() {
    let calls = new_calls();
    let path = std::path::PathBuf::from(env!("CARGO_TARGET_TMPDIR")).join("batch_fold.jed");
    let _ = std::fs::remove_file(&path);
    let mut db = jed::Database::create(
        &path,
        jed::CreateOptions {
            open: jed::OpenOptions {
                skip_fsync: true,
                environment: env_with(vec![twice_batched(
                    calls.clone(),
                    Volatility::Immutable,
                    Some(500),
                )]),
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    db.query_outcome("CREATE TABLE t (id i64 PRIMARY KEY, a i64)", &[])
        .unwrap();
    db.query_outcome(
        "INSERT INTO t SELECT g, g FROM generate_series(1, 2048) g",
        &[],
    )
    .unwrap();
    db.set_max_cost(crate::Limit::At(1_000_000)).unwrap();
    db.set_lifetime_max_cost(crate::Limit::At(2_000_000))
        .unwrap();
    // Row 500 can fail in a speculative batch. It must never fail the SQL.
    for sql in [
        "SELECT sum(host_twice(a)) FROM t WHERE a <> 500",
        "SELECT count(*) FROM t WHERE a <> 500 GROUP BY host_twice(a)",
    ] {
        calls.lock().unwrap().clear();
        cost_of(&mut db, sql);
        let sizes = calls_of(&calls);
        assert!((2..=256).contains(&largest(&sizes)), "{sql}: {sizes:?}");
    }
    drop(db);
    let _ = std::fs::remove_file(&path);
    let _ = std::fs::remove_dir_all(path.with_extension("jed.lock"));
}

#[test]
fn host_batch_mutation_and_buffer_sites_match_row_kernel() {
    for &(name, sql, after) in BATCH_SITE_STATEMENTS {
        for budget in [0, 1_000_000] {
            let calls = new_calls();
            let mut batched = batch_db(
                twice_batched(calls.clone(), Volatility::Immutable, None),
                200,
            );
            let mut single = batch_db(twice_row(new_calls(), None), 200);
            if budget > 0 {
                batched
                    .set_max_cost(crate::Limit::effective((budget) as u64))
                    .unwrap();
                single
                    .set_max_cost(crate::Limit::effective((budget) as u64))
                    .unwrap();
            }
            let b = site_run(&mut batched, sql, after);
            let r = site_run(&mut single, sql, after);
            assert!(
                !b.starts_with("error") && b == r,
                "{name} (budget {budget}):\nbatched {}\nsingle  {}",
                head(&b),
                head(&r)
            );
            let sizes = calls_of(&calls);
            assert!(
                largest(&sizes) >= 2,
                "{name} (budget {budget}): largest kernel batch {}, want a prefetched batch ({sizes:?})",
                largest(&sizes)
            );
        }
    }
}

#[test]
fn host_batch_mutation_sites_raise_at_the_scalar_row() {
    // The kernel refuses a = 57 (row 57). With an earlier per-row error in the same evaluation
    // (division by zero at id = 40) the earlier row still wins, exactly as the single-row kernel
    // orders them.
    for sql in [
        "UPDATE t SET a = host_twice(a)",
        "UPDATE t SET a = 1 / (id - 40) + host_twice(a)",
        "UPDATE t SET a = host_twice(a) + 1 / (id - 60)",
        "UPDATE t SET a = a + 0 RETURNING host_twice(a)",
        "DELETE FROM t RETURNING 1 / (id - 40), host_twice(a)",
        "MERGE INTO t USING (SELECT g AS id, g AS v FROM generate_series(1, 200) AS g) AS s ON t.id = s.id WHEN MATCHED THEN UPDATE SET a = host_twice(s.v)",
        "SELECT x.id FROM t AS x JOIN t AS y ON x.id = y.id WHERE host_twice(x.a) > 0",
        "SELECT sum(host_twice(a)) FROM t",
    ] {
        let mut batched = batch_db(
            twice_batched(new_calls(), Volatility::Immutable, Some(57)),
            200,
        );
        let mut single = batch_db(twice_row(new_calls(), Some(57)), 200);
        const AFTER: &str = "SELECT * FROM t ORDER BY id";
        let b = site_run(&mut batched, sql, AFTER);
        let r = site_run(&mut single, sql, AFTER);
        assert!(
            b.starts_with("error") && b == r,
            "{sql}:\nbatched {}\nsingle  {}",
            head(&b),
            head(&r)
        );
    }
}

#[test]
fn host_batch_mutation_sites_cost_abort_matches_row_kernel() {
    // Under a ceiling the statement without its calls could just pay for plus 100 calls, the abort
    // is the single-row kernel's (same code, same message, same table).
    for (sql, base) in [
        ("UPDATE t SET a = host_twice(a)", "UPDATE t SET a = (a)"),
        (
            "UPDATE t SET a = a + 0 RETURNING host_twice(a)",
            "UPDATE t SET a = a + 0 RETURNING (a)",
        ),
        (
            "MERGE INTO t USING (SELECT g AS id, g AS v FROM generate_series(1, 2000) AS g) AS s ON t.id = s.id WHEN MATCHED THEN UPDATE SET a = host_twice(s.v)",
            "MERGE INTO t USING (SELECT g AS id, g AS v FROM generate_series(1, 2000) AS g) AS s ON t.id = s.id WHEN MATCHED THEN UPDATE SET a = (s.v)",
        ),
        (
            "SELECT x.id FROM t AS x JOIN t AS y ON x.id = y.id WHERE host_twice(x.a) > 0",
            "SELECT x.id FROM t AS x JOIN t AS y ON x.id = y.id WHERE x.a + 0 > 0",
        ),
        (
            "SELECT id % 3, sum(host_twice(a)) FROM t GROUP BY id % 3",
            "SELECT id % 3, sum((a)) FROM t GROUP BY id % 3",
        ),
    ] {
        let mut probe = batch_db(twice_row(new_calls(), None), 2000);
        let budget = cost_of(&mut probe, base) + 100 * 5;
        let calls = new_calls();
        let mut batched = batch_db(
            twice_batched(calls.clone(), Volatility::Immutable, None),
            2000,
        );
        let mut single = batch_db(twice_row(new_calls(), None), 2000);
        batched
            .set_max_cost(crate::Limit::effective((budget) as u64))
            .unwrap();
        single
            .set_max_cost(crate::Limit::effective((budget) as u64))
            .unwrap();
        let b = batch_run(&mut batched, sql);
        let r = batch_run(&mut single, sql);
        assert!(
            b.starts_with("error 54P01") && b == r,
            "{sql}:\nbatched {}\nsingle  {}",
            head(&b),
            head(&r)
        );
        batched.set_max_cost(crate::Limit::Unlimited).unwrap();
        single.set_max_cost(crate::Limit::Unlimited).unwrap();
        assert_eq!(
            batch_run(&mut batched, "SELECT * FROM t ORDER BY id"),
            batch_run(&mut single, "SELECT * FROM t ORDER BY id"),
            "{sql}: table state differs after the abort"
        );
        // The kernel ran (the abort fell inside the site), never over more rows than the whole
        // budget could pay for.
        let sizes = calls_of(&calls);
        let speculated: usize = sizes.iter().sum();
        assert!(
            speculated > 0 && speculated as i64 <= budget / 5 + 1,
            "{sql}: kernel ran over {speculated} rows (calls {sizes:?}) under a budget of {budget}"
        );
    }
}

#[test]
fn host_batch_merge_target_reading_call_stays_batch_of_one() {
    // A MERGE SET call reading the target row is not prefetched: a source row's target rows are
    // found inside the matching loop.
    let calls = new_calls();
    let mut db = batch_db(
        twice_batched(calls.clone(), Volatility::Immutable, None),
        30,
    );
    run(
        &mut db,
        "MERGE INTO t USING (SELECT g AS id FROM generate_series(1, 30) AS g) AS s ON t.id = s.id WHEN MATCHED THEN UPDATE SET a = host_twice(t.a)",
    );
    let sizes = calls_of(&calls);
    assert_eq!(largest(&sizes), 1, "want only one-row calls ({sizes:?})");
}

#[test]
fn host_batch_mutation_sites_volatile_and_single_row_never_prefetch() {
    let makers: [fn(Calls) -> HostFunction; 2] = [
        |c| twice_batched(c, Volatility::Volatile, None),
        |c| twice_row(c, None),
    ];
    for make in makers {
        let calls = new_calls();
        let mut db = batch_db(make(calls.clone()), 40);
        run(&mut db, "UPDATE t SET a = host_twice(a) WHERE id > 3");
        rows_of(&mut db, "DELETE FROM t RETURNING host_twice(a)", &[]);
        let sizes = calls_of(&calls);
        assert_eq!(largest(&sizes), 1, "want only one-row calls");
        // Every non-NULL row reached exactly once: 37 rows (4 NULL) updated, 40 (4 NULL) returned.
        assert_eq!(sizes.len(), 33 + 36);
    }
}

// ── The per-value cast loops ─────────────────────────────────────────────────────────────────────

/// Registers `up` (body = its text) and `lo` (body = its text lowercased) with the implicit cast
/// up → lo through `to_lo`, as a batch kernel (counting its calls, refusing the body `fail_at`) or a
/// single-row kernel.
fn cast_env(calls: Calls, batched: bool, fail_at: &'static str) -> Environment {
    let ident = |s: &str| -> jed::Result<Vec<u8>> { Ok(s.as_bytes().to_vec()) };
    let lower = |s: &str| -> jed::Result<Vec<u8>> { Ok(s.to_lowercase().into_bytes()) };
    let out = |b: &[u8]| String::from_utf8_lossy(b).into_owned();
    let lo = HostType::new("lo", "test/lo", lower, out);
    let lo_h = lo.handle();
    let mut b = Environment::builder();
    for ht in [HostType::new("up", "test/up", ident, out), lo] {
        b = b
            .register_type(ht)
            .unwrap_or_else(|e| panic!("register type: {}", e.message()));
    }
    let conv = move |v: &Value| -> jed::Result<Value> {
        let body = String::from_utf8_lossy(v.host_body().expect("an up value")).into_owned();
        if body == fail_at {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!("to_lo refuses {body}"),
            ));
        }
        Ok(lo_h.value(body.to_lowercase().into_bytes()))
    };
    let f = if batched {
        HostFunction::batched(
            "to_lo",
            vec!["up"],
            "lo",
            Box::new(
                move |_ctx: &mut jed::HostContext<'_>,
                      args: &[Vec<Value>],
                      out: &mut Vec<Value>|
                      -> jed::Result<()> {
                    calls.lock().unwrap().push(args[0].len());
                    for v in &args[0] {
                        out.push(conv(v)?);
                    }
                    Ok(())
                },
            ),
        )
    } else {
        HostFunction::new(
            "to_lo",
            vec!["up"],
            "lo",
            move |_ctx: &mut jed::HostContext<'_>, args: &[Value]| -> jed::Result<Value> {
                calls.lock().unwrap().push(1);
                conv(&args[0])
            },
        )
    };
    b = b
        .register_function(f.volatility(Volatility::Immutable).cost(5))
        .unwrap_or_else(|e| panic!("register function: {}", e.message()));
    b = b
        .register_cast(HostCast::new("up", "lo", "to_lo", CastContext::Implicit))
        .unwrap_or_else(|e| panic!("register cast: {}", e.message()));
    b.build()
}

/// `ups(id, v up)` of `n` rows `'V<g>'` (NULL every tenth), `los(id, v lo)` of the same values
/// lowercased, and an empty `sink(id, v lo)`.
fn cast_db(env: Environment, n: i64) -> Session {
    db_ext(
        env,
        &[
            "CREATE TABLE ups (id i64 PRIMARY KEY, v up)",
            "CREATE TABLE los (id i64 PRIMARY KEY, v lo)",
            "CREATE TABLE sink (id i64 PRIMARY KEY, v lo)",
            &format!(
                "INSERT INTO ups SELECT g, CASE WHEN g % 10 = 0 THEN NULL ELSE CAST('V' || g AS up) END FROM generate_series(1, {n}) AS g"
            ),
            &format!(
                "INSERT INTO los SELECT g, CAST('v' || g AS lo) FROM generate_series(1, {n}) AS g"
            ),
        ],
    )
}

const CAST_LOOP_STATEMENTS: &[(&str, &str, &str)] = &[
    (
        "insert select store cast",
        "INSERT INTO sink SELECT id, v FROM ups",
        "SELECT * FROM sink ORDER BY id",
    ),
    (
        "array cast",
        "SELECT CAST(array_agg(v ORDER BY id) AS lo[]) FROM ups",
        "",
    ),
    (
        "uncorrelated membership",
        "SELECT count(*) FROM los WHERE v IN (SELECT v FROM ups)",
        "",
    ),
    (
        "correlated membership",
        "SELECT count(*) FROM los AS l WHERE l.id % 50 = 0 AND l.v = ANY (SELECT u.v FROM ups AS u WHERE u.id <= l.id)",
        "",
    ),
];

#[test]
fn host_batch_cast_loops_match_row_kernel() {
    for &(name, sql, after) in CAST_LOOP_STATEMENTS {
        for budget in [0, 10_000_000] {
            let calls = new_calls();
            let mut batched = cast_db(cast_env(calls.clone(), true, ""), 1500);
            let mut single = cast_db(cast_env(new_calls(), false, ""), 1500);
            if budget > 0 {
                batched
                    .set_max_cost(crate::Limit::effective((budget) as u64))
                    .unwrap();
                single
                    .set_max_cost(crate::Limit::effective((budget) as u64))
                    .unwrap();
            }
            let b = site_run(&mut batched, sql, after);
            let r = site_run(&mut single, sql, after);
            assert!(
                !b.starts_with("error") && b == r,
                "{name} (budget {budget}):\nbatched {}\nsingle  {}",
                head(&b),
                head(&r)
            );
            // Chunks of at most 1024 values, each one call over its non-NULL values.
            let sizes = calls_of(&calls);
            let got = largest(&sizes);
            assert!(
                (2..=HOST_BATCH_ROWS).contains(&got),
                "{name} (budget {budget}): batch sizes {sizes:?}"
            );
        }
    }
}

#[test]
fn host_batch_cast_loops_raise_at_the_scalar_value() {
    for &(name, sql, after) in CAST_LOOP_STATEMENTS {
        let mut batched = cast_db(cast_env(new_calls(), true, "V57"), 300);
        let mut single = cast_db(cast_env(new_calls(), false, "V57"), 300);
        let b = site_run(&mut batched, sql, after);
        let r = site_run(&mut single, sql, after);
        assert!(
            b.contains("to_lo refuses V57") && b == r,
            "{name}:\nbatched {}\nsingle  {}",
            head(&b),
            head(&r)
        );
    }
}

#[test]
fn host_batch_cast_loops_cost_abort_matches_row_kernel() {
    // The store cast and the array cast guard per value; the abort is the single-row kernel's, and
    // the kernel ran over no more values than the headroom left at each chunk could pay for.
    for (sql, base) in [
        (
            "INSERT INTO sink SELECT id, v FROM ups",
            "SELECT id, v FROM ups",
        ),
        (
            "SELECT CAST(array_agg(v ORDER BY id) AS lo[]) FROM ups",
            "SELECT array_agg(v ORDER BY id) FROM ups",
        ),
    ] {
        let mut probe = cast_db(cast_env(new_calls(), false, ""), 1500);
        // A budget that runs out about 200 values into the cast loop.
        let budget = cost_of(&mut probe, base) + 200 * 5;
        let calls = new_calls();
        let mut batched = cast_db(cast_env(calls.clone(), true, ""), 1500);
        let mut single = cast_db(cast_env(new_calls(), false, ""), 1500);
        batched
            .set_max_cost(crate::Limit::effective((budget) as u64))
            .unwrap();
        single
            .set_max_cost(crate::Limit::effective((budget) as u64))
            .unwrap();
        let b = batch_run(&mut batched, sql);
        let r = batch_run(&mut single, sql);
        assert!(
            b.starts_with("error 54P01") && b == r,
            "{sql}:\nbatched {}\nsingle  {}",
            head(&b),
            head(&r)
        );
        let speculated: usize = calls_of(&calls).iter().sum();
        assert!(
            speculated <= 200 + 1,
            "{sql}: kernel ran over {speculated} values"
        );
    }
}

// ── The call path's floor and HostType::handle ───────────────────────────────────────────────────

/// The addresses of this thread's batch-of-one call storage (its argument columns and result).
fn call_scratch_addresses() -> (Vec<usize>, usize) {
    jed::extension::call_scratch_addresses()
}

#[test]
fn host_call_path_reuses_its_storage() {
    // A batch-of-one call through reusable storage: the argument columns and the result buffer of a
    // batch kernel are this thread's, kept from call to call (a single-row kernel's arguments are
    // the caller's own); a host result built from its handle is bound without a lookup. (Counting
    // allocations would need a counting global allocator, whose `GlobalAlloc` impl is `unsafe`;
    // Go's TestHostCallPathAllocatesNothingPerCall counts them.)
    let ty = HostType::new(
        "word",
        "test/word",
        |s: &str| -> jed::Result<Vec<u8>> { Ok(s.as_bytes().to_vec()) },
        |b: &[u8]| String::from_utf8_lossy(b).into_owned(),
    );
    let h = ty.handle();
    let reg = |f: HostFunction| -> Environment {
        Environment::builder()
            .register_type(ty.clone())
            .and_then(|b| b.register_function(f))
            .unwrap_or_else(|e| panic!("register: {}", e.message()))
            .build()
    };
    let (hr, hb) = (h.clone(), h.clone());
    for (name, env, batch) in [
        (
            "row",
            reg(HostFunction::new(
                "f",
                vec![ScalarType::Int64, ScalarType::Int64],
                "word",
                move |_ctx: &mut jed::HostContext<'_>, _: &[Value]| -> jed::Result<Value> {
                    Ok(hr.value(b"w".to_vec()))
                },
            )),
            false,
        ),
        (
            "batch",
            reg(HostFunction::batched(
                "f",
                vec![ScalarType::Int64, ScalarType::Int64],
                "word",
                Box::new(
                    move |_ctx: &mut jed::HostContext<'_>,
                          _: &[Vec<Value>],
                          out: &mut Vec<Value>|
                          -> jed::Result<()> {
                        out.push(hb.value(b"w".to_vec()));
                        Ok(())
                    },
                ),
            )),
            true,
        ),
    ] {
        let functions = env.functions();
        let f = functions.function(0);
        let call = || {
            let mut args = [Value::Int(1), Value::Int(2)];
            let mut ctx = jed::HostContext::for_func(
                f,
                None,
                None,
                None,
                None,
                jed::executor::HostCallView::of(f, None),
            );
            let out = f
                .call_one(&mut ctx, &mut args, &f.arg_types)
                .and_then(|out| functions.checked_result(0, out))
                .unwrap_or_else(|e| panic!("{name}: {}", e.message()));
            assert_eq!(out.host_type_name(), Some("word"), "{name}");
            assert_eq!(out.render(), "w", "{name}: bound to the registered type");
        };
        call(); // the storage grows once
        let before = call_scratch_addresses();
        for _ in 0..100 {
            call();
        }
        if batch {
            assert_eq!(call_scratch_addresses(), before, "{name}: storage reused");
            assert!(before.0.len() >= 2, "{name}: two argument columns");
        }
    }
}

#[test]
fn host_call_nested_in_arguments_shares_storage_safely() {
    // A host call nested in another's arguments (and a wide call past the inline arity) evaluates
    // through the same per-thread storage without disturbing the outer call's arguments.
    let int = |v: &Value| match v {
        Value::Int(x) => *x,
        _ => unreachable!("strict i64 args"),
    };
    let add = HostFunction::new(
        "hadd",
        vec![ScalarType::Int64, ScalarType::Int64],
        ScalarType::Int64,
        move |_ctx: &mut jed::HostContext<'_>, a: &[Value]| -> jed::Result<Value> {
            Ok(Value::Int(int(&a[0]) + int(&a[1])))
        },
    )
    .volatility(Volatility::Stable);
    let wide = HostFunction::batched(
        "hsum6",
        vec![ScalarType::Int64; 6],
        ScalarType::Int64,
        Box::new(
            move |_ctx: &mut jed::HostContext<'_>,
                  a: &[Vec<Value>],
                  out: &mut Vec<Value>|
                  -> jed::Result<()> {
                for i in 0..a[0].len() {
                    out.push(Value::Int(a.iter().map(|col| int(&col[i])).sum()));
                }
                Ok(())
            },
        ),
    )
    .volatility(Volatility::Stable);
    let mut db = db_ext(
        env_with(vec![add, wide]),
        &[
            "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
            "INSERT INTO t SELECT g, g * 10 FROM generate_series(1, 50) AS g",
        ],
    );
    let rows = rows_of(
        &mut db,
        "SELECT id, hadd(hadd(a, 1), hadd(id, hadd(2, a))), hsum6(id, hadd(a, a), 1, 2, hsum6(1, 1, 1, 1, 1, id), a) FROM t ORDER BY id",
        &[],
    );
    assert_eq!(rows.len(), 50);
    for r in &rows {
        let id = int(&r[0]);
        let a = id * 10;
        assert_eq!(int(&r[1]), (a + 1) + (id + (2 + a)), "row {id}");
        assert_eq!(int(&r[2]), id + 2 * a + 1 + 2 + (5 + id) + a, "row {id}");
    }
}

#[test]
fn host_type_handle_builds_the_bound_value() {
    fn send_sync_clone<T: Send + Sync + Clone>() {}
    send_sync_clone::<HostTypeHandle>();
    let ident = |s: &str| -> jed::Result<Vec<u8>> { Ok(s.as_bytes().to_vec()) };
    let out = |b: &[u8]| format!("<{}>", String::from_utf8_lossy(b));
    let ty = HostType::new("tag", "test/tag", ident, out);
    let h = ty.handle();
    let v = h.value(b"abc".to_vec());
    assert_eq!(v.host_type_name(), Some("tag"));
    assert_eq!(v.host_body(), Some(&b"abc"[..]));
    assert_eq!(h.name(), "tag");
    let w = Value::host("tag", b"abc".to_vec());
    assert_eq!(v, w, "the handle and Value::host build the same value");
    assert_eq!(format!("{v:?}"), format!("{w:?}"));
    let mk = h.clone();
    let env = Environment::builder()
        .register_type(ty)
        .and_then(|b| {
            b.register_function(
                HostFunction::new(
                    "mk",
                    vec![ScalarType::Text],
                    "tag",
                    move |_ctx: &mut jed::HostContext<'_>, a: &[Value]| -> jed::Result<Value> {
                        let Value::Text(s) = &a[0] else {
                            unreachable!("strict text arg")
                        };
                        Ok(mk.value(s.as_bytes().to_vec()))
                    },
                )
                .volatility(Volatility::Immutable),
            )
        })
        .unwrap_or_else(|e| panic!("register: {}", e.message()))
        .build();
    let mut db = db_ext(
        env,
        &[
            "CREATE TABLE t (id i32 PRIMARY KEY, v tag)",
            "INSERT INTO t VALUES (1, mk('x')), (2, 'y')",
        ],
    );
    // The returned value is bound to the registered type: it stores, compares and renders as one.
    let rows = rows_of(&mut db, "SELECT v FROM t WHERE v = mk('x')", &[]);
    assert_eq!(rows.len(), 1);
    assert_eq!(rows[0][0].render(), "<x>");
    // A value built from the handle binds as a parameter too.
    let rows = rows_of(
        &mut db,
        "SELECT id FROM t WHERE v = $1",
        &[h.value(b"y".to_vec())],
    );
    assert_eq!(rows, vec![vec![Value::Int(2)]]);
}

// ── Assignment cast from a host type into a built-in target ─────────────────────────────────────

/// A plain decimal literal (`[-]digits[.digits]`), else 22P02.
fn parse_decimal(s: &str) -> jed::Result<Decimal> {
    let (neg, digits) = match s.strip_prefix('-') {
        Some(rest) => (true, rest),
        None => (false, s),
    };
    let (int, frac) = digits.split_once('.').unwrap_or((digits, ""));
    if int.is_empty() || !int.bytes().chain(frac.bytes()).all(|c| c.is_ascii_digit()) {
        return Err(EngineError::new(
            SqlState::InvalidTextRepresentation,
            format!("invalid decimal {s:?}"),
        ));
    }
    Ok(Decimal::from_digits_scale(
        neg,
        &format!("{int}{frac}"),
        frac.len() as u32,
    ))
}

/// money2 (body = its text) with an assignment cast to numeric and an explicit cast to timestamp
/// (host_step0.rs's step environment).
fn money2_env() -> Environment {
    let ident = |s: &str| -> jed::Result<Vec<u8>> { Ok(s.as_bytes().to_vec()) };
    let out = |b: &[u8]| String::from_utf8_lossy(b).into_owned();
    let mut b = Environment::builder()
        .register_type(HostType::new("money2", "test/money2", ident, out))
        .unwrap_or_else(|e| panic!("register type: {}", e.message()));
    for f in [
        HostFunction::new(
            "m2_num",
            vec!["money2"],
            ScalarType::Decimal,
            |_ctx: &mut jed::HostContext<'_>, a: &[Value]| -> jed::Result<Value> {
                let body = String::from_utf8_lossy(a[0].host_body().expect("a money2 value"));
                parse_decimal(&body).map(Value::Decimal)
            },
        )
        .volatility(Volatility::Immutable),
        HostFunction::new(
            "m2_ts",
            vec!["money2"],
            "timestamp",
            |_ctx: &mut jed::HostContext<'_>, _: &[Value]| -> jed::Result<Value> {
                Ok(Value::Timestamp(1_500_000))
            },
        )
        .volatility(Volatility::Immutable),
    ] {
        b = b
            .register_function(f)
            .unwrap_or_else(|e| panic!("register function: {}", e.message()));
    }
    for (src, dst, func, ctx) in [
        ("money2", "numeric", "m2_num", CastContext::Assignment),
        ("money2", "timestamp", "m2_ts", CastContext::Explicit),
    ] {
        b = b
            .register_cast(HostCast::new(src, dst, func, ctx))
            .unwrap_or_else(|e| panic!("register cast: {}", e.message()));
    }
    b.build()
}

#[test]
fn host_assignment_cast_into_builtin_target() {
    // money2 → numeric is an assignment cast, so a money2 value stores into a numeric column, field
    // or domain — through the cast, then the target's type modifier.
    let mut db = db_ext(
        money2_env(),
        &[
            "CREATE TABLE m (id i32 PRIMARY KEY, v money2)",
            "INSERT INTO m VALUES (1, '1.234'), (2, '2.345'), (3, NULL)",
            "CREATE DOMAIN pos AS numeric(6,2) CHECK (VALUE > 0)",
            "CREATE TYPE pair AS (x numeric(6,2), y i32)",
            "CREATE TABLE n (id i32 PRIMARY KEY, d numeric(6,2), p pos, c pair, e numeric(6,2) DEFAULT CAST('7.777' AS money2))",
        ],
    );
    for stmt in [
        "INSERT INTO n (id, d) SELECT id, v FROM m",
        "INSERT INTO n (id, d, p, c) VALUES (10, CAST('12.345' AS money2), CAST('1.111' AS money2), ROW(CAST('3.339' AS money2), 1))",
        "UPDATE n SET p = (SELECT v FROM m WHERE m.id = n.id) WHERE id < 10",
        "UPDATE n SET c = ROW(CAST('9.999' AS money2), 2) WHERE id = 2",
        "INSERT INTO n (id, d) VALUES (10, 0) ON CONFLICT (id) DO UPDATE SET d = CAST('4.444' AS money2)",
        "MERGE INTO n USING m ON n.id = m.id + 2 WHEN MATCHED THEN UPDATE SET e = m.v WHEN NOT MATCHED THEN INSERT (id, d) VALUES (m.id + 20, m.v)",
        "UPDATE n SET e = DEFAULT WHERE id = 1",
    ] {
        run(&mut db, stmt);
    }
    let rendered: Vec<Vec<String>> = rows_of(
        &mut db,
        "SELECT id, d::text, p::text, c::text, e::text FROM n ORDER BY id",
        &[],
    )
    .iter()
    .map(|r| {
        r.iter()
            .map(|v| match v {
                Value::Null => "NULL".to_string(),
                v => v.render(),
            })
            .collect()
    })
    .collect();
    let want: Vec<Vec<&str>> = vec![
        vec!["1", "1.23", "1.23", "NULL", "7.78"],
        vec!["2", "2.35", "2.35", "(10.00,2)", "7.78"],
        vec!["3", "NULL", "NULL", "NULL", "1.23"],
        vec!["10", "4.44", "1.11", "(3.34,1)", "7.78"],
        vec!["22", "2.35", "NULL", "NULL", "7.78"],
        vec!["23", "NULL", "NULL", "NULL", "7.78"],
    ];
    assert_eq!(rendered, want);
    // The type modifier and the domain apply after the cast.
    want_err(
        &mut db,
        "INSERT INTO n (id, d) VALUES (30, CAST('12345.678' AS money2))",
        "22003",
    );
    want_err(
        &mut db,
        "INSERT INTO n (id, p) VALUES (30, CAST('-1' AS money2))",
        "23514",
    );
    // An explicit-only cast (money2 → timestamp) never applies on assignment.
    run(&mut db, "CREATE TABLE ts (id i32 PRIMARY KEY, t timestamp)");
    for stmt in [
        "INSERT INTO ts VALUES (1, CAST('1' AS money2))",
        "INSERT INTO ts SELECT id, v FROM m",
        "UPDATE ts SET t = CAST('1' AS money2)",
        "CREATE TABLE td (id i32 PRIMARY KEY, t timestamp DEFAULT CAST('1' AS money2))",
    ] {
        want_err(&mut db, stmt, "42804");
    }
    // A stored generation expression's host functions, the cast's included, declare a component
    // identity (builtin-registration.md §7 step 7a); m2_num does not (42P17).
    want_err(
        &mut db,
        "CREATE TABLE g (id i32 PRIMARY KEY, m money2, n numeric GENERATED ALWAYS AS (m) STORED)",
        "42P17",
    );
}
