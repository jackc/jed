//! The shared driver supplies the SQL, checks the images and compares timings.
use jed::{Database, Locking, MemoryOptions, OpenOptions};
use std::time::Instant;

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let args: Vec<_> = std::env::args().collect();
    let path = &args[1];
    let rounds: usize = args[2].parse()?;
    let probe = &args[3];
    let seed = Database::create_memory(MemoryOptions::default())?;
    for sql in &args[4..] {
        seed.execute(sql, &[])?;
    }
    let image = seed.serialize("main")?;
    seed.close()?;
    for _ in 0..rounds {
        std::fs::write(path, &image)?;
        let start = Instant::now();
        let db = Database::open_with_options(
            path,
            OpenOptions {
                locking: Locking::None,
                skip_fsync: true,
                ..Default::default()
            },
        )?;
        let opened = start.elapsed();
        let mut result = Vec::new();
        for row in db.query(probe, &[])? {
            result.push(row?[0].render());
        }
        let elapsed = start.elapsed();
        db.close()?;
        println!(
            "{} {} {}",
            opened.as_nanos(),
            elapsed.as_nanos(),
            result.join(",")
        );
    }
    Ok(())
}
