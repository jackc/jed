use jed::{
    ArrayVal, Database, Environment, HostFunction, HostGistOpclass, HostGistOperator,
    HostGistOrder, HostGistPredicate, HostOperator, MemoryOptions, Value, Volatility,
};
use std::sync::Arc;

// This illustrative distance counts mismatched bytes in the encoded addresses.
// Only the known prefix can contribute to a subtree's lower bound.
fn prefix_differences(prefix: &[u8], query: &[u8]) -> usize {
    prefix
        .iter()
        .enumerate()
        .filter(|&(i, b)| query.get(i) != Some(b))
        .count()
}

fn main() -> Result<(), Box<dyn std::error::Error>> {
    // jed::hostext::inet::register adds PostgreSQL's inet and cidr as HOST TYPES: each is a text
    // input and output registered on the EnvironmentBuilder, plus functions (masklen, network, ...),
    // casts, operator overloads (<< <<= >> >>= &&) and the inet_ops GiST operator class. It uses only
    // the public host-type API (register_type, register_function, register_cast, register_operator,
    // register_gist_opclass), so it doubles as a template for your own types.
    let builder = jed::hostext::inet::register(Environment::builder())?;
    // Register distance, equality and inet_same_family in the type owner's component.
    // Each leaf holds the address body. A subtree keeps the common prefix of its addresses.
    let env = builder
        .component(jed::hostext::inet::COMPONENT_ID, |b| {
            let family = HostOperator::new("~", "inet_same_family", "inet", "inet").commutator("~");
            let b = b.register_operator(family)?;
            // Keep addresses in the gateway's family. The first byte identifies IPv4 or IPv6.
            let peers = HostFunction::new(
                "gateway_peers",
                vec!["inet", "inet[]"],
                "inet[]",
                |_, args| {
                    let family = args[0].host_body().unwrap()[0];
                    let Value::Array(candidates) = &args[1] else {
                        unreachable!()
                    };
                    let matches = candidates
                        .elements
                        .iter()
                        .filter(|addr| addr.host_body().is_some_and(|body| body[0] == family))
                        .cloned()
                        .collect();
                    Ok(Value::Array(ArrayVal::one_dim(matches)))
                },
            )
            .volatility(Volatility::Immutable);
            let b = b
                .register_function(peers)?
                .register_operator(HostOperator::new("->", "gateway_peers", "inet", "inet[]"))?;
            let distance = HostFunction::new(
                "gateway_distance",
                vec!["inet", "inet"],
                "f64",
                |_, args| {
                    let a = args[0].host_body().unwrap();
                    let q = args[1].host_body().unwrap();
                    let n = prefix_differences(a, q) + q.len().saturating_sub(a.len());
                    Ok(Value::Float64(n as f64))
                },
            )
            .strict(true)
            .volatility(Volatility::Immutable)
            .traps(false);
            let op = HostOperator::new("<->", "gateway_distance", "inet", "inet").commutator("<->");
            let b = b.register_function(distance)?.register_operator(op)?;
            b.register_named_gist_opclass(
                "inet",
                HostGistOpclass {
                    name: "gateway_eq_ops".into(),
                    operators: vec![HostGistOperator {
                        symbol: "=".into(),
                        right: "inet".into(),
                    }],
                    ordering: vec![HostGistOrder {
                        symbol: "<->".into(),
                        right: "inet".into(),
                        prepare: Arc::new(|query| {
                            let q = query.host_body()?.to_vec();
                            Some(Box::new(move |bound| prefix_differences(bound, &q) as f64))
                        }),
                    }],
                    predicate_bounds: vec![HostGistPredicate {
                        name: "inet_same_family".into(),
                        args: vec!["inet".into(), "inet".into()],
                        indexed_args: vec![0, 1],
                        prepare: Arc::new(|_, args| {
                            let family = args[0].host_body()?[0];
                            Some(Box::new(move |bound| {
                                bound.is_empty() || bound[0] == family
                            }))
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
                        query
                            .host_body()
                            .is_some_and(|body| body.starts_with(bound))
                    })),
                    component_id: String::new(),
                    version: 0,
                },
            )
        })?
        .build();

    let db = Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })?;
    db.execute_script(&std::fs::read_to_string("issue-tracker.sql")?)?;

    db.execute("CREATE TABLE team_route (id i64 PRIMARY KEY REFERENCES teams(id), net cidr NOT NULL, gateway inet)", &[])?;
    db.execute(
        "INSERT INTO team_route VALUES
            (1, '10.0.0.0/8', '10.0.0.1'),
            (2, '10.1.0.0/16', '10.1.0.1'),
            (3, '10.1.2.0/24', '10.1.2.1'),
            (4, '0.0.0.0/0', '192.168.0.1')",
        &[],
    )?;

    // inet_ops is the default. Select the equality class explicitly for gateway.
    db.execute(
        "CREATE INDEX route_net ON team_route USING gist (net inet_ops)",
        &[],
    )?;
    db.execute(
        "CREATE INDEX route_gateway ON team_route USING gist (gateway gateway_eq_ops)",
        &[],
    )?;
    db.execute(
        "CREATE INDEX route_prefix ON team_route USING gist (masklen(net))",
        &[],
    )?;

    // A clean report can still list indexes that the host could not check.
    let report = db.integrity_check("main", &Default::default())?;
    assert!(report.ok() && report.skipped.is_empty());

    // The -> result is an inet[] so we can take the first matching address.
    let sql = "SELECT host((gateway -> '{::1,NULL,10.1.0.1}'::inet[])[1]) AS peer FROM team_route WHERE id = 1";
    let peer: Option<String> = db.query_row(sql, (), |row| row.get(0))?;
    assert_eq!(peer.as_deref(), Some("10.1.0.1"));

    // GiST checks the exact distance before returning the nearest gateway.
    let sql = "SELECT id FROM team_route ORDER BY gateway <-> '10.1.0.1'::inet, id LIMIT 1";
    let nearest: Option<i32> = db.query_row(sql, (), |row| row.get(0))?;
    assert_eq!(nearest, Some(2));

    // For a table of destinations, probe route_net once per outer row with
    // SELECT d.addr, r.net FROM destinations d LEFT JOIN team_route r ON d.addr <<= r.net
    // The declared commutator lets the index on the right serve this predicate.

    // Longest-prefix match: the routes whose network contains the address, most specific first.
    // `net >>= $1` is a host operator; the index bounds the scan. A text parameter goes through the
    // type's input (a Value::host("inet", body) binds directly).
    let sql = "SELECT net, gateway FROM team_route WHERE net >>= $1 ORDER BY masklen(net) DESC";
    for row in db.query(sql, &[Value::Text("10.1.2.77".to_string())])? {
        let row = row?;
        // 10.1.2.0/24 via 10.1.2.1, 10.1.0.0/16 via 10.1.0.1, 10.0.0.0/8 via 10.0.0.1, 0.0.0.0/0 via 192.168.0.1
        println!("{} via {}", row[0].render(), row[1].render());
    }

    Ok(())
}
