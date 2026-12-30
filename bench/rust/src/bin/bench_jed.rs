//! bench-jed benchmarks the Rust jed core (spec/design/benchmarks.md §6/§7).

use std::time::Instant;

use jed::{
    CommitDurability, CreateOptions, Database, Environment, HostFunction, HostType, HostTypeHandle,
    Lane, LaneOut, Locking, OpenOptions, PreparedStatement, ScalarType, Session, SessionOptions,
    Synchronous, Value, Volatility,
};

use jed_bench::{
    Arg, BoxResult, Checksum, ConcurrentOutcome, Config, CostNode, Engine, Observation, main_with,
    read_sidecar,
};

fn instrumentation() -> &'static str {
    static MODE: std::sync::OnceLock<String> = std::sync::OnceLock::new();
    MODE.get_or_init(|| std::env::var("JED_BENCH_INSTRUMENTATION").unwrap_or_default())
}

fn session_options() -> SessionOptions {
    static LIMITS: std::sync::OnceLock<[jed::Limit; 3]> = std::sync::OnceLock::new();
    let &[max_cost, lifetime_max_cost, max_query_memory_bytes] = LIMITS.get_or_init(|| {
        ["MAX_COST", "LIFETIME_MAX_COST", "MAX_QUERY_MEMORY_BYTES"].map(|key| {
            std::env::var(format!("JED_BENCH_{key}"))
                .ok()
                .filter(|v| !v.is_empty())
                .map_or(jed::Limit::Unlimited, |v| {
                    jed::Limit::At(
                        v.parse()
                            .ok()
                            .filter(|&n| n > 0)
                            .expect("invalid benchmark limit"),
                    )
                })
        })
    });
    SessionOptions {
        capture_plan: matches!(instrumentation(), "plan" | "plan_paths"),
        capture_paths: matches!(instrumentation(), "paths" | "plan_paths"),
        max_cost,
        lifetime_max_cost,
        max_query_memory_bytes,
        ..Default::default()
    }
}

fn main() {
    let _ = session_options();
    main_with(Config {
        engine: "jed",
        lang: "rust",
        variant: "core",
        open,
        open_relaxed: Some(open_relaxed),
        open_cache: Some(open_with),
    });
}

/// A fresh scratch database under `synchronous = off` (spec/design/validated-cow.md §4): commits
/// batch their durable barrier.
fn open_relaxed(data_dir: &str) -> BoxResult<Box<dyn Engine>> {
    open_scratch(data_dir, Synchronous::Off)
}

