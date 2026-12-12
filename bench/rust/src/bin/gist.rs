//! The shared driver supplies the SQL, checks the images and compares timings.
use jed::{Database, Locking, MemoryOptions, OpenOptions};
use std::time::Instant;

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let args: Vec<_> = std::env::args().collect();
    let path = &args[1];
    let rounds: usize = args[2].parse()?;
    let (probe, unrelated, edit, verify) = (&args[3], &args[4], &args[5], &args[6]);
    let seed = Database::create_memory(MemoryOptions::default())?;
    for sql in &args[7..] {
        seed.execute(sql, &[])?;
    }
    let image = seed.serialize("main")?;
    seed.close()?;
    let open = || {
        Database::open_with_options(
            path,
            OpenOptions {
                locking: Locking::None,
                skip_fsync: true,
                ..Default::default()
            },
        )
    };
    for _ in 0..rounds {
        std::fs::write(path, &image)?;
        let start = Instant::now();
        let db = open()?;
        let opened = start.elapsed();
        let mut result = Vec::new();
        for row in db.query(probe, &[])? {
            result.push(row?[0].render());
        }
        let elapsed = start.elapsed();
        let start = Instant::now();
        db.execute(unrelated, &[])?;
        let write = start.elapsed();
        db.close()?;
        let start = Instant::now();
        let db = open()?;
        let reopen = start.elapsed();
        let start = Instant::now();
        db.execute(edit, &[])?;
        let update = start.elapsed();
        db.close()?;
        let db = open()?;
        for row in db.query(verify, &[])? {
            result.push(row?[0].render());
        }
        db.close()?;
        println!(
            "{} {} {} {} {} {}",
            opened.as_nanos(),
            elapsed.as_nanos(),
            write.as_nanos(),
            reopen.as_nanos(),
            update.as_nanos(),
            result.join(",")
        );
    }
    Ok(())
}
