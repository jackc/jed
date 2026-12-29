//! The `jed` binary (spec/design/cli.md): a full-screen TUI client for interactive use,
//! plus a plain script mode (`-c` / `-f` / piped stdin) for automation. A HOST PROGRAM —
//! it links the Rust core through the public embedding API and adds no engine behavior.

mod args;
mod backup;
mod check;
mod credential;
mod csv;
mod dump;
mod migrate;
mod remote;
mod render;
mod script;
mod session;
mod splitter;
mod tui;

use std::io::{IsTerminal, Read, Write};
use std::process::ExitCode;

use jed::{CreateOptions, Database, MemoryOptions, OpenOptions, SessionOptions};

use args::Source;
use session::Session;

fn main() -> ExitCode {
    ExitCode::from(run())
}

// Exit codes (cli.md §3): 0 success · 1 startup/usage error · 2 a SQL statement
// failed in script mode.
fn run() -> u8 {
    // A reserved first-token word (cli.md §3.1, design.md §9): `jed migrate …` is the
    // migration subcommand. Any other first token is the DBFILE, exactly as before — a
    // database file literally named `migrate` is reached by qualifying its path
    // (`jed ./migrate`). Everything after the `migrate` token is parsed by the subcommand.
    let argv: Vec<String> = std::env::args().skip(1).collect();
    if argv.first().map(String::as_str) == Some("migrate") {
        return migrate::run(&argv[1..]);
    }
    // `jed pages DBFILE` (cli.md §3): the remote end of `jed ssh://host/DBFILE`. Like `migrate`, a
    // reserved first token; a database file named `pages` is reached as `jed ./pages`.
    if argv.first().map(String::as_str) == Some("pages") {
        return remote::pages(&argv[1..]);
    }
    // `jed check DBFILE` (cli.md §3.2): the integrity check. A database file named `check` is
    // reached as `jed ./check`.
    if argv.first().map(String::as_str) == Some("check") {
        return check::run(&argv[1..]);
    }

    // `jed backup SOURCE DESTINATION` (cli.md §3.3): the online backup. A database file named
    // `backup` is reached as `jed ./backup`.
    if argv.first().map(String::as_str) == Some("backup") {
        return backup::run(&argv[1..]);
    }

    let parsed = match args::parse(argv.into_iter()) {
        Ok(a) => a,
        Err(e) => {
            eprintln!("jed: {e}\n\n{}", args::USAGE);
            return 1;
        }
    };
    if parsed.help {
        println!("{}", args::USAGE);
        return 0;
    }
    if parsed.version {
        println!("jed {}", env!("CARGO_PKG_VERSION"));
        return 0;
    }

    let (mut db, source) = match open_database(&parsed) {
        Ok(pair) => pair,
        Err(code) => return code,
    };
    if let Some(limit) = parsed.max_cost {
        db.set_max_cost(if limit > 0 {
            jed::Limit::At(limit as u64)
        } else {
            jed::Limit::Unlimited
        })
        .expect("validated cost limit");
    }
    let mut session = Session::new(db, source);

    // --dump (cli.md §3): write the database as SQL to stdout / -o, then exit.
    if parsed.dump {
        let mut out: Box<dyn Write> = match &parsed.output {
            Some(path) if path.as_os_str() != "-" => match std::fs::File::create(path) {
                Ok(f) => Box::new(std::io::BufWriter::new(f)),
                Err(e) => {
                    eprintln!("jed: {}: {e}", path.display());
                    return 1;
                }
            },
            _ => Box::new(std::io::stdout()),
        };
        if let Err(e) = dump::dump(&mut session.db, &mut out).and_then(|()| out.flush()) {
            eprintln!("jed: writing dump: {e}");
            return 1;
        }
        return 0;
    }

    // Mode select (cli.md §3): -c/-f present, or stdin not a TTY → script mode.
    let interactive = parsed.sources.is_empty() && std::io::stdin().is_terminal();
    if interactive {
        if parsed.output.is_some() {
            eprintln!("jed: -o applies to script mode only (pass -c/-f or pipe stdin)");
            return 1;
        }
        match tui::run(session) {
            Ok(()) => 0,
            Err(e) => {
                eprintln!("jed: terminal error: {e}");
                1
            }
        }
    } else {
        let sources = match collect_sources(&parsed.sources) {
            Ok(s) => s,
            Err(e) => {
                eprintln!("jed: {e}");
                return 1;
            }
        };
        let opts = script::Options {
            format: parsed.format,
            continue_on_error: parsed.continue_on_error,
            quiet: parsed.quiet,
        };
        // -o redirects results to a file (cli.md §3); errors stay on stderr. `-` keeps
        // stdout, so scripts can parameterize the destination uniformly.
        let mut out: Box<dyn Write> = match &parsed.output {
            Some(path) if path.as_os_str() != "-" => match std::fs::File::create(path) {
                Ok(f) => Box::new(std::io::BufWriter::new(f)),
                Err(e) => {
                    eprintln!("jed: {}: {e}", path.display());
                    return 1;
                }
            },
            _ => Box::new(std::io::stdout()),
        };
        let code = script::run(
            &mut session,
            &sources,
            &opts,
            &mut out,
            &mut std::io::stderr(),
        );
        if let Err(e) = out.flush() {
            eprintln!("jed: writing output: {e}");
            return 1;
        }
        code as u8
    }
}