fn open_scratch(data_dir: &str, synchronous: Synchronous) -> BoxResult<Box<dyn Engine>> {
    let locking = bench_locking()?;
    let dir = format!("{data_dir}/scratch-rust-{}", std::process::id());
    std::fs::create_dir_all(&dir)?;
    let scratch = ScratchDir(dir.clone());
    let db = Database::create(
        std::path::PathBuf::from(format!("{dir}/scratch.jed")),
        CreateOptions {
            open: OpenOptions {
                locking,
                environment: bench_environment()?,
                synchronous,
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .map_err(|e| e.to_string())?;
    let sess = db.session(session_options()).unwrap();
    Ok(Box::new(JedEngine {
        db,
        sess,
        stmts: Vec::new(),
        data_dir: data_dir.to_string(),
        dataset: "scratch".to_string(),
        _scratch: Some(scratch),
    }))
}

struct JedEngine {
    // The persistent connection the bench drives (BEGIN/COMMIT/ROLLBACK span calls). Keep the
    // Database handle too so concurrent-read workers can share it; opening the same coordinated
    // path a second time in-process is deliberately rejected by the public API.
    db: Database,
    sess: Session,
    stmts: Vec<PreparedStatement>,
    data_dir: String,
    dataset: String,
    // Fields drop in declaration order. The page service needs its socket
    // to wake the accept loop when the last database/session handle drops.
    _scratch: Option<ScratchDir>,
}

fn open(data_dir: &str, dataset: &str) -> BoxResult<Box<dyn Engine>> {
    if dataset == "scratch" {
        return open_scratch(data_dir, Synchronous::On);
    }
    open_with(data_dir, dataset, 0)
}

/// Opens a dataset file with a page-cache budget of `cache_bytes` (0 = the default).
fn open_with(data_dir: &str, dataset: &str, cache_bytes: usize) -> BoxResult<Box<dyn Engine>> {
    let locking = bench_locking()?;
    let db = Database::open_with_options(
        format!("{data_dir}/{dataset}.jed"),
        OpenOptions {
            locking,
            environment: bench_environment()?,
            cache_bytes: if cache_bytes == 0 {
                jed::Limit::Default
            } else {
                jed::Limit::At(cache_bytes as u64)
            },
            ..Default::default()
        },
    )
    .map_err(|e| e.to_string())?;
    let sess = db.session(session_options()).unwrap();
    Ok(Box::new(JedEngine {
        db,
        sess,
        stmts: Vec::new(),
        data_dir: data_dir.to_string(),
        dataset: dataset.to_string(),
        _scratch: None,
    }))
}

/// Register the same arithmetic as row, session, batch and lane kernels, plus variants
/// returning the bench host type (benchmarks.md §8.2).
fn bench_environment() -> BoxResult<Environment> {
    fn mixed(v: &Value) -> i64 {
        let Value::Int(x) = v else {
            unreachable!("strict + resolved i32 arg")
        };
        x * 2654435761 % 1000003
    }
    fn mix(v: &Value) -> Value {
        Value::Int(mixed(v))
    }
    // The bench host type `bench_value`: its body is a signed 64-bit integer, 8 bytes big-endian,
    // and its text form that integer in decimal. The bench_value_* kernels build their results from
    // its handle, so binding a host-typed result is on the measured path.
    let bench_value_type = HostType::new(
        "bench_value",
        "jed.bench/bench_value",
        |text: &str| -> jed::Result<Vec<u8>> {
            let n: i64 = text.parse().map_err(|_| {
                jed::Error::new(
                    jed::SqlState::InvalidTextRepresentation,
                    format!("invalid input syntax for type bench_value: \"{text}\""),
                )
            })?;
            Ok(n.to_be_bytes().to_vec())
        },
        |body: &[u8]| {
            let mut b = [0u8; 8];
            b.copy_from_slice(&body[..8]);
            i64::from_be_bytes(b).to_string()
        },
    );
    let value_row = bench_value_type.handle();
    let value_batch = value_row.clone();
    fn bench_value(t: &HostTypeHandle, v: &Value) -> Value {
        t.value(mixed(v).to_be_bytes().to_vec())
    }
    let multiplier = jed::SessionKey::with_initializer(|| 2654435761_i64);
    let mut builder = Environment::builder();
    if std::env::var("JED_BENCH_KEY_EXTENSIONS").as_deref() == Ok("1") {
        builder = jed::hostext::inet::register(builder).map_err(|e| e.to_string())?;
        builder = jed::hostext::layouts::register(builder).map_err(|e| e.to_string())?;
    }
    let env = builder
        .register_type(bench_value_type)
        .map_err(|e| e.to_string())?
        .register_function(
            HostFunction::new(
                "bench_mix_row",
                vec![ScalarType::Int32],
                ScalarType::Int64,
                |_ctx: &mut jed::HostContext<'_>, args: &[Value]| Ok(mix(&args[0])),
            )
            .volatility(Volatility::Immutable),
        )
        .map_err(|e| e.to_string())?
        .register_function(
            HostFunction::new(
                "bench_mix_session",
                vec![ScalarType::Int32],
                ScalarType::Int64,
                move |ctx: &mut jed::HostContext<'_>, args: &[Value]| {
                    let Value::Int(x) = args[0] else {
                        unreachable!("strict + resolved i32 arg")
                    };
                    let m = multiplier.get(ctx)?.expect("lazy multiplier");
                    Ok(Value::Int(x * *m % 1000003))
                },
            )
            .volatility(Volatility::Stable),
        )
        .map_err(|e| e.to_string())?
        .register_function(
            HostFunction::batched(
                "bench_mix_batch",
                vec![ScalarType::Int32],
                ScalarType::Int64,
                Box::new(
                    |_ctx: &mut jed::HostContext<'_>, args: &[Vec<Value>], out: &mut Vec<Value>| {
                        out.extend(args[0].iter().map(mix));
                        Ok(())
                    },
                ),
            )
            .volatility(Volatility::Immutable),
        )
        .map_err(|e| e.to_string())?
        .register_function(
            HostFunction::lanes(
                "bench_mix_lane",
                vec![ScalarType::Int32],
                ScalarType::Int64,
                Box::new(
                    |_ctx: &mut jed::HostContext<'_>, args: &[Lane<'_>], out: &mut LaneOut<'_>| {
                        for (o, &x) in out.as_i64().iter_mut().zip(args[0].as_i32()) {
                            *o = i64::from(x) * 2654435761 % 1000003;
                        }
                        Ok(())
                    },
                ),
            )
            .volatility(Volatility::Immutable),
        )
        .map_err(|e| e.to_string())?
        .register_function(
            HostFunction::new(
                "bench_value_row",
                vec![ScalarType::Int32],
                "bench_value",
                move |_ctx: &mut jed::HostContext<'_>, args: &[Value]| {
                    Ok(bench_value(&value_row, &args[0]))
                },
            )
            .volatility(Volatility::Immutable),
        )
        .map_err(|e| e.to_string())?
        .register_function(
            HostFunction::batched(
                "bench_value_batch",
                vec![ScalarType::Int32],
                "bench_value",
                Box::new(
                    move |_ctx: &mut jed::HostContext<'_>,
                          args: &[Vec<Value>],
                          out: &mut Vec<Value>| {
                        out.extend(args[0].iter().map(|v| bench_value(&value_batch, v)));
                        Ok(())
                    },
                ),
            )
            .volatility(Volatility::Immutable),
        )
        .map_err(|e| e.to_string())?
        .build();
    Ok(env)
}

