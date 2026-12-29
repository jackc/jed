//! Set-returning host functions and definitions (builtin-registration.md §3.4 item 1;
//! extensibility.md §4.2.9) on the surface the corpus cannot express (CLAUDE.md §7): that a stream is
//! pulled lazily and closed once (a LIMIT, a consumer that stops, a failure), cancellation between
//! rows, a buffered call's rows charged to the query's memory, and the registration errors. The v79
//! function entry's bytes and corruption checks and a file opened without a set definition's kernel
//! are in fileformat_golden.rs. Behavior is the corpus's (types/host_set_returning_jed.test,
//! types/create_function_set_jed.test). Mirrors impl/go/host_srf_test.go.

use std::sync::Arc;
use std::sync::atomic::{AtomicI64, Ordering};

use jed::value::Value;
use jed::{
    CancellationToken, Database, Environment, HostColumn, HostContext, HostFunction, HostRows,
    HostSetKernel, Kernel, KernelSlot, MemoryOptions, Outcome, Result, Session, SessionOptions,
};

/// A stream of the integers 1 … n that counts its `next` and `close` calls; `on_next`, when set,
/// runs before each row (it may cancel the statement).
struct CountingRows {
    n: i64,
    i: i64,
    counts: Arc<Counts>,
}

#[derive(Default)]
struct Counts {
    nexts: AtomicI64,
    closes: AtomicI64,
    /// The row at which `next` cancels `token` (0: never).
    cancel_at: AtomicI64,
    token: std::sync::Mutex<Option<CancellationToken>>,
}

impl Counts {
    fn take(&self) -> (i64, i64) {
        (
            self.nexts.swap(0, Ordering::SeqCst),
            self.closes.swap(0, Ordering::SeqCst),
        )
    }
}

impl HostRows for CountingRows {
    fn next(&mut self, _ctx: &mut HostContext<'_>) -> Result<Option<Vec<Value>>> {
        self.counts.nexts.fetch_add(1, Ordering::SeqCst);
        if self.i >= self.n {
            return Ok(None);
        }
        self.i += 1;
        if self.i == self.counts.cancel_at.load(Ordering::SeqCst)
            && let Some(t) = self.counts.token.lock().unwrap().as_ref()
        {
            t.cancel();
        }
        Ok(Some(vec![Value::Int(self.i)]))
    }

    fn close(&mut self) {
        self.counts.closes.fetch_add(1, Ordering::SeqCst);
    }
}

/// An environment with `count_up(i64) SETOF i64`, whose streams count into `counts`.
fn counting_env(counts: &Arc<Counts>) -> Environment {
    let counts = Arc::clone(counts);
    let f = HostFunction::set_returning(
        "count_up",
        vec!["i64"],
        "i64",
        Box::new(move |_ctx, a| {
            let n = match a[0] {
                Value::Int(n) => n,
                _ => 0,
            };
            Ok(Some(Box::new(CountingRows {
                n,
                i: 0,
                counts: Arc::clone(&counts),
            }) as Box<dyn HostRows>))
        }),
    );
    Environment::builder()
        .register_function(f)
        .expect("register count_up")
        .build()
}

fn session(env: Environment, opts: SessionOptions) -> Session {
    Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })
    .unwrap()
    .session(opts)
    .unwrap()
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

/// A lone set function under LIMIT asks its 10^15-row stream for only the rows the window needs, a
/// consumer that stops reading stops the stream, and the stream is closed exactly once either way;
/// an aggregate over the call drains it and still closes it once.
#[test]
fn host_set_streams_lazily() {
    let counts = Arc::new(Counts::default());
    let mut s = session(counting_env(&counts), SessionOptions::default());
    assert_eq!(
        joined(&mut s, "SELECT * FROM count_up(1000000000000000) LIMIT 3"),
        "1; 2; 3"
    );
    assert_eq!(counts.take(), (3, 1), "LIMIT 3: next and close calls");
    assert_eq!(
        joined(
            &mut s,
            "SELECT * FROM count_up(1000000000000000) AS c WHERE c % 10 = 0 LIMIT 2 OFFSET 1"
        ),
        "20; 30"
    );
    assert_eq!(counts.take(), (30, 1), "WHERE … LIMIT 2 OFFSET 1");

    // A consumer that stops after two rows.
    {
        let mut rows = s
            .query("SELECT * FROM count_up(1000000000000000)", &[])
            .unwrap();
        for i in 0..2 {
            match rows.next() {
                Some(Ok(_)) => {}
                other => panic!("row {}: {:?}", i + 1, other.map(|r| r.err())),
            }
        }
    }
    assert_eq!(counts.take(), (2, 1), "stopped consumer");

    // Exhausted: n rows and the final next that ends the stream.
    assert_eq!(joined(&mut s, "SELECT count(*) FROM count_up(5)"), "5");
    assert_eq!(counts.take(), (6, 1), "count(*)");
}

