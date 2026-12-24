use jed::{CreateOptions, Database};

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let seed = std::fs::read_to_string("issue-tracker.sql")?;

    // create makes a new file. Use open for an existing file, or
    // create_memory for a transient database.
    let db = Database::create("tracker.jed", CreateOptions::default())?;
    db.execute_script(&seed)?;

    // Count matching issues, keeping projects that have no open issues.
    let dashboard = "SELECT p.project_name, count(i.id) AS open_count
        FROM projects AS p
        LEFT JOIN issues AS i ON i.project_id = p.id AND i.status = 1
        GROUP BY p.id, p.project_name
        ORDER BY open_count DESC, p.id";
    for row in db.query(dashboard, &[])? {
        let row = row?;
        println!("{}: {}", row[0].render(), row[1].render());
    }
    Ok(())
}