/// Optional benchmark-only coordination override. Ordinary runs keep the public API's `auto`
/// default; insert-performance attribution can set `JED_BENCH_LOCKING=exclusive|none`
/// without carrying a source patch between paired samples.
fn bench_locking() -> BoxResult<Locking> {
    match std::env::var("JED_BENCH_LOCKING") {
        Err(std::env::VarError::NotPresent) => Ok(Locking::Auto),
        Ok(value) => match value.as_str() {
            "auto" => Ok(Locking::Auto),
            "exclusive" => Ok(Locking::Exclusive),
            "none" => Ok(Locking::None),
            _ => Err(format!(
                "invalid JED_BENCH_LOCKING {value:?}: expected auto, exclusive, or none"
            )
            .into()),
        },
        Err(error) => Err(error.into()),
    }
}

struct ScratchDir(String);

impl Drop for ScratchDir {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.0);
    }
}

fn bind_args(args: &[Arg]) -> Vec<Value> {
    args.iter()
        .map(|a| match a {
            Arg::Int(n) => Value::Int(*n),
            Arg::Text(s) => Value::Text(s.clone()),
            Arg::IntArray(arr) => Value::Array(jed::ArrayVal::one_dim(
                arr.iter().map(|n| Value::Int(*n)).collect(),
            )),
        })
        .collect()
}

impl Engine for JedEngine {
    fn host_functions(&self) -> bool {
        true
    }

    fn array_params(&self) -> bool {
        true
    }

    fn exec(&mut self, sql: &str) -> BoxResult<()> {
        self.sess.execute(sql, &[]).map_err(|e| e.to_string())?;
        Ok(())
    }

    fn prepare(&mut self, sql: &str) -> BoxResult<()> {
        self.stmts
            .push(self.sess.prepare(sql).map_err(|e| e.to_string())?);
        Ok(())
    }

