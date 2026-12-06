use jed::{Database, Environment, MemoryOptions, Value};

fn main() -> jed::Result<()> {
    // jed::hostext::inet::register adds PostgreSQL's inet and cidr as HOST TYPES: each is a text
    // input and output registered on the EnvironmentBuilder, plus functions (masklen, network, ...),
    // casts, operator overloads (<< <<= >> >>= &&) and the inet_ops GiST operator class. It uses only
    // the public host-type API (register_type, register_function, register_cast, register_operator,
    // register_gist_opclass), so it doubles as a template for your own types.
    let env = jed::hostext::inet::register(Environment::builder())?.build();

    let db = Database::create_memory(MemoryOptions { environment: env, ..Default::default() })?;

    db.execute("CREATE TABLE route (id i32 PRIMARY KEY, net cidr NOT NULL, gateway inet)", &[])?;
    db.execute(
        "INSERT INTO route VALUES
            (1, '10.0.0.0/8', '10.0.0.1'),
            (2, '10.1.0.0/16', '10.1.0.1'),
            (3, '10.1.2.0/24', '10.1.2.1'),
            (4, '0.0.0.0/0', '192.168.0.1')",
        &[],
    )?;

    // A GiST index over the host type: the opclass name is optional in jed (inet_ops is the type's
    // registered opclass) and accepted for PostgreSQL compatibility.
    db.execute("CREATE INDEX route_net ON route USING gist (net inet_ops)", &[])?;

    // Longest-prefix match: the routes whose network contains the address, most specific first.
    // `net >>= $1` is a host operator; the index bounds the scan. A text parameter goes through the
    // type's input (a Value::host("inet", body) binds directly).
    let sql = "SELECT net, gateway FROM route WHERE net >>= $1 ORDER BY masklen(net) DESC";
    for row in db.query(sql, &[Value::Text("10.1.2.77".to_string())])? {
        let row = row?;
        // 10.1.2.0/24 via 10.1.2.1, 10.1.0.0/16 via 10.1.0.1, 10.0.0.0/8 via 10.0.0.1, 0.0.0.0/0 via 192.168.0.1
        println!("{} via {}", row[0].render(), row[1].render());
    }

    Ok(())
}
