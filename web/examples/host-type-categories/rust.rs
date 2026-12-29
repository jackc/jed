use jed::{
    CastContext, Database, Environment, Error, HostCast, HostFunction, HostType, MemoryOptions,
    SqlState, Value, Volatility,
};

fn main() -> Result<(), Box<dyn std::error::Error>> {
    // slug is a URL slug: lowercase ASCII letters, digits and hyphens. It is a string type (category
    // S, as text is), and an implicit cast to text lets it sit beside text in COALESCE, CASE and
    // UNION and fill a built-in function's text argument.
    let slug = HostType::new(
        "slug",
        "example.com/slug",
        |text: &str| {
            if !text
                .bytes()
                .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == b'-')
            {
                return Err(Error::new(
                    SqlState::InvalidTextRepresentation,
                    format!("invalid slug: {text}"),
                ));
            }
            Ok(text.as_bytes().to_vec())
        },
        |body: &[u8]| String::from_utf8_lossy(body).into_owned(),
    )
    .with_category('S');
    let slug_text = HostFunction::new("slug_text", vec!["slug"], "text", |_ctx, args: &[Value]| {
        let body = args[0].host_body().unwrap_or_default();
        Ok(Value::Text(String::from_utf8_lossy(body).into_owned()))
    })
    .volatility(Volatility::Immutable);
    let env = Environment::builder()
        .register_type(slug)?
        .register_function(slug_text)?
        .register_cast(HostCast::new(
            "slug",
            "text",
            "slug_text",
            CastContext::Implicit,
        ))?
        .build();

    let db = Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })?;
    db.execute_script(&std::fs::read_to_string("issue-tracker.sql")?)?;

    db.execute("CREATE TABLE project_page (id i64 PRIMARY KEY REFERENCES projects(id), slug slug, title text NOT NULL)", &[])?;
    db.execute(
        "INSERT INTO project_page VALUES (1, 'getting-started', 'Getting Started'), (2, NULL, 'Drafts')",
        &[],
    )?;
    // COALESCE(slug, title) is text: slug is not its category's preferred type and casts implicitly
    // to text, as varchar does in PostgreSQL. length(slug) reads the slug through the same cast.
    for row in db.query(
        "SELECT COALESCE(slug, title), length(slug) FROM project_page ORDER BY id",
        &[],
    )? {
        let row = row?;
        println!("{} {}", row[0].render(), row[1].render()); // getting-started 15, then Drafts NULL
    }

    Ok(())
}
