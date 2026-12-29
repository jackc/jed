//! Host window functions and definitions (builtin-registration.md §3.4 item 5; extensibility.md
//! §4.2.10) on the surface the corpus cannot express (CLAUDE.md §7): the accessor's bounds at extreme
//! offsets and its partition state, cancellation between rows, the argument cache charged to the
//! query's memory, and the registration errors. The v80 function entry's bytes and corruption checks
//! and a file opened without a window definition's kernel are in fileformat_golden.rs. Behavior is
//! the corpus's (types/host_window_jed.test, types/create_function_window_jed.test). Mirrors
//! impl/go/host_window_test.go.

use std::sync::Arc;

use jed::value::Value;
use jed::{
    CancellationToken, Database, Environment, HostFunction, HostWindow, HostWindowKernel, Kernel,
    KernelSlot, MemoryOptions, Outcome, PreparedState, Result, Session, SessionOptions, WindowSeek,
};

fn session(env: Environment, opts: SessionOptions) -> Session {
    Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })
    .unwrap()
    .session(opts)
    .unwrap()
}

fn run(s: &mut Session, sql: &str) {
    s.query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()));
}

fn joined(s: &mut Session, sql: &str) -> String {
    match s
        .query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()))
    {
        Outcome::Query { rows, .. } => rows
            .iter()
            .map(|r| r.iter().map(Value::render).collect::<Vec<_>>().join("|"))
            .collect::<Vec<_>>()
            .join("; "),
        other => panic!("expected rows from {sql:?}, got {other:?}"),
    }
}

fn err_code(s: &mut Session, sql: &str) -> String {
    match s.query_outcome(sql, &[]) {
        Ok(_) => panic!("{sql:?}: want an error"),
        Err(e) => e.code().to_string(),
    }
}

fn code_of<T>(r: Result<T>) -> String {
    match r {
        Ok(_) => String::new(),
        Err(e) => e.code().to_string(),
    }
}

/// Frame sensitivity belongs to a window function or kernel (`22023`); a window function or kernel
/// takes no prepare hook or size-scaled cost (`0A000`) and no ROWS (`22023`); one kind per name
/// (`42723`), a built-in window function's name aside.
#[test]
fn register_host_window_errors() {
    let win = || -> HostWindowKernel { Box::new(|w| Ok(Value::Int(w.current_position()))) };
    let scalar = || -> jed::HostKernel { Box::new(|_ctx, a| Ok(a[0].clone())) };
    let prep = || -> jed::HostPrepare { Box::new(|_ctx| Ok(None::<PreparedState>)) };
    let none: Vec<&str> = Vec::new();
    let cases: Vec<(&str, HostFunction, &str)> = vec![
        (
            "frame-sensitive scalar function",
            HostFunction::new("w", vec!["i64"], "i64", scalar()).frame_sensitive(false),
            "22023",
        ),
        (
            "a prepare hook",
            HostFunction::window("w", none.clone(), "i64", win()).prepare(prep()),
            "0A000",
        ),
        (
            "a size-scaled cost",
            HostFunction::window("w", vec!["text"], "i64", win()).size_cost(1),
            "0A000",
        ),
        (
            "ROWS",
            HostFunction::window("w", none.clone(), "i64", win()).rows(5),
            "22023",
        ),
        (
            "a built-in scalar name",
            HostFunction::window("abs", vec!["i64"], "i64", win()),
            "42723",
        ),
        (
            "a built-in aggregate name",
            HostFunction::window("count", vec!["i64"], "i64", win()),
            "42723",
        ),
        (
            "a built-in window name",
            HostFunction::window("row_number", vec!["i64"], "i64", win()),
            "",
        ),
        (
            "a window function",
            HostFunction::window("w", vec!["i64"], "i64", win())
                .frame_sensitive(true)
                .cost(4),
            "",
        ),
    ];
    for (what, f, want) in cases {
        assert_eq!(
            code_of(Environment::builder().register_function(f)),
            want,
            "{what}"
        );
    }
    let with_w = || {
        Environment::builder()
            .register_function(HostFunction::window("w", Vec::<&str>::new(), "i64", win()))
            .unwrap()
    };
    assert_eq!(
        code_of(with_w().register_function(HostFunction::new("w", vec!["text"], "text", scalar()))),
        "42723",
        "a scalar function beside a window function"
    );
    assert_eq!(
        code_of(with_w().register_function(HostFunction::window("w", vec!["text"], "i64", win()))),
        "",
        "a second window function of the name"
    );
    let t = KernelSlot::of_type;
    let kernels: Vec<(&str, Kernel, &str)> = vec![
        (
            "frame-sensitive scalar kernel",
            Kernel::new("t.example/k.w", vec![], t("i64"), scalar()).frame_sensitive(true),
            "22023",
        ),
        (
            "a window kernel prepare hook",
            Kernel::window("t.example/k.w", vec![], t("i64"), win()).prepare(prep()),
            "0A000",
        ),
        (
            "a window kernel size cost",
            Kernel::window("t.example/k.w", vec![t("text")], t("i64"), win()).size_cost(2),
            "0A000",
        ),
        (
            "a window kernel ROWS",
            Kernel::window("t.example/k.w", vec![], t("i64"), win()).rows(3),
            "22023",
        ),
        (
            "a window kernel",
            Kernel::window("t.example/k.w", vec![], t("i64"), win()).frame_sensitive(true),
            "",
        ),
    ];
    for (what, k, want) in kernels {
        assert_eq!(
            code_of(Environment::builder().register_kernel(k)),
            want,
            "{what}"
        );
    }
}

