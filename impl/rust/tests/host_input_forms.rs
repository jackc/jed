//! A host type's typmod-aware and session-reading inputs (spec/design/host-types.md §2.5, §5.1;
//! builtin-registration.md §7 step 6c item 6c): the registration surface and the context seams the
//! corpus cannot reach. The SQL behavior is the corpus's (types/host_typmod_input_jed.test,
//! types/host_session_input_jed.test, types/host_codec_timestamp_jed.test). Mirrors
//! impl/go/host_input_forms_test.go.

use jed::value::Value;
use jed::{
    EngineError, Environment, HostContext, HostIntClass, HostType, MemoryOptions, Outcome, Session,
    SessionOptions,
};

fn bin(s: &str) -> jed::Result<Vec<u8>> {
    Ok(s.as_bytes().to_vec())
}

fn bout(b: &[u8]) -> String {
    String::from_utf8_lossy(b).into_owned()
}

fn iin(s: &str) -> jed::Result<i64> {
    Ok(s.parse().unwrap_or_default())
}

fn iout(v: i64) -> String {
    v.to_string()
}

fn tm_in(_: &[i64]) -> jed::Result<i32> {
    Ok(1)
}

fn tm_out(_: i32) -> String {
    "(1)".to_string()
}

fn apply(b: &[u8], _: i32, _: bool) -> jed::Result<Vec<u8>> {
    Ok(b.to_vec())
}

fn int_apply(v: i64, _: i32, _: bool) -> jed::Result<i64> {
    Ok(v)
}

fn tin(s: &str, _: i32) -> jed::Result<Vec<u8>> {
    bin(s)
}

fn itin(s: &str, _: i32) -> jed::Result<i64> {
    iin(s)
}

fn sin(_: &mut HostContext<'_>, s: &str) -> jed::Result<Vec<u8>> {
    bin(s)
}

fn isin(_: &mut HostContext<'_>, s: &str) -> jed::Result<i64> {
    iin(s)
}

fn stin(_: &mut HostContext<'_>, s: &str, _: i32) -> jed::Result<Vec<u8>> {
    bin(s)
}

fn istin(_: &mut HostContext<'_>, s: &str, _: i32) -> jed::Result<i64> {
    iin(s)
}

fn varbytes() -> HostType {
    HostType::new("m", "test/m", bin, bout)
}

fn int(class: HostIntClass) -> HostType {
    HostType::new_int("m", "test/m", class, iin, iout)
}