    fn query_prepared(
        &mut self,
        slot: usize,
        args: &[Arg],
        sum: Option<&mut Checksum>,
    ) -> BoxResult<usize> {
        let params = bind_args(args);
        let stmt = &self.stmts[slot];
        let mut rows = self.sess.query(stmt, &params).map_err(|e| e.to_string())?;
        let mut n = 0;
        match sum {
            None => {
                for row in rows.values() {
                    row.map_err(|e| e.to_string())?;
                    n += 1;
                }
            }
            Some(sum) => {
                for row in rows.values() {
                    let row = row.map_err(|e| e.to_string())?;
                    n += 1;
                    for v in row {
                        match v {
                            Value::Null => sum.null(),
                            Value::Int(x) => sum.int(x),
                            Value::Text(s) => sum.text_value(&s)?,
                            // A host value (the bench_value results) hashes as its type's output
                            // text.
                            Value::Host(h) => sum.text(&h.output()),
                            other => {
                                return Err(format!("unexpected result value {other:?}").into());
                            }
                        }
                    }
                    sum.end_row();
                }
            }
        }
        if !instrumentation().is_empty() {
            let stats = std::hint::black_box(rows.stats());
            if !stats.complete
                || stats.actual_rows != n as i64
                || stats.actual_cost != rows.cost()
                || (matches!(instrumentation(), "plan" | "plan_paths")
                    && stats.plan.first().map(|p| (p.actual_cost, p.actual_rows))
                        != Some((stats.actual_cost, Some(stats.actual_rows as u64))))
            {
                return Err(format!("invalid execution stats: {stats:?}").into());
            }
        }
        Ok(n)
    }

    fn exec_prepared(&mut self, slot: usize, args: &[Arg]) -> BoxResult<()> {
        let params = bind_args(args);
        let stmt = &self.stmts[slot];
        self.sess
            .execute(stmt, &params)
            .map_err(|e| e.to_string())?;
        Ok(())
    }

    fn observe_int(&self, sql: &str) -> BoxResult<i64> {
        let mut reader = self.db.session(session_options()).unwrap();
        let mut rows = reader.query(sql, &[]).map_err(|e| e.to_string())?;
        match rows
            .next()
            .transpose()
            .map_err(|e| e.to_string())?
            .and_then(|r| r.into_iter().next())
        {
            Some(Value::Int(n)) => Ok(n),
            other => Err(format!("invalid observer result {other:?}").into()),
        }
    }

    fn cost_probe(
        &mut self,
        slot: usize,
        sql: &str,
        args: &[Arg],
        observations: &mut Vec<Observation>,
    ) -> BoxResult<Vec<CostNode>> {
        let mut rows = self
            .sess
            .query(&self.stmts[slot], &bind_args(args))
            .map_err(|e| e.to_string())?;
        let mut nodes = Vec::new();
        let dml = sql.starts_with("EXPLAIN (ANALYZE, VERBOSE) ");
        for row in rows.values() {
            let row = row.map_err(|e| e.to_string())?;
            if !dml {
                continue;
            }
            match &row[..] {
                [
                    Value::Int(depth),
                    Value::Text(node),
                    Value::Text(detail),
                    Value::Int(n),
                    Value::Int(est),
                    Value::Int(actual),
                    Value::Int(output),
                    Value::Int(input),
                    Value::Int(removed),
                    Value::Int(loops),
                    Value::Int(build),
                    Value::Int(probe),
                ] => {
                    if *depth > 0 {
                        nodes.push(CostNode(
                            depth - 1,
                            *n,
                            *est,
                            *actual,
                            node.clone(),
                            detail.clone(),
                            [*output, *input, *removed, *loops, *build, *probe],
                        ));
                    }
                }
                _ => return Err("unexpected EXPLAIN ANALYZE row".into()),
            }
        }
        if dml {
            return Ok(nodes);
        }
        let stats = rows.stats();
        if sql.starts_with("ALTER ") {
            return Ok(vec![CostNode(
                0,
                -1,
                -1,
                stats.actual_cost,
                "Alter".into(),
                String::new(),
                [-1; 6],
            )]);
        }
        if !stats.complete
            || session_options().capture_plan
                && stats.plan.first().map(|p| (p.actual_cost, p.actual_rows))
                    != Some((stats.actual_cost, Some(stats.actual_rows as u64)))
        {
            return Err(format!("missing or inconsistent native profile for {sql}").into());
        }
        if matches!(instrumentation(), "stats" | "paths" | "plan_paths") {
            observations.push(Observation(
                stats.actual_rows,
                stats.actual_cost,
                stats.paths.to_vec(),
            ));
        }
        Ok(stats
            .plan
            .iter()
            .map(|p| {
                CostNode(
                    p.depth,
                    p.estimated_rows,
                    p.estimated_cost,
                    p.actual_cost,
                    p.node.clone(),
                    p.detail.clone(),
                    [
                        p.actual_rows,
                        p.input_rows,
                        p.rows_removed,
                        p.loops,
                        p.hash_build_rows,
                        p.hash_probe_rows,
                    ]
                    .map(|n| n.map_or(-1, |n| n as i64)),
                )
            })
            .collect())
    }

