//! First-answer API timings for mise run bench:first_use.
use jed::{Database, PreparedStatement, Session, SessionOptions, Value};
use jed_bench::{BoxResult, Checksum};
use std::time::Instant;

fn run(
    s: &mut Session,
    reuse: Option<PreparedStatement>,
    sql: &str,
) -> BoxResult<PreparedStatement> {
    let start = Instant::now();
    let stmt = match reuse {
        Some(stmt) => stmt,
        None => s.prepare(sql)?,
    };
    let prepared = Instant::now();
    let mut rows = s.query(&stmt, &[])?;
    let cursor = Instant::now();
    let mut sum = Checksum::new();
    let mut n = 0;
    for row in rows.by_ref() {
        n += 1;
        for v in row? {
            match v {
                Value::Null => sum.null(),
                Value::Int(x) => sum.int(x),
                Value::Text(t) => sum.text(&t),
                _ => return Err("unexpected result type".into()),
            }
        }
        sum.end_row();
    }
    let drain = cursor.elapsed();
    print!(
        "\t{}\t{}\t{}\t{n}\t{}\t{}",
        (prepared - start).as_nanos(),
        (cursor - prepared).as_nanos(),
        drain.as_nanos(),
        sum.hex(),
        rows.cost()
    );
    drop(rows);
    Ok(stmt)
}

fn main() -> BoxResult<()> {
    let args: Vec<_> = std::env::args().collect();
    let sql = &args[2];
    let max_cost = std::env::var("MAX_COST")?.parse()?;
    let lifetime_max_cost = std::env::var("LIFETIME_MAX_COST")?.parse()?;
    let max_query_memory_bytes = std::env::var("MAX_QUERY_MEMORY_BYTES")?.parse()?;
    for _ in 0..args[3].parse::<usize>()? {
        let start = Instant::now();
        let db = Database::open(&args[1])?;
        let opened = Instant::now();
        let mut s = db
            .session(SessionOptions {
                max_cost: jed::Limit::At(max_cost),
                lifetime_max_cost: jed::Limit::At(lifetime_max_cost),
                max_query_memory_bytes: jed::Limit::At(max_query_memory_bytes),
                ..Default::default()
            })
            .unwrap();
        print!(
            "{}\t{}",
            (opened - start).as_nanos(),
            opened.elapsed().as_nanos()
        );
        let stmt = run(&mut s, None, sql)?;
        run(&mut s, Some(stmt), sql)?;
        run(&mut s, None, sql)?;
        println!();
    }
    Ok(())
}