#[test]
fn host_input_form_registration() {
    let cases = [
        (
            varbytes().with_typmod_input(tin),
            "a typmod input needs a type modifier",
        ),
        (
            int(HostIntClass::Int64).with_int_session_typmod_input(istin),
            "a typmod input needs a type modifier",
        ),
        (
            varbytes()
                .with_typmod(tm_in, tm_out, apply)
                .with_int_typmod_input(itin),
            "with_typmod_input",
        ),
        (
            int(HostIntClass::Int32)
                .with_int_typmod(tm_in, tm_out, int_apply)
                .with_typmod_input(tin),
            "with_int_typmod_input",
        ),
        (
            int(HostIntClass::Int32)
                .with_int_typmod(tm_in, tm_out, int_apply)
                .with_session_typmod_input(stin),
            "with_int_typmod_input",
        ),
        (
            int(HostIntClass::Int32).with_session_input(sin),
            "with_int_session_input",
        ),
        (
            varbytes().with_int_session_input(isin),
            "with_session_input",
        ),
        (
            HostType::new_bool(
                "m",
                "test/m",
                |s: &str| Ok(s == "t"),
                |v: bool| v.to_string(),
            )
            .with_session_input(sin),
            "a bool class takes no session input",
        ),
        (
            HostType::new_codec("m", "test/m", "timestamptz_io").with_int_session_input(isin),
            "takes its input from the codec",
        ),
        (
            HostType::new_codec("m", "test/m", "date_io")
                .with_int_typmod(tm_in, tm_out, int_apply)
                .with_int_typmod_input(itin),
            "takes its input from the codec",
        ),
        (
            HostType::new_codec("m", "test/m", "timestamp_io")
                .with_int_typmod(tm_in, tm_out, int_apply),
            "brings its own type modifier",
        ),
    ];
    for (ty, want) in cases {
        match Environment::builder().register_type(ty) {
            Ok(_) => panic!("registered; want 22023 {want:?}"),
            Err(e) => assert!(
                e.code() == "22023" && e.message().contains(want),
                "got {} {}, want 22023 {want:?}",
                e.code(),
                e.message()
            ),
        }
    }
    // Each form registers on its own class; a session input replaces the constructor's input.
    for ty in [
        varbytes()
            .with_typmod(tm_in, tm_out, apply)
            .with_typmod_input(tin),
        HostType::new_bytes("m", "test/m", 2, bin, bout)
            .with_typmod(tm_in, tm_out, apply)
            .with_session_typmod_input(stin),
        int(HostIntClass::Int16)
            .with_int_typmod(tm_in, tm_out, int_apply)
            .with_int_typmod_input(itin),
        int(HostIntClass::Int64)
            .with_int_typmod(tm_in, tm_out, int_apply)
            .with_int_session_typmod_input(istin),
        varbytes().with_session_input(sin),
        int(HostIntClass::Int32).with_int_session_input(isin),
        HostType::new_codec("m", "test/m", "timestamp_io"),
        HostType::new_codec("m", "test/m", "timestamptz_io"),
    ] {
        if let Err(e) = Environment::builder().register_type(ty) {
            panic!("register: {} {}", e.code(), e.message());
        }
    }
    // The codecs a host may name include the precision codecs, and from 6d time_io (with its stored
    // range) and interval_io (§7 step 6c item 6d); the length codecs and json_io stay unoffered.
    let codecs = jed::engine_codecs();
    for want in [
        "timestamp_io",
        "timestamptz_io",
        "date_io",
        "time_io",
        "interval_io",
    ] {
        assert!(codecs.iter().any(|c| c == want), "{codecs:?} lacks {want}");
    }
    assert!(
        !codecs.iter().any(|c| c == "text_io" || c == "json_io"),
        "{codecs:?} offers a codec 6d does not"
    );
}

/// A varbytes type with a typmod whose session typmod input reads the context by its text: `zone`
/// reads the time-zone offset (rendered after the text), `random` reads the random source, which an
/// input may not (38004), `ignore` reads the random source but drops its error, which still fails
/// the read, and `clock` reads the transaction clock.
fn probe_type() -> HostType {
    let read = |ctx: &mut HostContext<'_>, s: &str, n: i32| -> jed::Result<Vec<u8>> {
        match s {
            "zone" => {
                let off = ctx.time_zone_offset(0)?;
                Ok(format!("z{off}").into_bytes())
            }
            "random" => {
                ctx.random_fill(&mut [0u8; 1])?;
                Ok(Vec::new())
            }
            "ignore" => {
                let _ = ctx.random_fill(&mut [0u8; 1]);
                Ok(b"x".to_vec())
            }
            "clock" => {
                ctx.transaction_time()?;
                Ok(b"c".to_vec())
            }
            _ => Ok(s.as_bytes()[..s.len().min(n as usize)].to_vec()),
        }
    };
    HostType::new("probe", "test/probe", bin, bout)
        .with_typmod(
            |m: &[i64]| Ok(m[0] as i32),
            |n: i32| format!("({n})"),
            |b: &[u8], n: i32, _: bool| Ok(b[..b.len().min(n as usize)].to_vec()),
        )
        .with_session_typmod_input(read)
}

fn text(s: &mut Session, sql: &str) -> String {
    match s.query_outcome(sql, &[]) {
        Ok(Outcome::Query { rows, .. }) => match &rows[0][0] {
            Value::Text(t) => t.clone(),
            v => panic!("{sql}: got {v:?}"),
        },
        Ok(_) => panic!("{sql}: expected rows"),
        Err(e) => panic!("{sql}: {} {}", e.code(), e.message()),
    }
}

fn state_of<T>(r: Result<T, EngineError>) -> String {
    match r {
        Ok(_) => String::new(),
        Err(e) => e.code().to_string(),
    }
}

