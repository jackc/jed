use jed::{Database, Environment, HostGistOpclass, HostGistOperator, HostGistPredicate, MemoryOptions, Value};
use std::sync::Arc;

fn main() -> jed::Result<()> {
    // jed::hostext::inet::register adds PostgreSQL's inet and cidr as HOST TYPES: each is a text
    // input and output registered on the EnvironmentBuilder, plus functions (masklen, network, ...),
    // casts, operator overloads (<< <<= >> >>= &&) and the inet_ops GiST operator class. It uses only
    // the public host-type API (register_type, register_function, register_cast, register_operator,
    // register_gist_opclass), so it doubles as a template for your own types.
    let builder = jed::hostext::inet::register(Environment::builder())?;
    // Support equality and inet_same_family in the type owner's component. Each leaf holds
    // the address body. A subtree keeps the common prefix of its addresses.
    let env = builder.component(jed::hostext::inet::COMPONENT_ID, |b| {
        b.register_named_gist_opclass("inet", HostGistOpclass {
            name: "gateway_eq_ops".into(),
            operators: vec![HostGistOperator { symbol: "=".into(), right: "inet".into() }],
            predicate_bounds: vec![HostGistPredicate {
                name: "inet_same_family".into(),
                args: vec!["inet".into(), "inet".into()],
                indexed_args: vec![0, 1],
                prepare: Arc::new(|_, args| {
                    let family = args[0].host_body()?[0];
                    Some(Box::new(move |bound| bound.is_empty() || bound[0] == family))
                }),
            }],
            leaf_key: None,
            // Merging a prefix with any address below it keeps that prefix.
            canonical_union: true,
            union: Some(Arc::new(|a, b| {
                let n = a.iter().zip(b).take_while(|(x, y)| x == y).count();
                a[..n].to_vec()
            })),
            consistent: Some(Arc::new(|bound, _, query| {
                query.host_body().is_some_and(|body| body.starts_with(bound))
            })),
            component_id: String::new(),
            version: 0,
        })
    })?.build();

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

    // inet_ops is the default. Select the equality class explicitly for gateway.
    db.execute("CREATE INDEX route_net ON route USING gist (net inet_ops)", &[])?;
    db.execute("CREATE INDEX route_gateway ON route USING gist (gateway gateway_eq_ops)", &[])?;
    db.execute("CREATE INDEX route_prefix ON route USING gist (masklen(net))", &[])?;

    // For a table of destinations, probe route_net once per outer row with
    // SELECT d.addr, r.net FROM destinations d LEFT JOIN route r ON d.addr <<= r.net
    // The declared commutator lets the index on the right serve this predicate.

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
