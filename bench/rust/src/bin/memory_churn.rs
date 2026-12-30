//! The shared driver supplies the SQL and compares timings and storage across cores.
use jed::{Database, MemoryOptions};
use std::time::Instant;

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let args: Vec<_> = std::env::args().collect();
    let rounds: usize = args[1].parse()?;
    let commits: usize = args[2].parse()?;
    let verify = &args[3];
    let kinds: usize = args[4].parse()?;
    let (churn, setup) = (&args[5..5 + kinds], &args[5 + kinds..]);
    for _ in 0..rounds {
        let db = Database::create_memory(MemoryOptions::default())?;
        for sql in setup {
            db.execute(sql, &[])?;
        }
        let loaded = db.storage_bytes("main")?;
        let statements: Vec<String> =
            (0..commits).map(|i| churn[i % kinds].replace("{i}", &i.to_string())).collect();
        let start = Instant::now();
        for sql in &statements {
            db.execute(sql, &[])?;
        }
        let elapsed = start.elapsed();
        let churned = db.storage_bytes("main")?;
        let mut result = String::new();
        for row in db.query(verify, &[])? {
            result = row?[0].render();
        }
        db.close()?;
        println!("{} {loaded} {churned} {result}", elapsed.as_nanos());
    }
    Ok(())
}
