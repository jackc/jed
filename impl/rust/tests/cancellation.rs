//! Cooperative cancellation through the cost meter (spec/design/api.md §11.4). Per-core unit tests,
//! NOT the shared corpus: cancellation is timing-dependent (CLAUDE.md §10), so it cannot live there.
//! These pin the mechanism deterministically — the meter's `checkpoint` honors the cancel poll, and a
//! flipped [`CancellationToken`] aborts a statement with `57014 query_canceled` at the boundary, on a
//! session, and inside a transaction (the mid-scan-via-meter proof is the white-box inline test in
//! `src/shared.rs`, which can reach the private session state to bypass the boundary poll).

use std::cell::Cell;
use std::rc::Rc;

use jed::cost::{Lifetime, Meter};
use jed::{CancellationToken, Database, MemoryOptions, SessionOptions};

/// The meter's `checkpoint` aborts with `57014` the instant the cancel poll is flipped, independently of
/// the cost ceilings (a zero-limit meter never aborts on cost). The token is `Arc`-shared, so flipping
/// it is visible to the meter that already holds a clone.
#[test]
fn meter_checkpoint_honors_cancel() {
    let token = CancellationToken::new();
    let lifetime = Lifetime {
        total: Rc::new(Cell::new(0)),
        limit: 0, // unlimited budget — only cancellation can abort
    };
    let m = Meter::for_session(0, lifetime, Some(token.clone()));
    assert!(m.checkpoint().is_ok(), "un-cancelled: checkpoint passes");

    token.cancel();
    assert_eq!(
        m.checkpoint().err().unwrap().code(),
        "57014",
        "cancelled: checkpoint aborts 57014"
    );
}

/// A token already cancelled at the API entry aborts with `57014` before any work — the cheap
/// boundary poll, on both the execute and the query path (the autocommit `Database` surface, which
/// runs through `Session::execute_cancelable`).
#[test]
fn cancel_before_run_aborts_at_boundary() {
    let mut db = Database::create_memory(MemoryOptions::default()).unwrap();
    db.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY)", &[])
        .unwrap();

    let token = CancellationToken::new();
    token.cancel();

    let err = db
        .session(jed::SessionOptions {
            cancel: Some(token.clone()),
            ..Default::default()
        })
        .unwrap()
        .execute("INSERT INTO t VALUES (1)", &[])
        .expect_err("a cancelled token must abort the insert");
    assert_eq!(err.code(), "57014");

    // `Rows` is not `Debug`, so match rather than `expect_err` to pull out the error.
    let err = match db
        .session(jed::SessionOptions {
            cancel: Some(token.clone()),
            ..Default::default()
        })
        .unwrap()
        .query("SELECT id FROM t", &[])
    {
        Err(e) => e,
        Ok(_) => panic!("a cancelled token must abort the query"),
    };
    assert_eq!(err.code(), "57014");

    // The aborted INSERT rolled back like any error — the table is untouched.
    let rows = db.query("SELECT id FROM t", &[]).unwrap();
    assert_eq!(
        rows.map(|r| r.unwrap()).count(),
        0,
        "the cancelled INSERT wrote nothing"
    );
}

/// An armed-but-never-flipped token is zero-effect: the statement runs to completion and returns all
/// rows, proving the arming adds no spurious abort (the §8 cost determinism is untouched).
#[test]
fn armed_but_not_cancelled_completes() {
    let mut db = Database::create_memory(MemoryOptions::default()).unwrap();
    db.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY)", &[])
        .unwrap();
    for i in 1..=20 {
        db.query_outcome(&format!("INSERT INTO t VALUES ({i})"), &[])
            .unwrap();
    }

    let token = CancellationToken::new(); // never cancelled
    let rows = db
        .session(jed::SessionOptions {
            cancel: Some(token.clone()),
            ..Default::default()
        })
        .unwrap()
        .query("SELECT id FROM t", &[])
        .unwrap();
    assert_eq!(
        rows.map(|r| r.unwrap()).count(),
        20,
        "an un-cancelled query returns every row"
    );
}

/// Inside an explicit transaction (the `Transaction::execute_cancelable` path), a cancelled token
/// aborts the statement `57014`; surfaced from the closure, it rolls the block back, committing
/// nothing. (The boundary poll returns before the executor runs, so a pre-cancelled token does not
/// itself mark the block Failed — that is the meter-driven mid-statement abort's job; here the
/// closure returns the error and `update` rolls back, exactly as for any other error.)
#[test]
fn cancel_in_transaction_rolls_back() {
    let mut db = Database::create_memory(MemoryOptions::default()).unwrap();
    db.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY)", &[])
        .unwrap();

    let token = CancellationToken::new();
    let mut session = db.session(SessionOptions::default()).unwrap();
    session.set_cancellation(Some(token.clone()));
    let res = session.update(|tx| {
        token.cancel();
        let err = tx
            .execute("INSERT INTO t VALUES (1)", &[])
            .expect_err("a cancelled token aborts the statement");
        assert_eq!(err.code(), "57014");
        Err::<(), _>(err) // surface it so update() rolls the block back
    });
    assert_eq!(res.err().unwrap().code(), "57014");

    // The whole block rolled back — nothing committed.
    let rows = db.query("SELECT id FROM t", &[]).unwrap();
    assert_eq!(
        rows.map(|r| r.unwrap()).count(),
        0,
        "the cancelled transaction committed nothing"
    );
}

