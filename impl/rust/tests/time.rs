//! Cross-check: the Rust time parser/renderer/typmod rounding must reproduce the byte-exact vectors
//! in spec/encoding/times.toml (CLAUDE.md §8, spec/design/time.md) — the arithmetic that must be
//! identical across the Rust/Go/TS cores. TOML is a test-time-only dependency.

use jed::time::{adjust_time_for_typmod, parse_time, render_time};
use std::path::Path;

fn vectors() -> toml::Value {
    let path = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../spec/encoding/times.toml");
    let text =
        std::fs::read_to_string(&path).unwrap_or_else(|e| panic!("read {}: {e}", path.display()));
    toml::from_str(&text).unwrap()
}

fn cases<'a>(v: &'a toml::Value, section: &str) -> Vec<&'a toml::Value> {
    v[section]
        .as_array()
        .unwrap()
        .iter()
        .flat_map(|g| g["cases"].as_array().unwrap().iter())
        .collect()
}

#[test]
fn parse_vectors_match() {
    let v = vectors();
    for case in cases(&v, "parse") {
        let input = case["input"].as_str().unwrap();
        let want = case["micros"].as_integer().unwrap();
        let got =
            parse_time(input).unwrap_or_else(|e| panic!("parse {input:?} failed: {}", e.message()));
        assert_eq!(got, want, "parse {input:?}");
    }
}

#[test]
fn parse_error_vectors_match() {
    let v = vectors();
    for case in cases(&v, "parse_error") {
        let input = case["input"].as_str().unwrap();
        let want = case["error"].as_str().unwrap();
        match parse_time(input) {
            Ok(t) => panic!("parse {input:?} should have failed, got {t}"),
            Err(e) => assert_eq!(e.code(), want, "parse {input:?} error code"),
        }
    }
}

#[test]
fn render_vectors_match() {
    let v = vectors();
    for case in cases(&v, "render") {
        let micros = case["micros"].as_integer().unwrap();
        let want = case["text"].as_str().unwrap();
        assert_eq!(render_time(micros), want, "render {micros}");
    }
}

#[test]
fn typmod_vectors_match() {
    let v = vectors();
    for case in cases(&v, "typmod") {
        let micros = case["micros"].as_integer().unwrap();
        let p = case["precision"].as_integer().unwrap() as u8;
        let want = case["result"].as_integer().unwrap();
        assert_eq!(
            adjust_time_for_typmod(micros, p),
            want,
            "round {micros} to {p}"
        );
    }
}

/// Every parse vector round-trips: render then re-parse yields the same value.
#[test]
fn render_round_trips() {
    let v = vectors();
    for case in cases(&v, "parse") {
        let micros = case["micros"].as_integer().unwrap();
        assert_eq!(parse_time(&render_time(micros)).unwrap(), micros);
    }
}
