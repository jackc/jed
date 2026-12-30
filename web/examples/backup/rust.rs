use jed::{BackupForm, Database};

fn main() -> jed::Result<()> {
    let db = Database::open("tracker.jed")?;

    // The database stays in use while the backup runs. The copy holds what was committed when the
    // backup began. The destination must not exist yet.
    db.backup("tracker-backup.jed", BackupForm::PageIdentical)?;

    // The compacted form leaves out free pages, so it is the smallest file.
    db.backup("tracker-small.jed", BackupForm::Compacted)?;

    // A backup is an ordinary database file.
    let copy = Database::open("tracker-backup.jed")?;
    for row in copy.query("SELECT count(*) FROM issues", &[])? {
        println!("backed up {} issues", row?[0].render());
    }
    copy.close()?;
    db.close()
}