#[test]
fn cancellation_batches_and_cost_limits() {
    let db = Database::create_memory(MemoryOptions::default()).unwrap();
    for sql in [
        "CREATE TABLE t (id i32 PRIMARY KEY, v i32)",
        "INSERT INTO t SELECT i, i % 7 FROM generate_series(1, 2000) AS g(i)",
    ] {
        db.execute(sql, &[]).unwrap();
    }
    for sql in [
        "SELECT sum(v), count(*) FROM t",
        "SELECT v FROM t",
        "SELECT v, count(*) FROM t GROUP BY v",
    ] {
        let token = CancellationToken::new();
        let mut session = db.session(SessionOptions::default()).unwrap();
        session.set_cancellation(Some(token.clone()));
        let mut rows = session.query(sql, &[]).unwrap();
        token.cancel(); // Query returned; cancellation must reach the batch scan before it does work.
        let err = rows.next().expect("the cancellation").unwrap_err();
        assert_eq!(err.code(), "57014");
        assert!(rows.next().is_none());
        assert!(
            rows.cost() > 0 && rows.cost() < 2000,
            "cancellation should account only the accessed tree prefix"
        );
        assert_eq!(session.lifetime_cost(), rows.cost());
        for limit in [0, 1, 2] {
            let mut expected = None;
            for enabled in [false, true] {
                let mut s = db.session(SessionOptions::default()).unwrap();
                if limit == 1 {
                    s.set_max_cost(crate::Limit::At(50)).unwrap();
                }
                if limit == 2 {
                    s.set_lifetime_max_cost(crate::Limit::At(50)).unwrap();
                }
                let token = CancellationToken::new();
                let mut rows = if enabled {
                    s.set_cancellation(Some(token.clone()));
                    s.query(sql, &[])
                } else {
                    s.query(sql, &[])
                }
                .unwrap();
                let mut n = 0;
                let mut code = None;
                for row in rows.by_ref() {
                    match row {
                        Ok(_) => n += 1,
                        Err(e) => code = Some(e.code().to_owned()),
                    }
                }
                let got = (n, rows.cost(), code);
                if let Some(want) = &expected {
                    assert_eq!(&got, want);
                } else {
                    expected = Some(got);
                }
            }
        }
    }
}

#[test]
fn cancel_during_next_with_executor_barrier() {
    use jed::{Environment, HostFunction, ScalarType};
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::sync::{Arc, Barrier};
    let gate = Arc::new(Barrier::new(2));
    let first = AtomicBool::new(true);
    let g = gate.clone();
    let env = Environment::builder()
        .register_function(HostFunction::new(
            "cancel_gate",
            vec![ScalarType::Int32],
            ScalarType::Int32,
            move |_ctx, args| {
                if first.swap(false, Ordering::Relaxed) {
                    g.wait();
                    g.wait();
                }
                Ok(args[0].clone())
            },
        ))
        .unwrap()
        .build();
    let db = Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })
    .unwrap();
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY)", &[])
        .unwrap();
    db.execute("INSERT INTO t VALUES (1),(2),(3)", &[]).unwrap();
    let token = CancellationToken::new();
    let mut rows = db
        .session(jed::SessionOptions {
            cancel: Some(token.clone()),
            ..Default::default()
        })
        .unwrap()
        .query("SELECT sum(id) FROM t WHERE cancel_gate(id) > 0", &[])
        .unwrap();
    let worker = std::thread::spawn(move || {
        gate.wait();
        token.cancel();
        gate.wait();
    });
    let err = rows.next().expect("the cancellation").unwrap_err();
    assert_eq!(err.code(), "57014");
    assert!(rows.next().is_none());
    worker.join().unwrap();
    assert_eq!(
        db.query("SELECT id FROM t", &[])
            .unwrap()
            .map(|r| r.unwrap())
            .count(),
        3
    );
}

#[test]
fn cancellation_checkpoints_are_independent_of_cost() {
    let token = CancellationToken::new();
    let lifetime = Lifetime {
        total: Rc::new(Cell::new(0)),
        limit: 0,
    };
    let m = Meter::for_session(0, lifetime.clone(), Some(token.clone()));
    m.checkpoint().unwrap();
    token.cancel();
    for _ in 0..255 {
        m.guard().unwrap();
    }
    assert_eq!(m.checkpoint().unwrap_err().code(), "57014");
    let mut m = Meter::for_session(2, lifetime, Some(CancellationToken::new()));
    m.checkpoint().unwrap();
    m.charge(2);
    assert_eq!(m.checkpoint().unwrap_err().code(), "54P01");
}
