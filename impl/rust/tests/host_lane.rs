//! Lane kernels (spec/design/extensibility.md §4.2.1 "Lane kernels", layout-classes.md §13.6) — the
//! host seams the corpus cannot see: which rows a lane kernel is called with, that its rows, cost and
//! errors equal a single-row kernel's at the in-hand and pulled sites, how a failure at row 0 (the
//! `?` form, a plain error in Go) and an out-of-range row are raised, the 22023 registration refusal,
//! and the round trip of every lane form, with the carrier values a lane holds. Mirrors
//! impl/go/host_lane_test.go.

use std::sync::{Arc, Mutex};

use jed::value::Value;
use jed::{
    EngineError, Environment, HostFunction, HostIntClass, HostLaneKernel, HostType, Lane,
    LaneError, LaneOut, MemoryOptions, Outcome, ScalarType, Session, SessionOptions, SqlState,
    Volatility,
};

/// Records the row count of every kernel call.
type Calls = Arc<Mutex<Vec<usize>>>;

fn new_calls() -> Calls {
    Arc::new(Mutex::new(Vec::new()))
}

/// The largest batch a kernel was called with.
fn largest(c: &Calls) -> usize {
    c.lock().unwrap().iter().copied().max().unwrap_or(0)
}

fn refuses(x: i64) -> EngineError {
    EngineError::new(
        SqlState::InvalidParameterValue,
        format!("host_twice refuses {x}"),
    )
}

/// `host_twice(i64) -> i64` as a LANE kernel: doubles each row; fails at the row whose value is
/// `fail_at` with a `LaneError` naming it.
fn twice_lane(calls: Calls, fail_at: Option<i64>) -> HostFunction {
    HostFunction::lanes(
        "host_twice",
        vec![ScalarType::Int64],
        ScalarType::Int64,
        Box::new(
            move |_ctx: &mut jed::HostContext<'_>, args: &[Lane<'_>], out: &mut LaneOut<'_>| {
                let (a, out) = (args[0].as_i64(), out.as_i64());
                calls.lock().unwrap().push(a.len());
                for (i, &v) in a.iter().enumerate() {
                    if Some(v) == fail_at {
                        return Err(LaneError::new(i, refuses(v)));
                    }
                    out[i] = v * 2;
                }
                Ok(())
            },
        ),
    )
    .volatility(Volatility::Immutable)
    .cost(5)
}

