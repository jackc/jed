//! The `jed backup` subcommand (spec/design/cli.md §3.3; page-service.md §9; api.md §2.10): copy the
//! committed state of a database that stays in use into a new file. Dispatched from `main.rs` when
//! the first CLI token is the literal `backup`.

use std::path::PathBuf;

use jed::{BackupForm, Database, OpenOptions, Ownership};

use crate::credential::{self, CredentialSource};
use crate::remote;

/// The form `jed backup` writes when `--form` is not given. Page-identical is the form that can
/// seed a replica (decided 2026-12-29, spec/design/operational-durability.md §8). The host API has
/// no default; this constant is the CLI's only one.
const DEFAULT_FORM: BackupForm = BackupForm::PageIdentical;

const USAGE: &str = "\
usage: jed backup [OPTIONS] SOURCE DESTINATION

Copy the committed state of the database SOURCE into the new file DESTINATION while SOURCE
stays in use (spec/design/page-service.md §9). SOURCE is a database file or an
ssh://[user@]host[:port]/path URL; DESTINATION is a local path that must not exist.

  --form FORM          page_identical (default) | compacted
                       page_identical keeps the page numbering and can seed a replica;
                       compacted writes the smallest file
  --key-file PATH | --passphrase-file PATH | --passphrase
                       the credential of an encrypted SOURCE (the copy keeps it)

Exit codes: 0 the backup was written · 1 anything else (nothing is left at DESTINATION).";

struct Args {
    form: BackupForm,
    credential: Option<CredentialSource>,
    source: Option<String>,
    destination: Option<String>,
    help: bool,
}

/// The name of a form, as `--form` takes it and the success line prints it.
fn form_name(form: BackupForm) -> &'static str {
    match form {
        BackupForm::PageIdentical => "page_identical",
        BackupForm::Compacted => "compacted",
    }
}

fn parse(argv: &[String]) -> Result<Args, String> {
    let mut a = Args {
        form: DEFAULT_FORM,
        credential: None,
        source: None,
        destination: None,
        help: false,
    };
    let mut it = argv.iter();
    while let Some(arg) = it.next() {
        let mut value_for = |flag: &str| -> Result<String, String> {
            it.next()
                .cloned()
                .ok_or_else(|| format!("{flag} needs a value"))
        };
        if let Some(source) = credential::parse_flag(arg, &a.credential, &mut value_for)? {
            a.credential = Some(source);
            continue;
        }
        match arg.as_str() {
            "--form" => {
                a.form = match value_for("--form")?.as_str() {
                    "page_identical" => BackupForm::PageIdentical,
                    "compacted" => BackupForm::Compacted,
                    v => return Err(format!("bad --form: {v} (page_identical | compacted)")),
                }
            }
            "-h" | "--help" => a.help = true,
            s if s.starts_with('-') => return Err(format!("unknown flag: {s}")),
            _ if a.source.is_none() => a.source = Some(arg.clone()),
            _ if a.destination.is_none() => a.destination = Some(arg.clone()),
            _ => return Err(format!("unexpected extra argument: {arg}")),
        }
    }
    Ok(a)
}

/// Open the backup's source without ever writing to it (cli.md §3.3): a file read-only with
/// `ownership = yield`, so the CLI is a page client of an application that has the file open and
/// otherwise owns it only until an application asks; an `ssh://` URL as a read-only page client.
fn open_source(source: &str, credential: Option<jed::Credential>) -> Result<Database, String> {
    let opened = if remote::is_ssh_url(source) {
        let url = remote::parse_ssh_url(source)?;
        remote::open(&url, source, true, credential)
    } else {
        Database::open_with_options(
            source,
            OpenOptions {
                read_only: true,
                ownership: Ownership::Yield,
                credential,
                ..OpenOptions::default()
            },
        )
    };
    opened.map_err(|e| {
        let mut message = format!("ERROR {}: {}", e.code(), e.message());
        if e.code() == "28P02" {
            message.push_str("\nhint: pass --key-file, --passphrase-file or --passphrase");
        }
        message
    })
}

/// Run the backup subcommand. `argv` is the arguments *after* the `backup` token.
pub fn run(argv: &[String]) -> u8 {
    let a = match parse(argv) {
        Ok(a) => a,
        Err(e) => {
            eprintln!("jed backup: {e}\n\n{USAGE}");
            return 1;
        }
    };
    if a.help {
        println!("{USAGE}");
        return 0;
    }
    let (Some(source), Some(destination)) = (&a.source, &a.destination) else {
        let missing = if a.source.is_none() {
            "SOURCE"
        } else {
            "DESTINATION"
        };
        eprintln!("jed backup: missing {missing}\n\n{USAGE}");
        return 1;
    };
    if remote::is_ssh_url(destination) {
        eprintln!(
            "jed backup: DESTINATION is a local path; run jed backup on the host that keeps the copy"
        );
        return 1;
    }
    let credential = match &a.credential {
        Some(source) => match credential::load(source, false) {
            Ok(c) => Some(c),
            Err(e) => {
                eprintln!("jed backup: {e}");
                return 1;
            }
        },
        None => None,
    };
    let db = match open_source(source, credential) {
        Ok(db) => db,
        Err(e) => {
            eprintln!("jed backup: {e}");
            return 1;
        }
    };
    let destination = PathBuf::from(destination);
    let result = db.backup(&destination, a.form);
    // The copy is complete and synced once `backup` returns; closing a read-only source cannot
    // change that, so a close error is reported without failing the backup.
    if let Err(e) = db.close() {
        eprintln!(
            "jed backup: closing {source}: ERROR {}: {}",
            e.code(),
            e.message()
        );
    }
    if let Err(e) = result {
        eprintln!("jed backup: ERROR {}: {}", e.code(), e.message());
        return 1;
    }
    let bytes = match std::fs::metadata(&destination) {
        Ok(m) => m.len(),
        Err(e) => {
            eprintln!("jed backup: {}: {e}", destination.display());
            return 1;
        }
    };
    println!(
        "backup written: {} ({}, {bytes} bytes)",
        destination.display(),
        form_name(a.form)
    );
    0
}

#[cfg(test)]
mod tests {
    use super::*;

    fn args(list: &[&str]) -> Result<Args, String> {
        parse(&list.iter().map(|s| s.to_string()).collect::<Vec<_>>())
    }

    #[test]
    fn the_default_form_is_page_identical() {
        let a = args(&["a.jed", "b.jed"]).unwrap();
        assert_eq!(a.form, BackupForm::PageIdentical);
        assert_eq!(a.source.as_deref(), Some("a.jed"));
        assert_eq!(a.destination.as_deref(), Some("b.jed"));
    }

    #[test]
    fn form_flag_selects_the_form() {
        for (name, form) in [
            ("page_identical", BackupForm::PageIdentical),
            ("compacted", BackupForm::Compacted),
        ] {
            let a = args(&["--form", name, "a.jed", "b.jed"]).unwrap();
            assert_eq!(a.form, form);
            assert_eq!(form_name(form), name);
        }
        assert!(args(&["--form", "full", "a.jed", "b.jed"]).is_err());
        assert!(args(&["--form"]).is_err());
        assert!(args(&["a.jed", "b.jed", "c.jed"]).is_err());
        assert!(args(&["--nope", "a.jed", "b.jed"]).is_err());
    }
}
