use jed::{
    Database, Environment, HostFunction, OpenOptions, ScalarType, SessionBindings, SessionKey,
    SessionOptions, Value, Volatility,
};

// A function captures its key once and reads the executing session on every call.
fn reader(name: &str, key: SessionKey<i64>) -> HostFunction {
    HostFunction::new(
        name,
        Vec::<ScalarType>::new(),
        ScalarType::Int64,
        move |ctx, _| Ok(key.get(ctx)?.map_or(Value::Null, |n| Value::Int(*n))),
    )
    .volatility(Volatility::Stable)
}

fn main() -> jed::Result<()> {
    let project = SessionKey::<i64>::new();
    let days = SessionKey::with_initializer(|| 30_i64);
    let environment = Environment::builder()
        .register_function(reader("current_project_id", project.clone()))?
        .register_function(reader("retention_days", days.clone()))?
        .build();
    let db = Database::open_with_options(
        "tracker.jed",
        OpenOptions {
            environment,
            ..Default::default()
        },
    )?;

    let stmt = db.prepare(
        "SELECT project_name, retention_days(), timestamptz '2024-01-15 12:00:00+00'
         FROM projects WHERE id = current_project_id()",
    )?;
    for bindings in [
        SessionBindings::new([project.bind(2)])?, // first read initializes 30 days
        SessionBindings::new([project.bind(7), days.bind(90)])?, // skips the initializer
    ] {
        let mut s = db.session(SessionOptions {
            bindings,
            time_zone: "+05:00".into(),
            ..Default::default()
        })?;
        let row = s.query(&stmt, &[])?.next().unwrap()?;
        println!(
            "{}, keep {} days at {}",
            row[0].render(),
            row[1].render(),
            s.render(&row[2])?
        );
    }
    Ok(())
}
