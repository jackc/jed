//! The host-only parts of typed session bindings (spec/design/session.md §6.1).
use jed::{
    Database, Environment, HostFunction, HostIntClass, HostType, MemoryOptions, Session,
    SessionBindings, SessionKey, SessionOptions, Value, Volatility,
};
use std::sync::Arc;
use std::sync::atomic::{AtomicI64, Ordering};

fn database(environment: Environment) -> Database {
    Database::create_memory(MemoryOptions {
        environment,
        ..Default::default()
    })
    .unwrap()
}

fn reader(name: &str, key: SessionKey<i64>) -> HostFunction {
    HostFunction::new(name, Vec::<&str>::new(), "i64", move |ctx, _| {
        Ok(key.get(ctx)?.map_or(Value::Null, |v| Value::Int(*v)))
    })
    .volatility(Volatility::Stable)
}

fn row(s: &mut Session, sql: &str) -> Vec<Value> {
    s.query(sql, &[])
        .unwrap()
        .next()
        .unwrap()
        .unwrap()
        .into_values()
}

#[test]
fn typed_keys_are_independent_and_bound_to_the_executing_session() {
    let first = SessionKey::new();
    let second = SessionKey::new();
    let duplicate = SessionBindings::new([first.bind(7), first.clone().bind(8)]).unwrap_err();
    assert_eq!(duplicate.code(), "22023");
    let db = database(
        Environment::builder()
            .register_function(reader("first_id", first.clone()))
            .unwrap()
            .register_function(reader("second_id", second.clone()))
            .unwrap()
            .build(),
    );
    let opts = |id| SessionOptions {
        bindings: SessionBindings::new([second.bind(0), first.bind(id)]).unwrap(),
        ..Default::default()
    };
    db.execute("CREATE TABLE t (id i64 PRIMARY KEY)", &[])
        .unwrap();
    db.execute("INSERT INTO t VALUES (1), (2)", &[]).unwrap();
    let mut a = db.session(opts(42)).unwrap();
    let mut b = db.session(opts(17)).unwrap();
    let mut b = b.begin(jed::AccessMode::ReadOnly).unwrap();
    let stmt = a.prepare("SELECT first_id(), second_id() FROM t").unwrap();
    let mut rows_a = a.query(&stmt, &[]).unwrap();
    let mut rows_b = b.query(&stmt, &[]).unwrap();
    a.close();
    drop(b);
    for _ in 0..2 {
        assert_eq!(
            rows_b.next().unwrap().unwrap(),
            [Value::Int(17), Value::Int(0)]
        );
        assert_eq!(
            rows_a.next().unwrap().unwrap(),
            [Value::Int(42), Value::Int(0)]
        );
    }
    let mut w = db.session(opts(99)).unwrap();
    let mut w = w.begin(jed::AccessMode::ReadWrite).unwrap();
    assert_eq!(
        w.query("SELECT first_id()", ())
            .unwrap()
            .next()
            .unwrap()
            .unwrap(),
        [Value::Int(99)]
    );
    assert_eq!(
        db.query(&stmt, &[]).unwrap().next().unwrap().unwrap(),
        [Value::Null, Value::Null],
    );
}

#[test]
fn explicit_close_releases_the_sessions_reference() {
    let db = database(Environment::builder().build());
    let key = SessionKey::new();
    let data = Arc::new(42);
    let weak = Arc::downgrade(&data);
    let mut session = db
        .session(SessionOptions {
            bindings: SessionBindings::new([key.bind(data)]).unwrap(),
            ..Default::default()
        })
        .unwrap();
    assert!(weak.upgrade().is_some());
    session.close();
    assert!(weak.upgrade().is_none());
}

