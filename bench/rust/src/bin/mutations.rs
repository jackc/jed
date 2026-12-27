//! Durable mutation worker. The controller replaces the closed file between requests.
use jed::{Database, SessionOptions, Value};
use jed_bench::BoxResult;
use std::io::{self, BufRead, Write};
use std::time::Instant;

fn main() -> BoxResult<()> {
    let path = std::env::args().nth(1).ok_or("missing database path")?;
    let limits = SessionOptions {
        max_cost: std::env::var("MAX_COST")?.parse()?,
        lifetime_max_cost: std::env::var("LIFETIME_MAX_COST")?.parse()?,
        max_query_memory_bytes: std::env::var("MAX_QUERY_MEMORY_BYTES")?.parse()?,
        ..Default::default()
    };
    if limits.max_cost <= 0 || limits.lifetime_max_cost <= 0 || limits.max_query_memory_bytes <= 0 {
        return Err("missing mutation benchmark limits".into());
    }
    for line in io::stdin().lock().lines() {
        let line = line?;
        let (arg, sql) = line.split_once('\t').ok_or("missing SQL")?;
        let args = if arg.is_empty() {
            vec![]
        } else {
            vec![Value::Int(arg.parse()?)]
        };
        let db = Database::open(&path)?;
        let mut s = db.session(limits.clone());
        s.execute("UPDATE maintenance_marker SET v = 1 WHERE id = 1", &[])?;
        let stmt = s.prepare(sql)?;
        s.execute("BEGIN", &[])?;
        s.execute_prepared(&stmt, &args)?;
        s.execute("ROLLBACK", &[])?;

        let start = Instant::now();
        s.execute("BEGIN", &[])?;
        let before = s.lifetime_cost();
        let begun = Instant::now();
        let rows = s.execute_prepared(&stmt, &args)?;
        let executed = Instant::now();
        let cost = s.lifetime_cost() - before;
        s.execute("COMMIT", &[])?;
        let committed = Instant::now();

        drop(stmt);
        drop(s);
        db.close()?;
        println!(
            "{} {} {} {rows} {cost}",
            (begun - start).as_nanos(),
            (executed - begun).as_nanos(),
            (committed - executed).as_nanos()
        );
        io::stdout().flush()?;
    }
    Ok(())
}