#[test]
fn host_session_typmod_input() {
    let env = Environment::builder()
        .register_type(probe_type())
        .unwrap()
        .build();
    let db = jed::Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })
    .unwrap();
    let mut s = db.session(SessionOptions::default()).unwrap();
    s.set_time_zone("+05:00").unwrap();
    assert_eq!(
        text(&mut s, "SELECT CAST('abcdef'::probe(3) AS text)"),
        "abc"
    );
    // '+05:00' is POSIX's UTC-5: an offset of -18000 seconds east.
    assert_eq!(
        text(&mut s, "SELECT CAST('zone'::probe(9) AS text)"),
        "z-18000"
    );
    // A prepared statement whose literal read the zone is read again under the session's new zone.
    let stmt = s.prepare("SELECT CAST('zone'::probe(9) AS text)").unwrap();
    for (zone, want) in [("+05:00", "z-18000"), ("-02:00", "z7200"), ("UTC", "z0")] {
        s.set_time_zone(zone).unwrap();
        let mut rows = s.query(&stmt, &[]).unwrap();
        let row = rows.next().unwrap().unwrap();
        assert_eq!(
            row[0],
            Value::Text(want.to_string()),
            "prepared under {zone}"
        );
    }
    assert_eq!(text(&mut s, "SELECT CAST('clock'::probe(9) AS text)"), "c");
    // The random source is not an input's to read, whether or not the input returns the error.
    for sql in ["SELECT 'random'::probe(9)", "SELECT 'ignore'::probe(9)"] {
        match s.query_outcome(sql, &[]) {
            Ok(_) => panic!("{sql}: expected 38004"),
            Err(e) => assert!(
                e.code() == "38004" && e.message().contains("the input of host type probe"),
                "{sql}: got {} {}",
                e.code(),
                e.message()
            ),
        }
    }
    // A typmod input that reads the session makes the type's input STABLE, as PostgreSQL's one
    // typinput function has one volatility: a cast of runtime text is STABLE with or without a
    // typmod, while a literal whose read consulted nothing stays immutable.
    for (sql, want) in [
        ("CREATE TABLE p (id i32 PRIMARY KEY, v probe, t text)", ""),
        ("CREATE INDEX p_cast ON p ((t::probe(3)))", "42P17"),
        ("CREATE INDEX p_lit ON p ((v = 'zone'::probe(9)))", "42P17"),
        ("CREATE INDEX p_plain ON p ((t::probe))", "42P17"),
        ("CREATE INDEX p_fixed ON p ((v = 'abc'::probe(9)))", ""),
    ] {
        assert_eq!(state_of(s.query_outcome(sql, &[])), want, "{sql}");
    }
}

/// A host type naming timestamptz_io renders in the session zone, and that render is STABLE as
/// timestamptz_out is: a prepared statement's cached plan renders a constant of it again under the
/// session's new zone, as it does a timestamptz constant (the corpus has no prepared statement).
#[test]
fn host_zone_output_prepared() {
    let env = Environment::builder()
        .register_type(HostType::new_codec(
            "isotstz",
            "test/isotstz",
            "timestamptz_io",
        ))
        .unwrap()
        .build();
    let db = jed::Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })
    .unwrap();
    let mut s = db.session(SessionOptions::default()).unwrap();
    for ty in ["isotstz", "timestamptz"] {
        let c = format!("{ty} '2024-07-01 12:00:00+00'");
        let sql = format!(
            "SELECT CAST({c} AS text) || ' ' || ('at ' || {c}) || ' ' || CAST(ARRAY[{c}] AS text) || ' ' || CAST(ROW({c}, 1) AS text)"
        );
        let stmt = s.prepare(&sql).unwrap();
        for (zone, want) in [
            (
                "UTC",
                r#"2024-07-01 12:00:00+00 at 2024-07-01 12:00:00+00 {"2024-07-01 12:00:00+00"} ("2024-07-01 12:00:00+00",1)"#,
            ),
            (
                "-02:00",
                r#"2024-07-01 14:00:00+02 at 2024-07-01 14:00:00+02 {"2024-07-01 14:00:00+02"} ("2024-07-01 14:00:00+02",1)"#,
            ),
            (
                "UTC",
                r#"2024-07-01 12:00:00+00 at 2024-07-01 12:00:00+00 {"2024-07-01 12:00:00+00"} ("2024-07-01 12:00:00+00",1)"#,
            ),
        ] {
            s.set_time_zone(zone).unwrap();
            let mut rows = s.query(&stmt, &[]).unwrap();
            let row = rows.next().unwrap().unwrap();
            assert_eq!(
                row[0],
                Value::Text(want.to_string()),
                "{ty} prepared under {zone}"
            );
        }
    }
}