/// One accessor answer as `value:in-range:error-code`.
fn answer(r: Result<Option<Value>>) -> String {
    match r {
        Ok(Some(v)) => format!("{}:true:", v.render()),
        Ok(None) => "NULL:false:".to_string(),
        Err(e) => format!("NULL:false:{}", e.code()),
    }
}

/// `probe(i64) → text`, frame-sensitive: at each row, the accessor's answers at extreme and edge
/// offsets, and a count of its calls kept as partition state.
fn probe(w: &mut HostWindow<'_, '_>) -> Result<Value> {
    let mut parts = Vec::new();
    for (off, seek) in [
        (i64::MAX, WindowSeek::Current),
        (i64::MIN, WindowSeek::Current),
        (i64::MIN, WindowSeek::Tail),
        (-1, WindowSeek::Head),
        (1, WindowSeek::Tail),
        (0, WindowSeek::Tail),
    ] {
        parts.push(answer(w.arg_in_partition(0, off, seek)));
    }
    for (off, seek) in [
        (i64::MIN, WindowSeek::Tail),
        (i64::MAX, WindowSeek::Head),
        (-1, WindowSeek::Head),
        (1, WindowSeek::Tail),
        (0, WindowSeek::Head),
    ] {
        parts.push(answer(w.arg_in_frame(0, off, seek)));
    }
    let n = w
        .partition_state()
        .and_then(|s| s.downcast_ref::<i64>())
        .copied()
        .unwrap_or(0);
    w.set_partition_state(Box::new(n + 1));
    parts.push((n + 1).to_string());
    Ok(Value::Text(parts.join(" ")))
}

/// `probe`, `reader(text) → i64` (reads its argument at every row of the partition at the
/// partition's first row) and `stopper() → i64` (calls `on_row` before each row).
fn probe_window_env(on_row: Arc<dyn Fn(i64) + Send + Sync>) -> Environment {
    let reader: HostWindowKernel = Box::new(|w| {
        if w.current_position() == 0 {
            for p in 0..w.partition_row_count() {
                w.arg_in_partition(0, p, WindowSeek::Head)?;
            }
        }
        Ok(Value::Int(w.current_position()))
    });
    let stopper: HostWindowKernel = Box::new(move |w| {
        on_row(w.current_position());
        Ok(Value::Int(w.current_position()))
    });
    let mut b = Environment::builder();
    for f in [
        HostFunction::window("probe", vec!["i64"], "text", Box::new(probe)).frame_sensitive(true),
        HostFunction::window("reader", vec!["text"], "i64", reader),
        HostFunction::window("stopper", Vec::<&str>::new(), "i64", stopper),
    ] {
        b = b.register_function(f).expect("register a window function");
    }
    b.build()
}

