//! Compile against the public crate, including the default feature set.
use jed::{
    AccessMode::{ReadOnly, ReadWrite},
    Array, CancellationToken, Database, Decimal, Error, FromValue, HostFunction, Interval, Limit,
    SessionOptions, SqlState, Transaction, Value, params_from_iter,
};

#[test]
fn public_types() -> jed::Result<()> {
    fn shared<T: Send + Sync + 'static>() {}
    shared::<Database>();
    shared::<Error>();
    shared::<jed::Row>();
    let state: SqlState = "23505".parse()?;
    assert_eq!(state.to_string(), "23505");
    assert_eq!("3.00".parse::<Decimal>()?, Decimal::from(3));
    assert!(Decimal::from(4) > Decimal::from(3));
    let _double = HostFunction::new(
        "double",
        [jed::ScalarType::Int64],
        jed::ScalarType::Int64,
        |_ctx, args| Ok(Value::Int(i64::from_value(&args[0])? * 2)),
    );
    Ok(())
}

#[test]
fn prepared_stream_and_early_exit() -> jed::Result<()> {
    let db = Database::default();
    db.execute_script("CREATE TABLE t (id i32 PRIMARY KEY); INSERT INTO t VALUES (1),(2)")?;
    let stmt = db.prepare("SELECT id, $1 / (id - 2) AS n FROM t")?;
    let row = db.query_row(&stmt, (1,), |r| r.get::<i64>("n"))?;
    assert_eq!(row, Some(-1));
    let mut rows = db.query(&stmt, &[Value::from(1)])?;
    let first = rows.next().unwrap()?;
    assert_eq!(first.get::<i32>(0)?, 1);
    assert_eq!(first[1], Value::Int(-1));
    assert_eq!(rows.next().unwrap().unwrap_err().code(), "22012");
    let mut raw = db.query(&stmt, (1,))?;
    assert_eq!(raw.values().next().unwrap()?, first.into_values());
    assert_eq!(raw.next().unwrap().unwrap_err().code(), "22012");
    assert!(raw.values().next().is_none());
    assert_eq!(raw.cost(), rows.cost());
    let sql = String::from("SELECT $1::i64");
    assert_eq!(
        db.query_map(&sql, params_from_iter(&[42]), |r| r.get::<i64>(0))?,
        [42]
    );
    // Returning just the first row must still complete the entire write.
    assert!(
        db.query_row("DELETE FROM t RETURNING id", (), |r| r.get::<i32>(0))?
            .is_some()
    );
    assert_eq!(db.execute("DELETE FROM t", &[])?, 0);
    Ok(())
}

#[test]
fn guards_and_session_recovery() -> jed::Result<()> {
    let db = Database::default();
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY)", ())?;
    let mut session = db.session(Default::default())?;
    {
        let mut tx = session.begin(ReadWrite)?;
        tx.execute_script("INSERT INTO t VALUES (1)")?;
    }
    assert!(!session.in_transaction());
    let mut tx: Transaction<'static> = db.begin(ReadWrite)?;
    let insert = tx.prepare("INSERT INTO t VALUES ($1)")?;
    tx.execute(&insert, [1])?;
    let err = tx.execute(&insert, [1]).unwrap_err();
    assert_eq!(err.state(), SqlState::UniqueViolation);
    assert_eq!(err.constraint_name(), Some("t_pkey"));
    assert_eq!(err.table_name(), Some("t"));
    assert!(!format!("{err:?}").contains("located"));
    assert_eq!(tx.commit().unwrap_err().code(), "25P02");
    session.execute("BEGIN", ())?;
    session.execute(&insert, [1])?;
    session.execute(&insert, [1]).unwrap_err();
    assert_eq!(session.commit().unwrap_err().code(), "25P02");
    let mut tx = db.begin(ReadOnly)?;
    assert_eq!(
        tx.query_row("SELECT id FROM t", (), |r| r.get::<i32>(0))?,
        None
    );
    let end = tx.prepare("COMMIT")?;
    assert_eq!(tx.execute(&end, ()).unwrap_err().code(), "2D000");
    tx.rollback()?;
    let panic = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
        let _ = session.update::<()>(|_| panic!("rollback"));
    }));
    assert!(panic.is_err());
    session.begin(ReadWrite)?.commit()
}

#[test]
fn session_options_and_cancellation() -> jed::Result<()> {
    let db = Database::default();
    for opts in [
        SessionOptions {
            time_zone: "unknown-zone".into(),
            ..Default::default()
        },
        SessionOptions {
            max_cost: Limit::At(0),
            ..Default::default()
        },
        SessionOptions {
            max_scalar_bytes: Limit::Unlimited,
            ..Default::default()
        },
    ] {
        assert_eq!(db.session(opts).unwrap_err().code(), "22023");
    }
    let token = CancellationToken::new();
    let mut s = db.session(SessionOptions {
        cancel: Some(token.clone()),
        ..Default::default()
    })?;
    s.set_max_cost(Limit::At(1000))?;
    s.set_max_cost(Limit::At(u64::MAX)).unwrap_err();
    assert_eq!(s.max_cost(), Limit::At(1000));
    s.execute_script("CREATE TABLE t (id i32 PRIMARY KEY); INSERT INTO t VALUES (1),(2)")?;
    let stmt = s.prepare("SELECT id FROM t")?;
    let mut rows = s.query(&stmt, ())?;
    s.set_cancellation(None);
    token.cancel();
    assert_eq!(rows.next().unwrap().unwrap_err().code(), "57014");
    assert_eq!(s.query_map(&stmt, (), |r| r.get::<i32>(0))?.len(), 2);
    Ok(())
}

#[test]
fn values_and_causes() -> jed::Result<()> {
    let db = Database::default();
    let span: Interval = "2 days".parse()?;
    let row = db
        .query(
            "SELECT $1::interval, $2::uuid, $3::i64[]",
            (span, [1u8; 16], Array(vec![Some(1), None])),
        )?
        .next()
        .unwrap()?;
    assert_eq!(row.get::<Interval>(0)?, span);
    assert_eq!(row.get::<[u8; 16]>(1)?, [1; 16]);
    assert_eq!(row.get::<Array<Option<i64>>>(2)?.0, [Some(1), None]);
    let err = Database::open(std::path::Path::new(env!("CARGO_TARGET_TMPDIR")).join("absent.jed"))
        .unwrap_err();
    let cause = std::error::Error::source(&err)
        .unwrap()
        .downcast_ref::<std::io::Error>()
        .unwrap();
    assert_eq!(cause.kind(), std::io::ErrorKind::NotFound);
    assert_eq!(err, Error::new(err.state(), err.message()));
    Ok(())
}