#[test]
fn lazy_initialization_is_per_session_even_for_frozen_cursors() {
    let calls = Arc::new(AtomicI64::new(0));
    let n = calls.clone();
    let key = SessionKey::with_initializer(move || {
        n.fetch_add(1, Ordering::Relaxed);
        AtomicI64::new(0)
    });
    let kernel_key = key.clone();
    let f = HostFunction::new("sequence_id", Vec::<&str>::new(), "i64", move |ctx, _| {
        let value = kernel_key.get(ctx)?.unwrap();
        Ok(Value::Int(value.fetch_add(1, Ordering::Relaxed)))
    })
    .volatility(Volatility::Volatile);
    let db = database(Environment::builder().register_function(f).unwrap().build());
    db.execute("CREATE TABLE t (id i64 PRIMARY KEY)", &[])
        .unwrap();
    db.execute("INSERT INTO t VALUES (1), (2)", &[]).unwrap();
    let opts = SessionOptions::default();
    let mut s = db.session(opts.clone()).unwrap();
    let mut other = db.session(opts).unwrap();
    let mut cursor = s.query("SELECT sequence_id() FROM t", &[]).unwrap();
    assert_eq!(calls.load(Ordering::Relaxed), 0);
    assert_eq!(cursor.next().unwrap().unwrap(), [Value::Int(0)]);
    assert_eq!(cursor.next().unwrap().unwrap(), [Value::Int(1)]);
    drop(cursor);
    s.execute("BEGIN", &[]).unwrap();
    assert_eq!(row(&mut s, "SELECT sequence_id()"), [Value::Int(2)]);
    s.execute("ROLLBACK", &[]).unwrap();
    assert_eq!(row(&mut s, "SELECT sequence_id()"), [Value::Int(3)]);
    assert_eq!(row(&mut other, "SELECT sequence_id()"), [Value::Int(0)]);
    let mut explicit = db
        .session(SessionOptions {
            bindings: SessionBindings::new([key.bind(AtomicI64::new(80))]).unwrap(),
            ..Default::default()
        })
        .unwrap();
    assert_eq!(row(&mut explicit, "SELECT sequence_id()"), [Value::Int(80)]);
    assert_eq!(calls.load(Ordering::Relaxed), 2);
}

#[test]
fn forbidden_reads_fail_even_when_ignored_and_never_initialize() {
    let key = SessionKey::<i64>::with_initializer(|| panic!("initializer must not run"));
    let imm = key.clone();
    let prepare = key.clone();
    let f = HostFunction::new("imm", Vec::<&str>::new(), "i64", move |ctx, _| {
        let _ = imm.get(ctx);
        Ok(Value::Int(1))
    })
    .volatility(Volatility::Immutable);
    let prepared = reader("prepared", SessionKey::new()).prepare(Box::new(move |ctx| {
        let _ = prepare.get(ctx);
        Ok(None)
    }));
    let ty = HostType::new_int(
        "probe",
        "test/probe",
        HostIntClass::Int64,
        |_| Ok(1),
        |v| v.to_string(),
    )
    .with_int_session_input(move |ctx, _| {
        let _ = key.get(ctx);
        Ok(1)
    });
    let db = database(
        Environment::builder()
            .register_function(f)
            .unwrap()
            .register_function(prepared)
            .unwrap()
            .register_type(ty)
            .unwrap()
            .build(),
    );
    for (sql, code) in [
        ("SELECT imm()", "38004"),
        ("SELECT prepared()", "0A000"),
        ("SELECT 'x'::probe", "0A000"),
    ] {
        let e = db.execute(sql, &[]).unwrap_err();
        assert_eq!(e.code(), code, "{sql}: {}", e.message());
        assert!(e.message().contains("session bindings"), "{}", e.message());
    }
}

#[test]
fn speculative_batch_defers_first_read_to_replay() {
    let key = SessionKey::with_initializer(|| 7_i64);
    let abandoned = Arc::new(AtomicI64::new(0));
    let n = abandoned.clone();
    let f = HostFunction::batched(
        "lookup_id",
        vec!["i64"],
        "i64",
        Box::new(move |ctx, args, out| {
            let value = key
                .get(ctx)
                .inspect_err(|_| {
                    n.fetch_add(1, Ordering::Relaxed);
                })?
                .unwrap();
            out.extend(args[0].iter().map(|_| Value::Int(*value)));
            Ok(())
        }),
    )
    .volatility(Volatility::Stable);
    let db = database(Environment::builder().register_function(f).unwrap().build());
    let mut s = db.session(SessionOptions::default()).unwrap();
    s.execute("CREATE TABLE t (id i64 PRIMARY KEY)", &[])
        .unwrap();
    s.execute(
        "INSERT INTO t SELECT g FROM generate_series(1, 200) AS g",
        &[],
    )
    .unwrap();
    for _ in 0..2 {
        let mut rows = s.query("SELECT lookup_id(id) FROM t", &[]).unwrap();
        assert_eq!(rows.next().unwrap().unwrap(), [Value::Int(7)]);
        assert_eq!(abandoned.load(Ordering::Relaxed), 1);
    }
}
