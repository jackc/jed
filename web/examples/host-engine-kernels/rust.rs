use jed::{
    Database, EngineError, Environment, HostFunction, HostIntClass, HostOperator, HostType,
    MemoryOptions, SqlState,
};

fn main() -> jed::Result<()> {
    // money is an amount written "$12.34", held as its cents. It claims the int64 layout class, so
    // jed's own int64 kernels can compute over it.
    let money = HostType::new_int(
        "money",
        "example.com/money",
        HostIntClass::Int64,
        |text: &str| {
            let invalid = || EngineError::new(SqlState::InvalidTextRepresentation, format!("invalid money: {text}"));
            let (whole, frac) = text
                .strip_prefix('$')
                .and_then(|s| s.split_once('.'))
                .ok_or_else(invalid)?;
            if frac.len() != 2 {
                return Err(invalid());
            }
            let w: i64 = whole.parse().map_err(|_| invalid())?;
            let f: i64 = frac.parse().map_err(|_| invalid())?;
            Ok(w * 100 + f)
        },
        |v: i64| format!("${}.{:02}", v / 100, v % 100),
    );

    let env = Environment::builder()
        .register_type(money)?
        // money_add names the engine kernel int64_add instead of supplying a callback: a call is
        // evaluated exactly as `i64 + i64` is, at the same cost, and returns a money — overflow is
        // "value out of range for type money". It takes the kernel's facts (immutable, strict, may
        // trap). The operator `money + money` is bound to it as any host operator is.
        .register_function(
            HostFunction::engine_kernel("money_add", vec!["money", "money"], "money", "int64_add")
                .component_id("example.com/money/money_add"),
        )?
        .register_operator(HostOperator::new("+", "money_add", "money", "money").commutator("+"))?
        // A text kernel, reused under a name of your own.
        .register_function(HostFunction::engine_kernel("shout", vec!["text"], "text", "text_upper"))?
        .build();

    // The kernels a function may name, with their contracts.
    for k in jed::engine_kernels() {
        if k.name == "int64_add" {
            // int64_add ["int16", "int32", "int64"] ["i16", "i32", "i64"] cost 1
            println!("{} {:?} {:?} cost {}", k.name, k.args[0].classes, k.args[0].types, k.cost);
        }
    }

    let db = Database::create_memory(MemoryOptions { environment: env, ..Default::default() })?;

    db.execute("CREATE TABLE line (id i32 PRIMARY KEY, item text, price money, tax money)", &[])?;
    db.execute("INSERT INTO line VALUES (1, 'mug', '$12.50', '$1.00'), (2, 'pen', '$1.50', NULL)", &[])?;

    for row in db.query("SELECT shout(item), price + tax FROM line ORDER BY id", &[])? {
        let row = row?;
        // MUG $13.50, PEN NULL
        println!("{} {}", row[0].render(), row[1].render());
    }
    Ok(())
}