/// The same function as a SINGLE-ROW kernel — the batch-of-one reference.
fn twice_row(fail_at: Option<i64>) -> HostFunction {
    HostFunction::new(
        "host_twice",
        vec![ScalarType::Int64],
        ScalarType::Int64,
        move |_ctx: &mut jed::HostContext<'_>, args: &[Value]| -> jed::Result<Value> {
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
    let env = Environment::builder()
        .register_function(f)
        .unwrap_or_else(|e| panic!("register: {}", e.message()))
        .build();
    db_ext(
        env,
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

fn one_val(db: &mut Session, sql: &str) -> Value {
    let rows = rows_of(db, sql);
    assert!(
        rows.len() == 1 && rows[0].len() == 1,
        "{sql:?}: expected exactly one scalar row"
    );
    rows.into_iter().next().unwrap().into_iter().next().unwrap()
}

/// Short for the head of a long rendering in a failure message.
fn head(s: &str) -> &str {
    &s[..s.len().min(300)]
}

// The path counters cannot tell if a typed fold called the lane once
// per row. Only the positive half of the 64 hits reaches the callback.
#[test]
fn computed_lane_inputs() {
    let calls = new_calls();
    let environment = Environment::builder()
        .register_function(twice_lane(calls.clone(), None))
        .unwrap()
        .build();
    let mut s = jed::Database::create_memory(MemoryOptions {
        environment,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions {
        max_cost: crate::Limit::At(1_000_000),
        lifetime_max_cost: crate::Limit::At(2_000_000),
        ..Default::default()
    })
    .unwrap();
    s.execute(
        "CREATE TABLE t(id i32 PRIMARY KEY,k i32 NOT NULL,a i64 NOT NULL)",
        &[],
    )
    .unwrap();
    s.execute(
        "INSERT INTO t SELECT g,g%256,(g-2048)::i64 FROM generate_series(1,4096) g",
        &[],
    )
    .unwrap();
    let fold = "SELECT k%2,sum(host_twice(a*2+k)) FILTER (WHERE a>0),count(*) FROM";
    let check = |s: &mut Session, sql: &str| {
        calls.lock().unwrap().clear();
        assert_eq!(rows_of(s, sql).len(), 2);
        assert_eq!(calls.lock().unwrap().iter().sum::<usize>(), 32, "{sql}");
        assert!(largest(&calls) > 1, "{sql}");
    };
    let direct = format!("{fold} t WHERE k>=252 GROUP BY k%2");
    check(&mut s, &direct);
    check(
        &mut s,
        &format!("WITH p AS MATERIALIZED (SELECT a,k FROM t WHERE k>=252) {fold} p GROUP BY k%2"),
    );
    for ddl in ["CREATE INDEX by_k ON t(k)", "CREATE INDEX by_ka ON t(k,a)"] {
        s.execute(ddl, &[]).unwrap();
        s.execute("ANALYZE t", &[]).unwrap();
        check(&mut s, &direct);
    }
}

/// Duplicate matches must reach the strict callback independently.
/// A rejected ON candidate, missing inner, NULL argument or rejected
/// FILTER position must not enter its input window.
#[test]
fn joined_lane_inputs() {
    let calls = new_calls();
    let environment = Environment::builder()
        .register_function(twice_lane(calls.clone(), None))
        .unwrap()
        .build();
    let mut s = jed::Database::create_memory(MemoryOptions {
        environment,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions {
        max_cost: crate::Limit::At(1_000_000),
        lifetime_max_cost: crate::Limit::At(2_000_000),
        capture_paths: true,
        ..Default::default()
    })
    .unwrap();
    for sql in [
        "CREATE TABLE a(id i32 PRIMARY KEY, k i32, v i64, t text)",
        "CREATE TABLE d(id i32 PRIMARY KEY, k i32, w i64, m bytea)",
        "INSERT INTO a SELECT g, nullif(g%8,0), CASE WHEN g%7<>0 THEN (250-g)::i64 END,
            CASE WHEN g%7=0 THEN '' WHEN g%3=0 THEN 'é' END FROM generate_series(1,512) g",
        "INSERT INTO d SELECT g, (g-1)%5+1, CASE WHEN g%3<>0 THEN g::i64 END,
            CASE WHEN g%2=0 THEN '\\x00ff'::bytea ELSE '\\x'::bytea END FROM generate_series(1,10) g",
        "ANALYZE a",
        "ANALYZE d",
    ] {
        s.execute(sql, &[]).unwrap();
    }
    // Plain reductions also consume validity, even without a computed
    // operand to route them through the common consumer.
    {
        let mut cursor = s
            .query(
                "SELECT count(a.t), count(d.m) FROM a LEFT JOIN d ON d.k=a.k",
                &[],
            )
            .unwrap();
        let rows = cursor.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
        let text = (1..=512)
            .filter(|i| i % 7 == 0 || i % 3 == 0)
            .map(|i| if (1..=5).contains(&(i % 8)) { 2 } else { 1 })
            .sum();
        assert_eq!(rows, [vec![Value::Int(text), Value::Int(640)]]);
        for path in ["join/typed", "aggregate/typed"] {
            assert!(
                cursor
                    .stats()
                    .paths
                    .iter()
                    .any(|p| p.path == path && p.materialized_rows == Some(0)),
                "{path}: {:?}",
                cursor.stats().paths
            );
        }
    }
    let expected = (1..250)
        .filter(|i| i % 7 != 0)
        .map(|i| {
            (1..=10)
                .filter(|j| j % 3 != 0 && (j - 1) % 5 + 1 == i % 8 && *j != i)
                .count()
        })
        .sum::<usize>();
    let source = "a LEFT JOIN d ON d.k=a.k AND a.id<>d.id";
    let alias = format!("SELECT d.w AS z, a.id AS b, a.v AS x FROM {source}");
    let fold = "SELECT b%4, sum(host_twice(x+z)) FILTER (WHERE x>0), count(z) FILTER (WHERE b<200), count(*) FROM";
    let direct = format!(
        "SELECT a.id%4, sum(host_twice(a.v+d.w)) FILTER (WHERE a.v>0), count(d.w) FILTER (WHERE a.id<200), count(*) FROM {source} GROUP BY a.id%4"
    );
    let mut reference = None;
    for sql in [
        direct,
        format!("{fold} ({alias}) p GROUP BY b%4"),
        format!("WITH p AS NOT MATERIALIZED ({alias}) {fold} p GROUP BY b%4"),
        format!("WITH p AS MATERIALIZED ({alias}) {fold} p GROUP BY b%4"),
    ] {
        calls.lock().unwrap().clear();
        let rows = rows_of(&mut s, &sql);
        assert_eq!(rows.len(), 4);
        assert_eq!(
            &rows,
            reference.get_or_insert_with(|| rows.clone()),
            "{sql}"
        );
        assert_eq!(
            calls.lock().unwrap().iter().sum::<usize>(),
            expected,
            "{sql}"
        );
        assert!(largest(&calls) > 1, "{sql}");
    }

    // The third relation extends matches of the second. Reject a
    // candidate on the second edge as well, and check that no prefix
    // reaches the strict callback before it is complete.
    let source = format!("{source} LEFT JOIN d e ON e.k=d.k AND e.id<>d.id");
    let expected = (1..250)
        .filter(|i| i % 7 != 0)
        .map(|i| {
            (1..=10)
                .filter(|j| j % 3 != 0 && (j - 1) % 5 + 1 == i % 8 && *j != i)
                .filter(|j| (if *j <= 5 { j + 5 } else { j - 5 }) % 3 != 0)
                .count()
        })
        .sum::<usize>();
    let sql = format!(
        "WITH p AS MATERIALIZED (SELECT e.w AS r, d.w AS z, a.v AS x FROM {source})
         SELECT sum(host_twice(x+z+r)) FILTER (WHERE x>0), count(*) FROM p"
    );
    calls.lock().unwrap().clear();
    assert_eq!(rows_of(&mut s, &sql).len(), 1);
    assert_eq!(calls.lock().unwrap().iter().sum::<usize>(), expected);
    assert!(largest(&calls) > 1);

    // A variable-width grouping key, including an alias of the same
    // source, must keep the same selected calls in bounded batches.
    let alias =
        format!("SELECT e.m AS k, a.t AS t, d.w AS z, a.v AS x, e.w AS r, e.m AS v FROM {source}");
    let fold = "SELECT t, k, count(v), sum(host_twice(x+z+r)) FILTER (WHERE x>0) FROM";
    let mut reference = None;
    for sql in [
        format!(
            "SELECT a.t, e.m, count(e.m), sum(host_twice(a.v+d.w+e.w)) FILTER (WHERE a.v>0) FROM {source} GROUP BY a.t,e.m"
        ),
        format!("{fold} ({alias}) p GROUP BY t,k"),
        format!("WITH p AS MATERIALIZED ({alias}) {fold} p GROUP BY t,k"),
    ] {
        calls.lock().unwrap().clear();
        let rows = rows_of(&mut s, &sql);
        assert_eq!(
            &rows,
            reference.get_or_insert_with(|| rows.clone()),
            "{sql}"
        );
        assert_eq!(
            calls.lock().unwrap().iter().sum::<usize>(),
            expected,
            "{sql}"
        );
        assert!(largest(&calls) > 1, "{sql}");
    }
    // A body used only by a join must survive projection pruning. The
    // second join consumes empty or zero-containing keys and NULLs from
    // the first LEFT JOIN. Only its final matches enter the callback.
    let expected = (1..250)
        .filter(|i| i % 7 != 0)
        .flat_map(|i| (1..=10).filter(move |j| j % 3 != 0 && (j - 1) % 5 + 1 == i % 8 && *j != i))
        .map(|j| {
            (1..=10)
                .filter(|k| k % 3 != 0 && k % 2 == j % 2 && *k != j)
                .count()
        })
        .sum::<usize>();
    calls.lock().unwrap().clear();
    let sql = "SELECT sum(host_twice(a.v+d.w+e.w)) FILTER (WHERE a.v>0)
               FROM a LEFT JOIN d ON d.k=a.k AND a.id<>d.id
               LEFT JOIN d e ON e.m=d.m AND e.id<>d.id";
    let mut cursor = s.query(sql, &[]).unwrap();
    assert_eq!(
        cursor
            .by_ref()
            .collect::<jed::Result<Vec<_>>>()
            .unwrap()
            .len(),
        1
    );
    assert_eq!(calls.lock().unwrap().iter().sum::<usize>(), expected);
    assert!(largest(&calls) > 1);
    assert!(
        cursor
            .stats()
            .paths
            .iter()
            .any(|p| p.path == "join/typed" && p.materialized_rows == Some(0))
    );
}

/// Statements with `host_twice` at the in-hand sites (the buffered projection, aggregate operands,
/// the WHERE over rows in hand, the mutation sites) and the pulled ones (the streaming key scan's
/// projection and WHERE, the streaming sort), each with a follow-up reading the table.
pub(crate) const LANE_SITE_QUERIES: &[(&str, &str, &str)] = &[
    (
        "buffered projection",
        "SELECT id, host_twice(a), host_twice(id) FROM t WHERE id > 7",
        "",
    ),
    (
        "sorted projection",
        "SELECT a, host_twice(a) FROM t ORDER BY a LIMIT 9 OFFSET 3",
        "",
    ),
    (
        "key scan",
        "SELECT id, host_twice(a) FROM t ORDER BY id",
        "",
    ),
    (
        "key scan where",
        "SELECT id, host_twice(a) + 1 FROM t WHERE host_twice(a) > 100 ORDER BY id DESC",
        "",
    ),
    (
        "key scan limit",
        "SELECT host_twice(a) FROM t ORDER BY id LIMIT 7 OFFSET 90",
        "",
    ),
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
fn host_lane_matches_row_kernel_at_every_site() {
    for &(name, sql, after) in LANE_SITE_QUERIES {
        for materialized in [false, true] {
            if materialized && !sql.starts_with("SELECT") {
                continue;
            }
            let calls = new_calls();
            let mut lane = batch_db(twice_lane(calls.clone(), None), 200);
            let mut single = batch_db(twice_row(None), 200);
            let sql = if materialized {
                format!("WITH c AS ({sql}) SELECT * FROM c")
            } else {
                sql.to_string()
            };
            let l = site_run(&mut lane, &sql, after);
            let r = site_run(&mut single, &sql, after);
            assert!(
                !l.starts_with("error") && l == r,
                "{name}: {sql}:\nlane   {}\nsingle {}",
                head(&l),
                head(&r)
            );
            assert!(
                largest(&calls) >= 2,
                "{name}: {sql}: largest lane call {}, want a prefetched batch",
                largest(&calls)
            );
        }
    }
}

#[test]
fn host_lane_error_raises_at_its_row() {
    // The kernel fails at a = 57 with a LaneError: the rows before it stand, and an earlier per-row
    // error (division by zero at id = 40) still wins, as with the single-row kernel.
    for sql in [
        "SELECT host_twice(a) FROM t",
        "SELECT 1 / (id - 40), host_twice(a) FROM t",
        "SELECT host_twice(a), 1 / (id - 40) FROM t",
        "SELECT host_twice(a), 1 / (id - 60) FROM t",
        "SELECT host_twice(a) FROM t ORDER BY id",
        "SELECT id FROM t WHERE host_twice(a) > 0 ORDER BY id",
        "SELECT host_twice(a), 1 / (id - 40) FROM t ORDER BY id",
        "SELECT host_twice(a), 1 / (id - 60) FROM t ORDER BY id",
        "UPDATE t SET a = host_twice(a) + 1 / (id - 60)",
        "SELECT sum(host_twice(a)) FROM t",
    ] {
        let mut lane = batch_db(twice_lane(new_calls(), Some(57)), 200);
        let mut single = batch_db(twice_row(Some(57)), 200);
        const AFTER: &str = "SELECT * FROM t ORDER BY id";
        let l = site_run(&mut lane, sql, AFTER);
        let r = site_run(&mut single, sql, AFTER);
        assert!(
            l.starts_with("error") && l == r,
            "{sql}:\nlane   {}\nsingle {}",
            head(&l),
            head(&r)
        );
    }
    // A failure past the rows the statement reaches is dropped, and a later chunk starts after it.
    let mut lane = batch_db(twice_lane(new_calls(), Some(57)), 300);
    let mut single = batch_db(twice_row(Some(57)), 300);
    let sql = "SELECT id, host_twice(a) FROM t WHERE id <> 57";
    let (l, r) = (batch_run(&mut lane, sql), batch_run(&mut single, sql));
    assert!(
        !l.starts_with("error") && l == r,
        "{sql}:\nlane   {}\nsingle {}",
        head(&l),
        head(&r)
    );
}

#[test]
fn host_lane_row_zero_error_raises_at_the_batchs_first_row() {
    // An error converted with `?` (Go's plain error) fails at row 0 of the batch: it is raised at
    // the batch's first row, so here (the batch spans rows 1…) it beats the division by zero at
    // id = 40 that a LaneError at a = 57 would lose to.
    let plain = || {
        HostFunction::lanes(
            "host_twice",
            vec![ScalarType::Int64],
            ScalarType::Int64,
            Box::new(
                |_ctx: &mut jed::HostContext<'_>, args: &[Lane<'_>], out: &mut LaneOut<'_>| {
                    let out = out.as_i64();
                    for (i, &v) in args[0].as_i64().iter().enumerate() {
                        if v == 57 {
                            Err(EngineError::new(
                                SqlState::InvalidParameterValue,
                                "plain refusal",
                            ))?;
                        }
                        out[i] = v * 2;
                    }
                    Ok(())
                },
            ),
        )
        .volatility(Volatility::Immutable)
    };
    for sql in [
        "SELECT host_twice(a), 1 / (id - 40) FROM t",
        "SELECT host_twice(a), 1 / (id - 40) FROM t ORDER BY id",
    ] {
        let mut db = batch_db(plain(), 200);
        assert_eq!(
            batch_run(&mut db, sql),
            "error 22023 plain refusal",
            "{sql}: want the row-0 error"
        );
        let mut named = batch_db(twice_lane(new_calls(), Some(57)), 200);
        let got = batch_run(&mut named, sql);
        assert!(
            got.starts_with("error 22012"),
            "{sql}: LaneError form {got}, want the division by zero"
        );
    }
    // A lone call (no prefetch) raises the error as it is.
    let mut db = batch_db(plain(), 5);
    assert_eq!(err_of(&mut db, "SELECT host_twice(57)").code(), "22023");
}

#[test]
fn host_lane_out_of_range_row_is_22000() {
    // A row outside [0, n) (in Rust, only past the end: the row is unsigned) breaks the shape: 22000
    // at the batch's first row. A shortened output lane cannot happen here: the kernel is handed
    // borrowed slices of length n.
    let bad = HostFunction::lanes(
        "host_bad",
        vec![ScalarType::Int64],
        ScalarType::Int64,
        Box::new(
            |_ctx: &mut jed::HostContext<'_>, args: &[Lane<'_>], _out: &mut LaneOut<'_>| {
                Err(LaneError::new(
                    args[0].len(),
                    EngineError::new(SqlState::InvalidParameterValue, "never raised"),
                ))
            },
        ),
    )
    .volatility(Volatility::Immutable);
    let mut db = batch_db(bad, 20);
    for sql in [
        "SELECT host_bad(a) FROM t",
        "SELECT host_bad(a) FROM t ORDER BY id",
        "SELECT host_bad(3)",
    ] {
        let e = err_of(&mut db, sql);
        assert_eq!(e.code(), "22000", "{sql}: {}", e.message());
        let rest = e
            .message()
            .strip_prefix("host function host_bad reported a failure at row ")
            .unwrap_or_else(|| panic!("{sql}: {}", e.message()));
        let (row, n) = rest
            .strip_suffix(" rows")
            .and_then(|r| r.split_once(" of a batch of "))
            .unwrap_or_else(|| panic!("{sql}: {}", e.message()));
        assert_eq!(row, n, "{sql}: {}", e.message());
    }
}

#[test]
fn host_lane_registration_refuses_types_without_a_lane() {
    let noop = || -> HostLaneKernel {
        Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Lane<'_>], _: &mut LaneOut<'_>| Ok(()))
    };
    for (args, result, bad) in [
        (vec!["interval"], "i64", "interval"),
        (vec!["i64", "numeric"], "i64", "decimal"),
        (vec!["i64"], "jsonb", "jsonb"),
        (vec!["text"], "interval", "interval"),
    ] {
        let err = Environment::builder()
            .register_function(HostFunction::lanes("f", args.clone(), result, noop()))
            .err()
            .unwrap_or_else(|| panic!("{args:?} -> {result}: registered"));
        assert_eq!(
            err.code(),
            "22023",
            "{args:?} -> {result}: {}",
            err.message()
        );
        assert_eq!(
            err.message(),
            format!("host function f: a lane kernel cannot take type {bad}")
        );
    }
    // An unknown type name is still 42704, before the lane check.
    let Err(err) = Environment::builder().register_function(HostFunction::lanes(
        "f",
        vec!["nope"],
        "i64",
        noop(),
    )) else {
        panic!("an unknown type registered");
    };
    assert_eq!(err.code(), "42704", "{}", err.message());
}

fn hex_in(text: &str) -> jed::Result<Vec<u8>> {
    if !text.len().is_multiple_of(2) {
        return Err(EngineError::new(
            SqlState::InvalidTextRepresentation,
            "odd hex",
        ));
    }
    (0..text.len())
        .step_by(2)
        .map(|i| {
            u8::from_str_radix(&text[i..i + 2], 16)
                .map_err(|_| EngineError::new(SqlState::InvalidTextRepresentation, "bad hex"))
        })
        .collect()
}

fn hex_out(body: &[u8]) -> String {
    body.iter().map(|b| format!("{b:02x}")).collect()
}

#[test]
fn materialized_bodies_keep_their_type_across_independent_readers() {
    let calls = new_calls();
    let environment = Environment::builder()
        .register_type(HostType::new("opaque", "test/opaque", hex_in, hex_out).not_comparable())
        .unwrap()
        .register_function(twice_lane(calls.clone(), None))
        .unwrap()
        .build();
    let mut db = jed::Database::create_memory(MemoryOptions {
        environment,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions {
        max_cost: crate::Limit::At(1_000_000),
        lifetime_max_cost: crate::Limit::At(2_000_000),
        max_query_memory_bytes: crate::Limit::At(1 << 20),
        capture_paths: true,
        ..Default::default()
    })
    .unwrap();
    db.execute(
        "CREATE TABLE t (id i64 PRIMARY KEY, b opaque, s text, d numeric(38,2))",
        &[],
    )
    .unwrap();
    db.execute(
        "INSERT INTO t SELECT g,
           CASE WHEN g%3=0 THEN NULL WHEN g%3=1 THEN ''::opaque ELSE '00ff'::opaque END,
           CASE WHEN g%3=0 THEN NULL WHEN g%3=1 THEN '' ELSE '漢é' END,
           CASE WHEN g%3=0 THEN NULL WHEN g%3=1 THEN 0.00 ELSE 999999999999999999999999999999999999.99 END
         FROM generate_series(1,600) g",
        &[],
    ).unwrap();
    // The first reader ignores both aliases. The second needs validity
    // only. A final row reader must still see the intact binary bodies.
    let mut cursor = db
        .query(
            "WITH p AS MATERIALIZED (SELECT id,b AS a,b AS b,s,s AS u,d,d AS z FROM t)
         SELECT id,a,b,(SELECT sum(host_twice(id))::i64 FROM p WHERE id>300),
                (SELECT count(a) FROM p WHERE id>150),s,u,d::text,z::text
         FROM p ORDER BY id",
            &[],
        )
        .unwrap();
    let rows = cursor.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
    assert_eq!(rows.len(), 600);
    assert_eq!(calls.lock().unwrap().iter().sum::<usize>(), 300);
    assert!(largest(&calls) > 1);
    for p in ["project/typed", "aggregate/typed"] {
        assert!(cursor.stats().paths.iter().any(|s| s.path == p), "{p}");
    }
    for (i, row) in rows.iter().enumerate() {
        assert_eq!(row[0], Value::Int(i as i64 + 1));
        for v in &row[1..3] {
            if i % 3 == 2 {
                assert_eq!(*v, Value::Null);
            } else {
                assert_eq!(v.host_type_name(), Some("opaque"));
                let body: &[u8] = if i % 3 == 0 { &[] } else { &[0, 255] };
                assert_eq!(v.host_body(), Some(body));
            }
        }
        assert_eq!(row[3], Value::Int(270_300));
        assert_eq!(row[4], Value::Int(300));
        assert_eq!(row[5], row[6]);
        assert_eq!(row[7], row[8]);
        let expected = match i % 3 {
            0 => [Value::Text(String::new()), Value::Text("0.00".into())],
            1 => [
                Value::Text("漢é".into()),
                Value::Text(format!("{}.99", "9".repeat(36))),
            ],
            _ => [Value::Null, Value::Null],
        };
        assert_eq!(row[5], expected[0]);
        assert_eq!(row[7], expected[1]);
    }
    drop(cursor);
    // Each coefficient fits i128. Their sum does not. Expanding the
    // live numerator must not replay a single callback.
    calls.lock().unwrap().clear();
    let mut cursor = db
        .query(
            "WITH p AS MATERIALIZED (SELECT d,b,s,id FROM t)
         SELECT sum(host_twice(id))::i64,sum(z)::text,count(d),count(a),count(u)
         FROM (SELECT s AS u,b AS a,id,d,d AS z FROM p WHERE id>300) q",
            &[],
        )
        .unwrap();
    let rows = cursor.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
    assert_eq!(rows.len(), 1);
    assert_eq!(rows[0][0], Value::Int(270_300));
    assert_eq!(rows[0][1], Value::Text(format!("{}.00", "9".repeat(38))));
    assert_eq!(
        rows[0][2..],
        [Value::Int(200), Value::Int(200), Value::Int(200)]
    );
    assert!(
        cursor
            .stats()
            .paths
            .iter()
            .any(|p| p.path == "aggregate/typed")
    );
    assert_eq!(calls.lock().unwrap().iter().sum::<usize>(), 300);
    assert!(largest(&calls) > 1);
}

/// Host types of every class a host may claim, for the round trip.
fn lane_types() -> Vec<HostType> {
    vec![
        HostType::new_int(
            "lint",
            "test/lint",
            HostIntClass::Int32,
            |text: &str| {
                text.parse::<i64>()
                    .map_err(|_| EngineError::new(SqlState::InvalidTextRepresentation, "bad lint"))
            },
            |v: i64| v.to_string(),
        ),
        HostType::new_bytes("lfix", "test/lfix", 4, hex_in, hex_out),
        HostType::new(
            "lvar",
            "test/lvar",
            |text: &str| Ok(text.as_bytes().to_vec()),
            |body: &[u8]| String::from_utf8_lossy(body).into_owned(),
        ),
    ]
}

/// Copies its one argument lane to the output (a varbytes row's bytes copied into the output).
fn copy_lane(calls: Calls) -> HostLaneKernel {
    Box::new(
        move |_ctx: &mut jed::HostContext<'_>, args: &[Lane<'_>], out: &mut LaneOut<'_>| {
            let n = args[0].len();
            match (args[0], out) {
                (Lane::Bool(a), LaneOut::Bool(o)) => o.copy_from_slice(a),
                (Lane::I16(a), LaneOut::I16(o)) => o.copy_from_slice(a),
                (Lane::I32(a), LaneOut::I32(o)) => o.copy_from_slice(a),
                (Lane::I64(a), LaneOut::I64(o)) => o.copy_from_slice(a),
                (Lane::F32(a), LaneOut::F32(o)) => o.copy_from_slice(a),
                (Lane::F64(a), LaneOut::F64(o)) => o.copy_from_slice(a),
                (
                    Lane::Fixed { bytes, stride },
                    LaneOut::Fixed {
                        bytes: o,
                        stride: s,
                    },
                ) => {
                    if stride != *s {
                        return Err(EngineError::new(
                            SqlState::DataException,
                            format!("stride {stride} in, {s} out"),
                        )
                        .into());
                    }
                    o.copy_from_slice(bytes);
                }
                (lane @ Lane::Var { .. }, LaneOut::Var(o)) => {
                    for (i, row) in o.iter_mut().enumerate() {
                        row.extend_from_slice(lane.row(i));
                    }
                }
                _ => {
                    return Err(EngineError::new(SqlState::DataException, "lane mismatch").into());
                }
            }
            calls.lock().unwrap().push(n);
            Ok(())
        },
    )
}