/// A statement cancelled while its set function streams stops at the next row with `57014`, and the
/// stream is closed.
#[test]
fn host_set_cancel_between_rows() {
    let counts = Arc::new(Counts::default());
    let token = CancellationToken::new();
    *counts.token.lock().unwrap() = Some(token.clone());
    counts.cancel_at.store(5, Ordering::SeqCst);
    let mut s = session(counting_env(&counts), SessionOptions::default());
    s.set_cancellation(Some(token.clone()));
    let err = s
        .execute("CREATE TABLE sink AS SELECT * FROM count_up(1000000)", &[])
        .expect_err("a cancelled statement fails");
    assert_eq!(err.code(), "57014");
    assert_eq!(counts.take(), (5, 1), "next and close calls");
}

/// A call a sort buffers admits each row to the query's memory, so a statement memory limit stops it
/// (`54P05`); a streamed call holds no rows and runs under the same limit.
#[test]
fn host_set_buffered_rows_charge_memory() {
    let counts = Arc::new(Counts::default());
    let mut s = session(
        counting_env(&counts),
        SessionOptions {
            max_query_memory_bytes: crate::Limit::At(4096),
            ..Default::default()
        },
    );
    assert_eq!(
        err_code(
            &mut s,
            "SELECT * FROM count_up(100000) AS c ORDER BY c DESC LIMIT 1"
        ),
        "54P05",
        "buffered"
    );
    assert_eq!(counts.take().1, 1, "buffered: close calls");
    let mut n = 0;
    for row in s.query("SELECT * FROM count_up(100000)", &[]).unwrap() {
        row.unwrap_or_else(|e| panic!("streamed: {}", e.message()));
        n += 1;
    }
    assert_eq!(n, 100000, "streamed rows");
}

/// ROWS below 1 or on a scalar function is `22023`; a TABLE function's columns are named, distinct
/// and of known concrete types (`42P13`, `42704`, `0A000`); a scalar function and a set function
/// never share a name (`42723`); a set kernel's ROWS is checked as a function's.
#[test]
fn register_host_set_errors() {
    let none = || -> HostSetKernel { Box::new(|_ctx, _a| Ok(None)) };
    let scalar = || -> jed::HostKernel { Box::new(|_ctx, a| Ok(a[0].clone())) };
    let col = |n: &str, t: &str| HostColumn::new(n, t);
    let cases: Vec<(&str, HostFunction, &str)> = vec![
        (
            "ROWS 0",
            HostFunction::set_returning("s", vec!["i64"], "i64", none()).rows(0),
            "22023",
        ),
        (
            "ROWS on a scalar function",
            HostFunction::new("s", vec!["i64"], "i64", scalar()).rows(5),
            "22023",
        ),
        (
            "no TABLE column",
            HostFunction::table_returning("s", vec!["i64"], vec![], none()),
            "42P13",
        ),
        (
            "an unnamed TABLE column",
            HostFunction::table_returning("s", vec!["i64"], vec![col("", "i64")], none()),
            "42P13",
        ),
        (
            "a repeated TABLE column",
            HostFunction::table_returning(
                "s",
                vec!["i64"],
                vec![col("a", "i64"), col("a", "text")],
                none(),
            ),
            "42P13",
        ),
        (
            "an unknown TABLE column type",
            HostFunction::table_returning("s", vec!["i64"], vec![col("a", "nosuch")], none()),
            "42704",
        ),
        (
            "a polymorphic TABLE column",
            HostFunction::table_returning(
                "s",
                vec!["anyelement"],
                vec![col("a", "anyelement")],
                none(),
            ),
            "0A000",
        ),
        (
            "a set function",
            HostFunction::table_returning(
                "s",
                vec!["i64"],
                vec![col("a", "i64"), col("b", "text")],
                none(),
            )
            .rows(3),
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
    let with_s = || {
        Environment::builder()
            .register_function(HostFunction::set_returning("s", vec!["i64"], "i64", none()))
            .unwrap()
    };
    assert_eq!(
        code_of(with_s().register_function(HostFunction::new("s", vec!["text"], "text", scalar()))),
        "42723",
        "a scalar function beside a set function"
    );
    assert_eq!(
        code_of(with_s().register_function(HostFunction::set_returning(
            "s",
            vec!["text"],
            "text",
            none()
        ))),
        "",
        "a second set function of the name"
    );
    let t = KernelSlot::of_type;
    let kernels: Vec<(&str, Kernel, &str)> = vec![
        (
            "a set kernel ROWS 0",
            Kernel::set_returning("t.example/k.s", vec![t("i64")], t("i64"), none()).rows(0),
            "22023",
        ),
        (
            "ROWS on a scalar kernel",
            Kernel::new("t.example/k.s", vec![t("i64")], t("i64"), scalar()).rows(4),
            "22023",
        ),
        (
            "a scalar record kernel",
            Kernel::new("t.example/k.s", vec![t("i64")], t("record"), scalar()),
            "42P13",
        ),
        (
            "a record set kernel",
            Kernel::set_returning("t.example/k.s", vec![t("i64")], t("record"), none()),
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