    fn query_int(&mut self, sql: &str) -> BoxResult<i64> {
        let mut rows = self.sess.query(sql, &[]).map_err(|e| e.to_string())?;
        let first = rows.next().transpose().map_err(|e| e.to_string())?;
        match first.and_then(|r| r.into_iter().next()) {
            Some(Value::Int(n)) => Ok(n),
            other => Err(format!("expected one integer from {sql:?}, got {other:?}").into()),
        }
    }

    fn stored_fingerprint(&mut self) -> BoxResult<String> {
        Ok(read_sidecar(&self.data_dir, &self.dataset, "jed"))
    }

    // concurrent_write runs each param block on its own thread and Session over the bench's
    // Database, one autocommit statement per commit. Under synchronous = on each commit holds the
    // writer gate through its own barrier; with `local` on a synchronous = off database the
    // commits that queue behind a barrier share the next one (validated-cow.md §4.2).
    fn concurrent_write(
        &mut self,
        sql: &str,
        warm: Vec<Vec<Vec<Arg>>>,
        meas: Vec<Vec<Vec<Arg>>>,
        local: bool,
    ) -> BoxResult<Option<ConcurrentOutcome>> {
        let pass = |blocks: Vec<Vec<Vec<Arg>>>| -> Result<(Vec<i64>, i64), String> {
            let start = Instant::now();
            let handles: Vec<_> = blocks
                .into_iter()
                .map(|block| {
                    let db = self.db.clone();
                    let sql = sql.to_string();
                    std::thread::spawn(move || -> Result<Vec<i64>, String> {
                        let mut options = session_options();
                        if local {
                            options.commit_durability = CommitDurability::Local;
                        }
                        let mut sess = db.session(options).map_err(|e| e.to_string())?;
                        let stmt = sess.prepare(&sql).map_err(|e| e.to_string())?;
                        let mut elapsed = Vec::with_capacity(block.len());
                        for args in &block {
                            let params = bind_args(args);
                            let t0 = Instant::now();
                            sess.execute(&stmt, &params)
                                .map_err(|e| e.to_string())?;
                            elapsed.push(t0.elapsed().as_nanos() as i64);
                        }
                        sess.close();
                        Ok(elapsed)
                    })
                })
                .collect();
            let mut elapsed = Vec::new();
            for h in handles {
                elapsed.extend(h.join().map_err(|_| "writer panicked".to_string())??);
            }
            Ok((elapsed, start.elapsed().as_nanos() as i64))
        };
        pass(warm)?;
        let (elapsed, wall_ns) = pass(meas)?;
        Ok(Some(ConcurrentOutcome {
            block_hexes: Vec::new(),
            elapsed,
            rows_total: 0,
            wall_ns,
        }))
    }