/// The kind of a value (its variant), for comparing a round trip.
fn kind(v: &Value) -> std::mem::Discriminant<Value> {
    std::mem::discriminant(v)
}

#[test]
fn host_lane_every_form_round_trips() {
    let cols: &[(&str, &str, &str, &str, &str)] = &[
        ("c_bool", "bool", "true", "false", "true"),
        ("c_i16", "i16", "-32768", "7", "32767"),
        ("c_i32", "i32", "-2147483648", "0", "2147483647"),
        (
            "c_i64",
            "i64",
            "-9223372036854775808",
            "42",
            "9223372036854775807",
        ),
        ("c_f32", "f32", "'-1.5'", "'NaN'", "'Infinity'"),
        ("c_f64", "f64", "'-0'", "0.1", "'-Infinity'"),
        (
            "c_date",
            "date",
            "'1970-01-02'",
            "'2026-12-07'",
            "'infinity'",
        ),
        (
            "c_ts",
            "timestamp",
            "'1970-01-01 00:00:01'",
            "'1999-12-31 23:59:59.999999'",
            "'-infinity'",
        ),
        (
            "c_tstz",
            "timestamptz",
            "'2000-01-01 00:00:00+00'",
            "'1960-06-30 12:00:00+00'",
            "'infinity'",
        ),
        (
            "c_time",
            "time",
            "'00:00:00'",
            "'12:34:56.789'",
            "'24:00:00'",
        ),
        (
            "c_uuid",
            "uuid",
            "'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'",
            "'00000000-0000-0000-0000-000000000000'",
            "'ffffffff-ffff-ffff-ffff-ffffffffffff'",
        ),
        ("c_text", "text", "''", "'héllo'", "'a longer text value'"),
        ("c_bpchar", "bpchar", "'ab  '", "'x'", "''"),
        ("c_bytea", "bytea", "'\\x'", "'\\x00ff'", "'\\xdeadbeef'"),
        ("c_lint", "lint", "'-5'", "'0'", "'2147483647'"),
        ("c_lfix", "lfix", "'00000000'", "'deadbeef'", "'ffffffff'"),
        ("c_lvar", "lvar", "''", "'any text'", "'é'"),
    ];
    let calls = new_calls();
    let mut b = Environment::builder();
    for ty in lane_types() {
        b = b.register_type(ty).expect("register type");
    }
    let mut defs = vec!["id i32 PRIMARY KEY".to_string(), "v i32".to_string()];
    for &(name, typ, ..) in cols {
        let f = HostFunction::lanes("lane_id", vec![typ], typ, copy_lane(calls.clone()))
            .volatility(Volatility::Immutable);
        b = b
            .register_function(f)
            .unwrap_or_else(|e| panic!("register lane_id({typ}): {}", e.message()));
        defs.push(format!("{name} {typ}"));
    }
    // A json or jsonpath argument resolves to no host function yet, so their lanes are checked as
    // results, from a text lane.
    for typ in ["json", "jsonpath"] {
        let f = HostFunction::lanes(
            format!("lane_{typ}"),
            vec!["text"],
            typ,
            copy_lane(calls.clone()),
        );
        b = b.register_function(f).expect("register");
    }
    let mut stmts = vec![format!("CREATE TABLE r ({})", defs.join(", "))];
    for id in 0..5usize {
        let mut vals = vec![(id + 1).to_string(), (100 - id).to_string()];
        for &(_, _, a, bb, c) in cols {
            vals.push(
                match id {
                    0 | 4 => a,
                    1 => bb,
                    2 => c,
                    _ => "NULL",
                }
                .to_string(),
            );
        }
        stmts.push(format!("INSERT INTO r VALUES ({})", vals.join(", ")));
    }
    let stmt_refs: Vec<&str> = stmts.iter().map(String::as_str).collect();
    let mut db = db_ext(b.build(), &stmt_refs);
    for &(name, typ, ..) in cols {
        for order in ["id", "v"] {
            let sql = format!("SELECT {name}, lane_id({name}) FROM r ORDER BY {order}");
            let rows = rows_of(&mut db, &sql);
            assert_eq!(rows.len(), 5, "{sql}");
            for row in &rows {
                assert!(
                    kind(&row[0]) == kind(&row[1])
                        && row[0].render() == row[1].render()
                        && row[0].host_type_name() == row[1].host_type_name(),
                    "{sql}: {:?} came back as {:?}",
                    row[0],
                    row[1]
                );
            }
        }
        // The same through a lone call.
        let v = one_val(
            &mut db,
            &format!("SELECT lane_id({name}) FROM r WHERE id = 2"),
        );
        let w = one_val(&mut db, &format!("SELECT {name} FROM r WHERE id = 2"));
        assert_eq!(v.render(), w.render(), "{typ}: lone call");
    }
    for (sql, want) in [
        (
            r#"SELECT lane_json('{"b": 1,  "a": [2]}')"#,
            r#"{"b": 1,  "a": [2]}"#,
        ),
        // A jsonpath result is read through jsonpath_in: its canonical text (extensibility.md §4.2).
        ("SELECT lane_jsonpath('$.a[*]')", r#"$."a"[*]"#),
    ] {
        assert_eq!(one_val(&mut db, sql).render(), want, "{sql}");
    }
    assert!(largest(&calls) >= 2, "want prefetched batches");
}

#[test]
fn host_lane_carries_the_class_value() {
    // A lane holds each value as its class carries it (§4.2.1 "Lane forms"): a date its days since
    // 1970-01-01, a timestamp and a time their microseconds, an integer host type its value, a uuid
    // its 16 bytes, text its UTF-8, a host type its body.
    fn to_i64(read: fn(&Lane<'_>, usize) -> i64) -> HostLaneKernel {
        Box::new(
            move |_ctx: &mut jed::HostContext<'_>, args: &[Lane<'_>], out: &mut LaneOut<'_>| {
                for (i, o) in out.as_i64().iter_mut().enumerate() {
                    *o = read(&args[0], i);
                }
                Ok(())
            },
        )
    }
    fn to_bytea() -> HostLaneKernel {
        Box::new(
            |_ctx: &mut jed::HostContext<'_>, args: &[Lane<'_>], out: &mut LaneOut<'_>| {
                for (i, o) in out.as_var().iter_mut().enumerate() {
                    o.extend_from_slice(args[0].row(i));
                }
                Ok(())
            },
        )
    }
    let i32_of: fn(&Lane<'_>, usize) -> i64 = |l, i| i64::from(l.as_i32()[i]);
    let i64_of: fn(&Lane<'_>, usize) -> i64 = |l, i| l.as_i64()[i];
    let bool_of: fn(&Lane<'_>, usize) -> i64 = |l, i| i64::from(l.as_bool()[i]);
    let mut b = Environment::builder();
    for ty in lane_types() {
        b = b.register_type(ty).expect("register type");
    }
    for f in [
        HostFunction::lanes("carrier", vec!["date"], "i64", to_i64(i32_of)),
        HostFunction::lanes("carrier", vec!["timestamp"], "i64", to_i64(i64_of)),
        HostFunction::lanes("carrier", vec!["timestamptz"], "i64", to_i64(i64_of)),
        HostFunction::lanes("carrier", vec!["time"], "i64", to_i64(i64_of)),
        HostFunction::lanes("carrier", vec!["lint"], "i64", to_i64(i32_of)),
        HostFunction::lanes("carrier", vec!["bool"], "i64", to_i64(bool_of)),
        HostFunction::lanes("carrier", vec!["uuid"], "bytea", to_bytea()),
        HostFunction::lanes("carrier", vec!["text"], "bytea", to_bytea()),
        HostFunction::lanes("carrier", vec!["lvar"], "bytea", to_bytea()),
        HostFunction::lanes("carrier", vec!["lfix"], "bytea", to_bytea()),
    ] {
        b = b.register_function(f).expect("register");
    }
    let mut db = db_ext(b.build(), &[]);
    for (sql, want) in [
        ("SELECT carrier('1970-01-11'::date)", "10"),
        ("SELECT carrier('1969-12-31'::date)", "-1"),
        (
            "SELECT carrier('1970-01-01 00:00:01.5'::timestamp)",
            "1500000",
        ),
        (
            "SELECT carrier('1970-01-01 00:00:02+00'::timestamptz)",
            "2000000",
        ),
        ("SELECT carrier('00:01:00'::time)", "60000000"),
        ("SELECT carrier('-7'::lint)", "-7"),
        ("SELECT carrier(true)", "1"),
        (
            "SELECT carrier('a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'::uuid)",
            "\\xa0eebc999c0b4ef8bb6d6bb9bd380a11",
        ),
        ("SELECT carrier('hé'::text)", "\\x68c3a9"),
        ("SELECT carrier('xy'::lvar)", "\\x7879"),
        ("SELECT carrier('01020304'::lfix)", "\\x01020304"),
    ] {
        assert_eq!(one_val(&mut db, sql).render(), want, "{sql}");
    }
}

#[test]
fn host_lane_text_result_must_be_utf8() {
    // A text-like result row is validated as convert_from(…, 'UTF8') validates its input
    // (extensibility.md §4.2.1 "The output"): an invalid sequence or a NUL byte fails THAT row with
    // 22021, naming the sequence's bytes; the rows before it stand, and an earlier row's error from
    // another expression still wins.
    let bad = |name: &str, result: &str| {
        HostFunction::lanes(
            name,
            vec![ScalarType::Int64],
            result,
            Box::new(
                |_ctx: &mut jed::HostContext<'_>, args: &[Lane<'_>], out: &mut LaneOut<'_>| {
                    for (o, &v) in out.as_var().iter_mut().zip(args[0].as_i64()) {
                        match v {
                            5 => o.extend_from_slice(&[b'"', 0xc3, 0x28, b'"']),
                            7 => o.extend_from_slice(b"\"a\0b\""),
                            _ => o.extend_from_slice(format!("\"{v}\"").as_bytes()),
                        }
                    }
                    Ok(())
                },
            ),
        )
        .volatility(Volatility::Immutable)
    };
    let env = Environment::builder()
        .register_function(bad("bad_text", "text"))
        .and_then(|b| b.register_function(bad("bad_json", "json")))
        .unwrap_or_else(|e| panic!("register: {}", e.message()))
        .build();
    let mut db = db_ext(
        env,
        &[
            "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
            "INSERT INTO t SELECT g, g FROM generate_series(1, 20) AS g",
        ],
    );
    for f in ["bad_text", "bad_json"] {
        for (sql, want) in [
            (
                format!("SELECT {f}(a) FROM t ORDER BY id"),
                "error 22021 invalid byte sequence for encoding \"UTF8\": 0xc3 0x28",
            ),
            (
                // Descending, the NUL at a = 7 is reached before a = 5.
                format!("SELECT {f}(a) FROM t ORDER BY a DESC"),
                "error 22021 invalid byte sequence for encoding \"UTF8\": 0x00",
            ),
            (
                format!("SELECT {f}(a) FROM t WHERE id <> 5 ORDER BY id"),
                "error 22021 invalid byte sequence for encoding \"UTF8\": 0x00",
            ),
            (
                format!("SELECT {f}(a), 1 / (id - 3) FROM t ORDER BY id"),
                "error 22012 division by zero",
            ),
            (
                format!("SELECT {f}(5)"),
                "error 22021 invalid byte sequence for encoding \"UTF8\": 0xc3 0x28",
            ),
        ] {
            assert_eq!(batch_run(&mut db, &sql), want, "{sql}");
        }
        let rows = rows_of(
            &mut db,
            &format!("SELECT {f}(a) FROM t WHERE id < 5 ORDER BY id"),
        );
        assert_eq!(rows.len(), 4);
        assert_eq!(rows[3][0].render(), "\"4\"");
    }
}