fn open_database(a: &args::Args) -> Result<(jed::Session, String), u8> {
    let Some(path) = &a.db_path else {
        return Ok((
            Database::create_memory(MemoryOptions::default())
                .expect("in-memory create is infallible")
                .session(SessionOptions::default())
                .unwrap(),
            "memory".to_string(),
        ));
    };
    if let Some(url) = path.to_str().filter(|p| remote::is_ssh_url(p)) {
        return open_remote(a, url);
    }
    let credential = match &a.credential {
        Some(source) => match credential::load(source, a.create) {
            Ok(c) => Some(c),
            Err(e) => {
                eprintln!("jed: {e}");
                return Err(1);
            }
        },
        None => None,
    };
    let result = if a.create {
        Database::create(
            std::path::PathBuf::from(path),
            CreateOptions {
                page_size: a.page_size.unwrap_or(jed::DEFAULT_PAGE_SIZE),
                open: OpenOptions {
                    credential,
                    ..Default::default()
                },
                ..Default::default()
            },
        )
    } else {
        Database::open_with_options(
            path,
            OpenOptions {
                read_only: a.readonly,
                credential,
                ..OpenOptions::default()
            },
        )
    };
    match result {
        Ok(db) => {
            let source = if a.readonly {
                format!("{} (read-only)", path.display())
            } else {
                path.display().to_string()
            };
            Ok((db.session(SessionOptions::default()).unwrap(), source))
        }
        Err(e) => {
            eprintln!("ERROR {}: {}", e.code(), e.message());
            if e.code() == "58P01" {
                eprintln!("hint: pass --create to make a new database");
            }
            if e.code() == "28P02" {
                eprintln!("hint: pass --key-file, --passphrase-file or --passphrase");
            }
            Err(1)
        }
    }
}

/// Open `jed ssh://[user@]host[:port]/path` (cli.md §3): a page client over `ssh host jed pages
/// /path`.
fn open_remote(a: &args::Args, url: &str) -> Result<(jed::Session, String), u8> {
    if a.create {
        eprintln!("jed: --create cannot make a database over ssh://; create it on the remote host");
        return Err(1);
    }
    let credential = match &a.credential {
        Some(source) => match credential::load(source, false) {
            Ok(c) => Some(c),
            Err(e) => {
                eprintln!("jed: {e}");
                return Err(1);
            }
        },
        None => None,
    };
    let parsed = match remote::parse_ssh_url(url) {
        Ok(parsed) => parsed,
        Err(e) => {
            eprintln!("jed: {e}");
            return Err(1);
        }
    };
    match remote::open(&parsed, url, a.readonly, credential) {
        Ok(db) => {
            let source = if a.readonly {
                format!("{url} (read-only)")
            } else {
                url.to_string()
            };
            Ok((db.session(SessionOptions::default()).unwrap(), source))
        }
        Err(e) => {
            eprintln!("ERROR {}: {}", e.code(), e.message());
            Err(1)
        }
    }
}

/// Resolve the ordered `-c`/`-f`/`--import-csv` sources to script inputs (their file
/// contents read up front, so a missing file is a startup error); with none given (and
/// stdin already known not to be a TTY), the single source is stdin.
fn collect_sources(sources: &[Source]) -> Result<Vec<script::Input>, String> {
    let stdin_text = || -> Result<String, String> {
        let mut text = String::new();
        std::io::stdin()
            .read_to_string(&mut text)
            .map_err(|e| format!("reading stdin: {e}"))?;
        Ok(text)
    };
    if sources.is_empty() {
        return Ok(vec![script::Input::Sql {
            name: "<stdin>".to_string(),
            text: stdin_text()?,
        }]);
    }
    sources
        .iter()
        .map(|s| match s {
            Source::Command(sql) => Ok(script::Input::Sql {
                name: "<command>".to_string(),
                text: sql.clone(),
            }),
            Source::File(path) if path.as_os_str() == "-" => Ok(script::Input::Sql {
                name: "<stdin>".to_string(),
                text: stdin_text()?,
            }),
            Source::File(path) => Ok(script::Input::Sql {
                name: path.display().to_string(),
                text: std::fs::read_to_string(path)
                    .map_err(|e| format!("{}: {e}", path.display()))?,
            }),
            Source::ImportCsv { table, path } => Ok(script::Input::ImportCsv {
                name: path.display().to_string(),
                table: table.clone(),
                text: std::fs::read_to_string(path)
                    .map_err(|e| format!("{}: {e}", path.display()))?,
            }),
        })
        .collect()
}