    // concurrent_read opens ONE Database over the dataset file and runs each param block
    // on its own thread + reader Session (the slice-7 convergence, session.md §2.4/§10) —
    // every Session shares the core's committed snapshot + buffer pool and reads without
    // blocking (§3). The first pass warms the shared pool; the second is wall-clock-timed.
    fn concurrent_read(
        &mut self,
        sql: &str,
        warm: Vec<Vec<Vec<Arg>>>,
        meas: Vec<Vec<Vec<Arg>>>,
        expect_rows: Option<usize>,
    ) -> BoxResult<Option<ConcurrentOutcome>> {
        let core = self.db.clone();
        let sql = sql.to_string();

        // Pass 1 — warmup, untimed.
        let warm_handles: Vec<_> = warm
            .into_iter()
            .map(|block| {
                let core = core.clone();
                let sql = sql.clone();
                std::thread::spawn(move || -> Result<(), String> {
                    let mut session = core.session(session_options()).map_err(|e| e.to_string())?;
                    let mut sess = session
                        .begin(jed::AccessMode::ReadOnly)
                        .map_err(|e| e.to_string())?;
                    for args in &block {
                        reader_query(&mut sess, &sql, args, None)?;
                    }
                    drop(sess);
                    Ok(())
                })
            })
            .collect();
        for h in warm_handles {
            h.join()
                .map_err(|_| "warmup reader panicked".to_string())??;
        }

        // Pass 2 — measured, timed by wall clock around the spawn/join of all readers.
        let start = Instant::now();
        let handles: Vec<_> = meas
            .into_iter()
            .map(|block| {
                let core = core.clone();
                let sql = sql.clone();
                std::thread::spawn(move || -> Result<(String, Vec<i64>, i64), String> {
                    let mut session = core.session(session_options()).map_err(|e| e.to_string())?;
                    let mut sess = session
                        .begin(jed::AccessMode::ReadOnly)
                        .map_err(|e| e.to_string())?;
                    let mut sum = Checksum::new();
                    let mut elapsed = Vec::with_capacity(block.len());
                    let mut rows = 0i64;
                    for args in &block {
                        let t0 = Instant::now();
                        let n = reader_query(&mut sess, &sql, args, Some(&mut sum))?;
                        elapsed.push(t0.elapsed().as_nanos() as i64);
                        rows += n as i64;
                        if let Some(exp) = expect_rows
                            && n != exp
                        {
                            return Err(format!("expected {exp} rows per iteration, got {n}"));
                        }
                    }
                    drop(sess);
                    Ok((sum.hex(), elapsed, rows))
                })
            })
            .collect();

        // Join in spawn (= reader-index) order so block_hexes folds in that order (§6).
        let mut block_hexes = Vec::new();
        let mut elapsed = Vec::new();
        let mut rows_total = 0i64;
        for h in handles {
            let (hex, el, rows) = h.join().map_err(|_| "reader panicked".to_string())??;
            block_hexes.push(hex);
            elapsed.extend(el);
            rows_total += rows;
        }
        let wall_ns = start.elapsed().as_nanos() as i64;
        Ok(Some(ConcurrentOutcome {
            block_hexes,
            elapsed,
            rows_total,
            wall_ns,
        }))
    }
}

// reader_query runs one query through a reader Session, re-parsing the SQL each call (the
// host session API has no prepared-statement form; benchmarks.md §8.1), folding rows into
// sum when measuring.
fn reader_query(
    sess: &mut jed::Transaction,
    sql: &str,
    args: &[Arg],
    sum: Option<&mut Checksum>,
) -> Result<usize, String> {
    let params = bind_args(args);
    let mut rows = sess.query(sql, &params).map_err(|e| e.to_string())?;
    let mut n = 0;
    match sum {
        None => {
            for row in rows.values() {
                row.map_err(|e| e.to_string())?;
                n += 1;
            }
        }
        Some(sum) => {
            for row in rows.values() {
                let row = row.map_err(|e| e.to_string())?;
                n += 1;
                for v in row {
                    match v {
                        Value::Null => sum.null(),
                        Value::Int(x) => sum.int(x),
                        Value::Text(s) => sum.text(&s),
                        // A host value (the bench_value results) hashes as its type's output text.
                        Value::Host(h) => sum.text(&h.output()),
                        other => return Err(format!("unexpected result value {other:?}")),
                    }
                }
                sum.end_row();
            }
        }
    }
    Ok(n)
}