/// Offsets past either end — the extreme i64s included — read NULL and out of the partition or
/// frame without overflowing; the frame's head and tail read inward only; the partition state
/// starts empty in each partition.
#[test]
fn host_window_accessor_bounds() {
    let mut s = session(
        probe_window_env(Arc::new(|_| {})),
        SessionOptions::default(),
    );
    run(&mut s, "CREATE TABLE t (id i32 PRIMARY KEY, g i32, n i64)");
    run(
        &mut s,
        "INSERT INTO t VALUES (1, 1, 10), (2, 1, 20), (3, 2, 30)",
    );
    let got = joined(
        &mut s,
        "SELECT probe(n) OVER (PARTITION BY g ORDER BY id ROWS BETWEEN CURRENT ROW AND 1 FOLLOWING) FROM t ORDER BY id",
    );
    let want = [
        "NULL:false: NULL:false: NULL:false: NULL:false: NULL:false: 20:true: NULL:false: NULL:false: NULL:false: NULL:false: 10:true: 1",
        "NULL:false: NULL:false: NULL:false: NULL:false: NULL:false: 20:true: NULL:false: NULL:false: NULL:false: NULL:false: 20:true: 2",
        "NULL:false: NULL:false: NULL:false: NULL:false: NULL:false: 30:true: NULL:false: NULL:false: NULL:false: NULL:false: 30:true: 1",
    ]
    .join("; ");
    assert_eq!(got, want);
}

/// An argument value the kernel reads is kept for the partition and charged to the query's memory,
/// so a statement memory limit stops a kernel that reads every row's large argument (`54P05`) while
/// one that reads none runs under it.
#[test]
fn host_window_arguments_charge_memory() {
    let mut s = session(
        probe_window_env(Arc::new(|_| {})),
        SessionOptions {
            max_query_memory_bytes: crate::Limit::At(256 << 10),
            ..Default::default()
        },
    );
    run(&mut s, "CREATE TABLE t (id i32 PRIMARY KEY)");
    run(
        &mut s,
        "INSERT INTO t SELECT g FROM generate_series(1, 100) AS g",
    );
    assert_eq!(
        joined(
            &mut s,
            "SELECT max(r) FROM (SELECT stopper() OVER () AS r FROM t) AS q"
        ),
        "99"
    );
    assert_eq!(
        err_code(
            &mut s,
            "SELECT reader(repeat('x', 10000) || id::text) OVER () FROM t"
        ),
        "54P05"
    );
}

/// A statement cancelled during a window kernel's call stops after it with `57014`; the kernel is
/// not called again.
#[test]
fn host_window_cancel_between_rows() {
    let token = CancellationToken::new();
    let calls = Arc::new(std::sync::atomic::AtomicI64::new(0));
    let (tk, cs) = (token.clone(), Arc::clone(&calls));
    let mut s = session(
        probe_window_env(Arc::new(move |pos| {
            cs.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
            if pos == 4 {
                tk.cancel();
            }
        })),
        SessionOptions::default(),
    );
    run(&mut s, "CREATE TABLE t (id i32 PRIMARY KEY)");
    run(
        &mut s,
        "INSERT INTO t SELECT g FROM generate_series(1, 1000) AS g",
    );
    s.set_cancellation(Some(token.clone()));
    let err = s
        .execute("CREATE TABLE sink AS SELECT stopper() OVER () FROM t", &[])
        .expect_err("a cancelled statement fails");
    assert_eq!(err.code(), "57014");
    assert_eq!(
        calls.load(std::sync::atomic::Ordering::SeqCst),
        5,
        "kernel calls"
    );
}
