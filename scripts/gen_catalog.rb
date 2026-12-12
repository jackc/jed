#!/usr/bin/env ruby
# frozen_string_literal: true

# Codegen "middle path" (CLAUDE.md §5): generate per-language operator DESCRIPTOR
# tables from the canonical spec/functions/catalog.toml. This emits DATA only — the
# parser, executor, and the eq3/lt3 evaluation logic that CONSUME the descriptors are
# hand-written (§5 forbids codegenning those). Build-time only; no shipped core runs
# Ruby or parses TOML.
#
#   ruby scripts/gen_catalog.rb            # (re)write the generated files
#   ruby scripts/gen_catalog.rb --check    # fail if any checked-in file is stale
#
# The reasoning lives in spec/design/codegen.md — read it before editing this file.

require "bundler/setup"
require "toml-rb"
require_relative "../spec/functions/arg_coercions"

REPO = File.expand_path("..", __dir__)
CATALOG = File.join(REPO, "spec", "functions", "catalog.toml")
RANGES_SRC = File.join(REPO, "spec", "types", "ranges.toml")
CASTS_SRC = File.join(REPO, "spec", "types", "casts.toml")
COMPARE_SRC = File.join(REPO, "spec", "types", "compare.toml")

# (relative path, builder method) for each generated file.
TARGETS = [
  ["impl/rust/src/operators.rs", :rust_file, "rust"],
  ["impl/go/operators.go",       :go_file,   "go"],
  ["impl/ts/src/operators.ts",   :ts_file,   "ts"],
].freeze

# The cores of the differential set. An operator or function row may name the cores it is in so far
# (`cores`, absent: every core) while a step lands Go first and Rust and TypeScript follow
# (builtin-registration.md §7 step 6c item 4): each file is generated from its core's rows.
CORES = %w[go rust ts].freeze

# (relative path, builder method) for the range-type descriptor table, generated from the
# SEPARATE spec/types/ranges.toml (the six built-in range types as data — CLAUDE.md §4/§5).
# Its builders take only the range list (not ops/aggs/srfs).
RANGE_TARGETS = [
  ["impl/rust/src/ranges_gen.rs", :rust_ranges_file],
  ["impl/go/ranges_gen.go",       :go_ranges_file],
  ["impl/ts/src/ranges_gen.ts",   :ts_ranges_file],
].freeze

def fail!(msg)
  warn "FAIL: #{msg}"
  exit 1
end

# --- shared field access -----------------------------------------------------

def operators
  catalog = TomlRB.load_file(CATALOG)
  ops = catalog["operator"] || []
  fail!("#{CATALOG}: no [[operator]] entries") if ops.empty?
  ops
end

# Aggregate functions (kind = "aggregate") — a separate descriptor table emitted
# alongside the operators. Aggregates are not operators (no symbol/precedence), so they
# get their own struct/field set. May be empty (the engine had none before this slice).
def aggregates
  catalog = TomlRB.load_file(CATALOG)
  catalog["aggregate"] || []
end

# Set-returning functions (kind = "set_returning") — a separate descriptor table again.
# An SRF expands its args into a row SET (generate_series), so it fits neither the operator
# nor the aggregate mold; it carries its own field set (surface/arity/arg_families/result/
# column/null/errors). May be empty.
def set_returning
  catalog = TomlRB.load_file(CATALOG)
  catalog["set_returning"] || []
end

# Window functions (kind = "window") — a separate descriptor table again. A window function is
# per-row AND a fold over a frame (../design/window.md); it fits neither the operator, aggregate,
# nor SRF mold, so it carries its own field set (name/surface/args/arg_families/result/
# frame_sensitive/requires_order/null/errors). May be empty.
def windows
  catalog = TomlRB.load_file(CATALOG)
  catalog["window"] || []
end

# The casts spec/types/casts.toml classifies `traps = false` (functions.md §15, planner.md §3.5): the
# planner's safe-conjunct gate reads them. Each is [from, to, preserves_equality]. A classified row
# must carry no on_overflow trap and must declare preserves_equality; an unclassified row must not.
def non_trapping_casts
  data = TomlRB.load_file(CASTS_SRC)
  (data["cast"] || []).filter_map do |c|
    id = "#{c['from']} -> #{c['to']}"
    tr = c.fetch("traps", true)
    fail!("#{CASTS_SRC}: cast #{id}: traps must be a boolean") unless [true, false].include?(tr)
    if tr
      fail!("#{CASTS_SRC}: cast #{id}: preserves_equality needs traps = false") if c.key?("preserves_equality")
      next
    end
    fail!("#{CASTS_SRC}: cast #{id}: traps = false with an on_overflow trap") if c.key?("on_overflow")
    pe = c["preserves_equality"]
    fail!("#{CASTS_SRC}: cast #{id}: traps = false requires a boolean preserves_equality") unless [true, false].include?(pe)
    [c["from"], c["to"], pe]
  end
end

# Every row of spec/types/casts.toml, in file order, as [from, to, mode]: the preloaded entries of
# each environment's cast registry (layout-classes.md §13.9 item 1). Emitted for Go (the Rust and TS
# cores read it when they take step 9).
CAST_MODES = %w[implicit assignment explicit].freeze

def cast_rows
  data = TomlRB.load_file(CASTS_SRC)
  seen = {}
  (data["cast"] || []).map do |c|
    id = "#{c['from']} -> #{c['to']}"
    fail!("#{CASTS_SRC}: cast #{id}: mode must be one of #{CAST_MODES.join(', ')}") unless CAST_MODES.include?(c["mode"])
    fail!("#{CASTS_SRC}: cast #{id}: identity casts are implied, not listed") if c["from"] == c["to"]
    fail!("#{CASTS_SRC}: cast #{id}: listed twice") if seen[id]
    seen[id] = true
    [c["from"], c["to"], c["mode"]]
  end
end

GO_CAST_CONTEXTS = { "implicit" => "CastImplicit", "assignment" => "CastAssignment", "explicit" => "CastExplicit" }.freeze

# The argument-coercion cost table (arg-coercion.md §3, builtin-registration.md D9): casts.toml's
# implicit casts at their coercion_cost (the value rows, in casts.toml order), then compare.toml's
# literal [[arg_coercion]] rows, each [from, to, cost]. spec/functions/verify.rb checks the rows;
# this only emits them.
def arg_coercions
  rows = ArgCoercions.rows(File.join(REPO, "spec"))
  fail!("no argument-coercion rows") if rows.empty?
  rows.map { |r| [r["from"], r["to"], r["cost"]] }
end

# The binary operator symbols a host may overload (extensibility.md §4.2.2, host-types.md §6.1), in
# catalog order.
def operator_symbols(key)
  syms = TomlRB.load_file(CATALOG)[key] || []
  fail!("#{CATALOG}: #{key} is empty") if syms.empty?
  fail!("#{CATALOG}: #{key} has a duplicate") if syms.uniq.length != syms.length
  syms
end

def overloadable_operators = operator_symbols("overloadable_operators")
def host_predicate_operators = operator_symbols("host_predicate_operators")

def hand_resolved_functions
  names = TomlRB.load_file(CATALOG)["hand_resolved_functions"] || []
  fail!("#{CATALOG}: hand_resolved_functions is empty") if names.empty?
  fail!("#{CATALOG}: hand_resolved_functions is not sorted and unique") if names != names.uniq.sort
  names
end

# The hand-resolved names that return a set (catalog.toml hand_resolved_set_returning): sorted, each
# one of hand_resolved_functions and none a [[set_returning]] row's but a row some cores do not have
# yet (`cores`, while a step lands Go first).
def hand_resolved_set_returning
  names = TomlRB.load_file(CATALOG)["hand_resolved_set_returning"] || []
  fail!("#{CATALOG}: hand_resolved_set_returning is empty") if names.empty?
  fail!("#{CATALOG}: hand_resolved_set_returning is not sorted and unique") if names != names.uniq.sort
  stray = names - hand_resolved_functions
  fail!("#{CATALOG}: hand_resolved_set_returning names outside hand_resolved_functions: #{stray.join(', ')}") unless stray.empty?
  rows = names & set_returning.reject { |r| r.key?("cores") }.map { |r| r["name"] }
  fail!("#{CATALOG}: hand_resolved_set_returning names with a [[set_returning]] row: #{rows.join(', ')}") unless rows.empty?
  names
end

def op_traps(op) = op.fetch("traps", true)
def op_preserves_equality(op) = op_traps(op) ? false : op.fetch("preserves_equality")

# Range types (the [[range]] array of spec/types/ranges.toml) — the six built-in range
# types as data. A STRUCTURAL container over a scalar element; the codec/comparator/text-I/O
# stay hand-written per core (CLAUDE.md §5), only this type-set table is shared.
def ranges
  data = TomlRB.load_file(RANGES_SRC)
  rs = data["range"] || []
  fail!("#{RANGES_SRC}: no [[range]] entries") if rs.empty?
  rs
end

# --- Rust --------------------------------------------------------------------

def rust_str(s) = %("#{s}")
def rust_slice(arr) = arr.empty? ? "&[]" : "&[#{arr.map { |x| rust_str(x) }.join(', ')}]"

def rust_entry(op)
  sym = op["symbol"] ? "Some(#{rust_str(op['symbol'])})" : "None"
  [
    "    OperatorDesc {",
    "        name: #{rust_str(op['name'])},",
    "        symbol: #{sym},",
    "        kind: #{rust_str(op['kind'])},",
    "        arity: #{op['arity']},",
    "        arg_families: #{rust_slice(op['arg_families'])},",
    "        arg_types: #{rust_slice(op['arg_types'] || [])},",
    "        arg_resolution: #{rust_str(op['arg_resolution'])},",
    "        result: #{rust_str(op['result'])},",
    "        null: #{rust_str(op['null'])},",
    "        precedence: #{op['precedence'] || 0},",
    "        errors: #{rust_slice(op['errors'])},",
    "        arg_names: #{rust_slice(op['arg_names'] || [])},",
    "        arg_defaults: #{rust_slice(op['arg_defaults'] || [])},",
    "        volatility: #{rust_str(op.fetch('volatility'))},",
    "        variadic: #{op['variadic'] ? 'true' : 'false'},",
    "        cost: #{op['cost'] || 0},",
    "        traps: #{op_traps(op)},",
    "        preserves_equality: #{op_preserves_equality(op)},",
    "        commutator: #{rust_str(op['commutator'] || '')},",
    "        negator: #{rust_str(op['negator'] || '')},",
    "        selectivity: #{rust_str(op['selectivity'] || 'opaque')},",
    "    },",
  ].join("\n")
end

# A Go/TS boolean literal for an optional catalog flag (absent ⇒ false).
def variadic_bool(op) = op["variadic"] ? "true" : "false"

def rust_agg_entry(ag)
  [
    "    AggregateDesc {",
    "        name: #{rust_str(ag['name'])},",
    "        surface: #{rust_str(ag['surface'])},",
    "        arg: #{rust_str(ag['arg'])},",
    "        arg_families: #{rust_slice(ag['arg_families'] || [])},",
    "        result: #{rust_str(ag['result'])},",
    "        null: #{rust_str(ag['null'])},",
    "        errors: #{rust_slice(ag['errors'])},",
    "    },",
  ].join("\n")
end

def rust_srf_entry(sf)
  [
    "    SetReturningDesc {",
    "        name: #{rust_str(sf['name'])},",
    "        surface: #{rust_str(sf['surface'])},",
    "        arity: #{sf['arity']},",
    "        arg_families: #{rust_slice(sf['arg_families'] || [])},",
    "        arg_resolution: #{rust_str(sf['arg_resolution'])},",
    "        result: #{rust_str(sf['result'])},",
    "        column: #{rust_str(sf['column'])},",
    "        column_source: #{rust_str(sf['column_source'])},",
    "        null: #{rust_str(sf['null'])},",
    "        errors: #{rust_slice(sf['errors'])},",
    "    },",
  ].join("\n")
end

def rust_window_entry(w)
  [
    "    WindowDesc {",
    "        name: #{rust_str(w['name'])},",
    "        surface: #{rust_str(w['surface'])},",
    "        args: #{rust_str(w['args'])},",
    "        arg_families: #{rust_slice(w['arg_families'] || [])},",
    "        result: #{rust_str(w['result'])},",
    "        frame_sensitive: #{w['frame_sensitive'] ? 'true' : 'false'},",
    "        requires_order: #{w['requires_order'] ? 'true' : 'false'},",
    "        null: #{rust_str(w['null'])},",
    "        errors: #{rust_slice(w['errors'])},",
    "    },",
  ].join("\n")
end

# The hand-resolved names' registration calls, each flagged when it returns a set.
def rust_hand_resolved_calls
  sets = hand_resolved_set_returning
  hand_resolved_functions.map { |n| "    t.register_hand_resolved(#{rust_str(n)}, #{sets.include?(n)});" }.join("\n")
end

def rust_file(ops, aggs, srfs, wins)
  <<~RS
    // @generated by scripts/gen_catalog.rb from spec/functions/catalog.toml — DO NOT EDIT.
    //
    // The built-in function and operator registrations (CLAUDE.md §5: the codegen "middle path"):
    // the descriptor types, the catalog rows, and `register_catalog_rows`, the function half of
    // the builtin registration (builtin-registration.md §7 step 6a), which registers each row into
    // the reserved component's tier. DATA only — the resolver, executor, and the evaluation logic
    // that CONSUME the registrations are hand-written (§5 forbids codegenning those) and read them
    // through the registry (reserved_tier.rs), never these arrays. Regenerate with
    // `mise run codegen`; `mise run verify` fails if this file is stale. Reasoning:
    // ../../../spec/design/codegen.md.

    /// One operator's metadata, mirroring a `[[operator]]` entry in catalog.toml.
    pub struct OperatorDesc {
        pub name: &'static str,
        pub symbol: Option<&'static str>,
        pub kind: &'static str,
        pub arity: u8,
        pub arg_families: &'static [&'static str],
        /// The one type tuple the row is implemented at (catalog.toml arg_types); empty = every
        /// member tuple of arg_families.
        pub arg_types: &'static [&'static str],
        pub arg_resolution: &'static str,
        pub result: &'static str,
        pub null: &'static str,
        pub precedence: u8,
        pub errors: &'static [&'static str],
        /// Parameter names for PostgreSQL named notation (functions.md §11); empty = none.
        pub arg_names: &'static [&'static str],
        /// Integer-literal DEFAULTs for the trailing parameters; empty = none.
        pub arg_defaults: &'static [&'static str],
        /// Value-stability class (functions.md §12): "immutable" | "stable" | "volatile".
        /// Default "immutable"; marks a call non-foldable (advisory today).
        pub volatility: &'static str,
        /// VARIADIC flag (array-functions.md §12): the last parameter collects a spread of
        /// trailing args, or a single array via the VARIADIC keyword. Default false.
        pub variadic: bool,
        /// Per-operator evaluation cost base (functions.md §8): the weight this operator charges
        /// in place of `operator_eval`. 0 = absent ⇒ use the uniform `operator_eval`. Size-scaled
        /// cost (decimal_work / varlen_compare / …) is separate from this static base.
        pub cost: i64,
        /// Trap classification (functions.md §15): false asserts the kernel raises nothing for any
        /// arguments, is immutable, and reads only its arguments. Name-level. Default true.
        pub traps: bool,
        /// With `traps = false`: equal arguments give equal results (functions.md §15).
        pub preserves_equality: bool,
        /// The commutator symbol (PostgreSQL's COMMUTATOR): `a op b` is `b commutator a`. "" = none.
        pub commutator: &'static str,
        /// The negator symbol (PostgreSQL's NEGATOR): `NOT (a op b)` is `a negator b` for non-NULL
        /// operands. "" = none.
        pub negator: &'static str,
        /// The estimator selectivity class (estimator.md §4): "match" | "matching" | "opaque".
        pub selectivity: &'static str,
    }

    /// Every operator and scalar function in the catalog, in catalog order:
    /// `register_catalog_rows`'s input. Nothing else reads it.
    #[rustfmt::skip]
    static CATALOG_OPERATOR_ROWS: &[OperatorDesc] = &[
    #{ops.map { |op| rust_entry(op) }.join("\n")}
    ];

    /// One aggregate function's metadata, mirroring an `[[aggregate]]` entry in
    /// catalog.toml. Aggregates are not operators (no symbol/precedence/arg_resolution);
    /// `arg` is "star" (COUNT(*)) or "expr"; `result` is a scalar id or a reserved
    /// widening id (sum_widen | same_as_input). See spec/design/aggregates.md.
    pub struct AggregateDesc {
        pub name: &'static str,
        pub surface: &'static str,
        pub arg: &'static str,
        pub arg_families: &'static [&'static str],
        pub result: &'static str,
        pub null: &'static str,
        pub errors: &'static [&'static str],
    }

    /// Every aggregate in the catalog, in catalog order: `register_catalog_rows`'s input.
    #[rustfmt::skip]
    static CATALOG_AGGREGATE_ROWS: &[AggregateDesc] = &[
    #{aggs.map { |ag| rust_agg_entry(ag) }.join("\n")}
    ];

    /// One set-returning function's metadata, mirroring a `[[set_returning]]` entry in
    /// catalog.toml. An SRF expands its args into a row SET (not a scalar/aggregate value);
    /// `result` is a reserved set id (set_of_promoted), `column` is the fixed output column
    /// name, `column_source` says whether that name is the function's named OUT parameter
    /// ("out_param" — a table alias does not rename it) or the function name ("function" — a
    /// table alias replaces it), and `null` = "empty_on_null" (any NULL arg → zero rows). The
    /// uniqueness key is (name, arity). See spec/design/functions.md §10.
    pub struct SetReturningDesc {
        pub name: &'static str,
        pub surface: &'static str,
        pub arity: u8,
        pub arg_families: &'static [&'static str],
        pub arg_resolution: &'static str,
        pub result: &'static str,
        pub column: &'static str,
        pub column_source: &'static str,
        pub null: &'static str,
        pub errors: &'static [&'static str],
    }

    /// Every set-returning function in the catalog, in catalog order: `register_catalog_rows`'s
    /// input.
    #[rustfmt::skip]
    static CATALOG_SET_RETURNING_ROWS: &[SetReturningDesc] = &[
    #{srfs.map { |sf| rust_srf_entry(sf) }.join("\n")}
    ];

    /// One window function's metadata, mirroring a `[[window]]` entry in catalog.toml. A window
    /// function is per-row AND a fold over a frame (spec/design/window.md); `args` is the argument
    /// shape (none | one | value_offset_default | value_n), `result` a scalar id or "same_as_input",
    /// `frame_sensitive` whether it reads the per-row frame, `requires_order` whether a window
    /// ORDER BY is mandatory (42P20). The catalog aggregates are ALSO window functions (with OVER);
    /// they are not duplicated here. Uniqueness key is `name`.
    pub struct WindowDesc {
        pub name: &'static str,
        pub surface: &'static str,
        pub args: &'static str,
        pub arg_families: &'static [&'static str],
        pub result: &'static str,
        pub frame_sensitive: bool,
        pub requires_order: bool,
        pub null: &'static str,
        pub errors: &'static [&'static str],
    }

    /// Every window-exclusive function in the catalog, in catalog order: `register_catalog_rows`'s
    /// input.
    #[rustfmt::skip]
    static CATALOG_WINDOW_ROWS: &[WindowDesc] = &[
    #{wins.map { |w| rust_window_entry(w) }.join("\n")}
    ];

    /// Register every catalog.toml row into `t`, the reserved component's tier
    /// (builtin-registration.md §7 step 6a), in catalog order: the operators and scalar functions,
    /// the aggregates, the set-returning functions, the window functions, then the names resolved by
    /// hand (each flagged when it returns a set).
    #[rustfmt::skip]
    pub(crate) fn register_catalog_rows(t: &mut crate::reserved_tier::ReservedTier) {
        for r in CATALOG_OPERATOR_ROWS {
            t.register_operator(r);
        }
        for r in CATALOG_AGGREGATE_ROWS {
            t.register_aggregate(r);
        }
        for r in CATALOG_SET_RETURNING_ROWS {
            t.register_set_returning(r);
        }
        for r in CATALOG_WINDOW_ROWS {
            t.register_window(r);
        }
    #{rust_hand_resolved_calls}
    }

    /// One cast spec/types/casts.toml classifies `traps = false` (functions.md §15): it raises
    /// nothing for any source value. `preserves_equality` says equal sources give equal results.
    pub struct CastTrapDesc {
        pub from: &'static str,
        pub to: &'static str,
        pub preserves_equality: bool,
    }

    /// Every non-trapping cast, in casts.toml order (the planner's safe-conjunct gate,
    /// planner.md §3.5). A cast absent from this table may trap.
    #[rustfmt::skip]
    pub const NON_TRAPPING_CASTS: &[CastTrapDesc] = &[
    #{non_trapping_casts.map { |f, t, pe| "    CastTrapDesc { from: #{rust_str(f)}, to: #{rust_str(t)}, preserves_equality: #{pe} }," }.join("\n")}
    ];

    /// One row of spec/types/casts.toml: a preloaded entry of every environment's cast registry
    /// (layout-classes.md §13.9 item 1), applying in `context` ("explicit", "assignment" or
    /// "implicit").
    pub struct CastRowDesc {
        pub from: &'static str,
        pub to: &'static str,
        pub context: &'static str,
    }

    /// Every row of casts.toml, in file order.
    #[rustfmt::skip]
    pub const CAST_ROWS: &[CastRowDesc] = &[
    #{cast_rows.map { |f, t, m| "    CastRowDesc { from: #{rust_str(f)}, to: #{rust_str(t)}, context: #{rust_str(m)} }," }.join("\n")}
    ];

    /// One row of the argument-coercion cost table (arg-coercion.md §3): an
    /// argument from `from` (a scalar id, or "integer_literal" / "decimal_literal") may stand in a slot
    /// of scalar type `to` at `cost`.
    pub struct ArgCoercionDesc {
        pub from: &'static str,
        pub to: &'static str,
        pub cost: u32,
    }

    /// Every argument coercion: casts.toml's implicit casts, then compare.toml's literal rows.
    /// A pair absent from this table never coerces.
    #[rustfmt::skip]
    pub const ARG_COERCIONS: &[ArgCoercionDesc] = &[
    #{arg_coercions.map { |f, t, c| "    ArgCoercionDesc { from: #{rust_str(f)}, to: #{rust_str(t)}, cost: #{c} }," }.join("\n")}
    ];

    /// The binary operator symbols a host may overload (catalog.toml `overloadable_operators`).
    #[rustfmt::skip]
    pub const OVERLOADABLE_OPERATORS: &[&str] = #{rust_slice(overloadable_operators)};

    /// Infix predicates requiring a host-defined operand and boolean result.
    #[rustfmt::skip]
    pub const HOST_PREDICATE_OPERATORS: &[&str] = #{rust_slice(host_predicate_operators)};
  RS
end

def rust_range_entry(r)
  [
    "    RangeDesc {",
    "        id: #{rust_str(r['id'])},",
    "        element: #{rust_str(r['element'])},",
    "        aliases: #{rust_slice(r['aliases'] || [])},",
    "        discrete: #{r['discrete'] ? 'true' : 'false'},",
    "    },",
  ].join("\n")
end

def rust_ranges_file(ranges)
  <<~RS
    // @generated by scripts/gen_catalog.rb from spec/types/ranges.toml — DO NOT EDIT.
    //
    // Range-type descriptor table (CLAUDE.md §4/§5): the six built-in PostgreSQL range
    // types as DATA. The recursive value codec / comparator / text-I/O / canonicalize rule
    // that CONSUME this are hand-written per core (§5 forbids codegenning them; derived from
    // the element type, byte-identical by construction). Regenerate with `mise run codegen`;
    // `mise run verify` fails if this file is stale. Reasoning: ../../../spec/design/ranges.md.

    /// One range type's metadata, mirroring a `[[range]]` entry in spec/types/ranges.toml.
    /// `element` is a scalar id (../../../spec/types/scalars.toml) — the subtype the range is
    /// built over; `discrete` marks an integer/date subtype stored in canonical `[)` form.
    pub struct RangeDesc {
        pub id: &'static str,
        pub element: &'static str,
        pub aliases: &'static [&'static str],
        pub discrete: bool,
    }

    /// Every built-in range type, in ranges.toml order.
    #[rustfmt::skip]
    pub const RANGES: &[RangeDesc] = &[
    #{ranges.map { |r| rust_range_entry(r) }.join("\n")}
    ];
  RS
end

# --- Go ----------------------------------------------------------------------

def go_str(s) = %("#{s}")
def go_slice(arr) = arr.empty? ? "[]string{}" : "[]string{#{arr.map { |x| go_str(x) }.join(', ')}}"

# go_row is one row of a generated registration array: a composite literal of fields (gofmt-aligned).
def go_row(fields)
  w = fields.map { |k, _| k.length }.max
  lines = fields.map { |k, v| "\t\t#{k}:#{' ' * (w - k.length + 1)}#{v}," }
  "\t{\n#{lines.join("\n")}\n\t},"
end

def go_entry(op)
  fields = [
    ["Name",          go_str(op["name"])],
    ["Symbol",        go_str(op["symbol"] || "")],
    ["Kind",          go_str(op["kind"])],
    ["Arity",         op["arity"].to_s],
    ["ArgFamilies",   go_slice(op["arg_families"])],
    *(op["arg_types"] ? [["ArgTypes", go_slice(op["arg_types"])]] : []),
    ["ArgResolution", go_str(op["arg_resolution"])],
    ["Result",        go_str(op["result"])],
    ["Null",          go_str(op["null"])],
    ["Precedence",    (op["precedence"] || 0).to_s],
    ["Errors",        go_slice(op["errors"])],
    ["ArgNames",      go_slice(op["arg_names"] || [])],
    ["ArgDefaults",   go_slice(op["arg_defaults"] || [])],
    ["Volatility",    go_str(op.fetch("volatility"))],
    ["Variadic",      variadic_bool(op)],
    ["Cost",          (op["cost"] || 0).to_s],
    ["Traps",         op_traps(op).to_s],
    ["PreservesEq",   op_preserves_equality(op).to_s],
    ["Commutator",    go_str(op["commutator"] || "")],
    ["Negator",       go_str(op["negator"] || "")],
    ["Selectivity",   go_str(op["selectivity"] || "opaque")],
  ]
  go_row(fields)
end

def go_agg_entry(ag)
  fields = [
    ["Name",        go_str(ag["name"])],
    ["Surface",     go_str(ag["surface"])],
    ["Arg",         go_str(ag["arg"])],
    ["ArgFamilies", go_slice(ag["arg_families"] || [])],
    ["Result",      go_str(ag["result"])],
    ["Null",        go_str(ag["null"])],
    ["Errors",      go_slice(ag["errors"])],
  ]
  go_row(fields)
end

def go_srf_entry(sf)
  fields = [
    ["Name",          go_str(sf["name"])],
    ["Surface",       go_str(sf["surface"])],
    ["Arity",         sf["arity"].to_s],
    ["ArgFamilies",   go_slice(sf["arg_families"] || [])],
    ["ArgResolution", go_str(sf["arg_resolution"])],
    ["Result",        go_str(sf["result"])],
    ["Column",        go_str(sf["column"])],
    ["ColumnSource",  go_str(sf["column_source"])],
    ["Null",          go_str(sf["null"])],
    ["Errors",        go_slice(sf["errors"])],
  ]
  go_row(fields)
end

def go_window_entry(w)
  fields = [
    ["Name",           go_str(w["name"])],
    ["Surface",        go_str(w["surface"])],
    ["Args",           go_str(w["args"])],
    ["ArgFamilies",    go_slice(w["arg_families"] || [])],
    ["Result",         go_str(w["result"])],
    ["FrameSensitive", w["frame_sensitive"] ? "true" : "false"],
    ["RequiresOrder",  w["requires_order"] ? "true" : "false"],
    ["Null",           go_str(w["null"])],
    ["Errors",         go_slice(w["errors"])],
  ]
  go_row(fields)
end

# The hand-resolved names' registration calls, each flagged when it returns a set.
def go_hand_resolved_calls
  sets = hand_resolved_set_returning
  hand_resolved_functions.map { |n| "\tt.registerHandResolved(#{go_str(n)}, #{sets.include?(n)})" }.join("\n")
end

def go_file(ops, aggs, srfs, wins)
  <<~GO
    // Code generated by scripts/gen_catalog.rb from spec/functions/catalog.toml. DO NOT EDIT.
    //
    // The built-in function and operator registrations (CLAUDE.md §5: the codegen "middle path"):
    // the descriptor types, the catalog rows, and registerCatalogRows, the function half of
    // registerBuiltins (builtin-registration.md §7 step 6a), which registers each row into the
    // reserved component's tier. DATA only — the resolver, executor, and the evaluation logic that
    // CONSUME the registrations are hand-written (§5 forbids codegenning those) and read them through
    // the registry (reserved_tier.go), never these arrays. Regenerate with `mise run codegen`;
    // `mise run verify` fails if this file is stale. Reasoning: ../../spec/design/codegen.md.

    package jed

    // OperatorDesc is one operator's metadata, mirroring a [[operator]] entry in catalog.toml.
    // Symbol is "" for operators with no infix symbol (the IS [NOT] NULL tests).
    type operatorDesc struct {
    \tName          string
    \tSymbol        string
    \tKind          string
    \tArity         int
    \tArgFamilies   []string
    \tArgTypes      []string // the one type tuple the row is implemented at; nil = every member tuple
    \tArgResolution string
    \tResult        string
    \tNull          string
    \tPrecedence    int
    \tErrors        []string
    \t// ArgNames holds the parameter names for PostgreSQL named notation (functions.md §11);
    \t// empty = none. ArgDefaults holds the trailing parameters' DEFAULT literals (integer, true / false, 'quoted').
    \tArgNames    []string
    \tArgDefaults []string
    \t// Volatility is the value-stability class (functions.md §12): "immutable" | "stable" |
    \t// "volatile". Default "immutable"; marks a call non-foldable (advisory today).
    \tVolatility string
    \t// Variadic marks the last parameter VARIADIC (array-functions.md §12): a spread of trailing
    \t// args, or a single array via the VARIADIC keyword. Default false.
    \tVariadic bool
    \t// Cost is the per-operator evaluation cost base (functions.md §8): the weight this operator
    \t// charges in place of OperatorEval. 0 = absent ⇒ use the uniform OperatorEval. Size-scaled
    \t// cost (DecimalWork / VarlenCompare / …) is separate from this static base.
    \tCost int64
    \t// Traps is the trap classification (functions.md §15): false asserts the kernel raises
    \t// nothing for any arguments, is immutable, and reads only its arguments. Name-level.
    \tTraps bool
    \t// PreservesEq (with Traps false): equal arguments give equal results (preserves_equality).
    \tPreservesEq bool
    \t// Commutator is the commutator symbol (PostgreSQL's COMMUTATOR): `a op b` is
    \t// `b Commutator a`. "" = none.
    \tCommutator string
    \t// Negator is the negator symbol (PostgreSQL's NEGATOR): `NOT (a op b)` is `a Negator b`
    \t// for non-NULL operands. "" = none.
    \tNegator string
    \t// Selectivity is the estimator class (estimator.md §4): "match" | "matching" | "opaque".
    \tSelectivity string
    \t// kernels are the engine kernels that implement the row (kernels.toml builtin), attached
    \t// when the reserved tier is built (reserved_tier.go); nil for a row a resolver hook types.
    \tkernels []rowKernel
    }

    // AggregateDesc is one aggregate function's metadata, mirroring an [[aggregate]] entry
    // in catalog.toml. Aggregates are not operators (no symbol/precedence/arg_resolution);
    // Arg is "star" (COUNT(*)) or "expr"; Result is a scalar id or a reserved widening id
    // (sum_widen | same_as_input). See spec/design/aggregates.md.
    type aggregateDesc struct {
    \tName        string
    \tSurface     string
    \tArg         string
    \tArgFamilies []string
    \tResult      string
    \tNull        string
    \tErrors      []string
    \t// kernels are the aggregate kernels that implement the row (kernels.toml builtin), attached
    \t// when the reserved tier is built (reserved_tier.go).
    \tkernels []aggregateKernel
    }

    // SetReturningDesc is one set-returning function's metadata, mirroring a [[set_returning]]
    // entry in catalog.toml. An SRF expands its args into a row SET (not a scalar/aggregate
    // value); Result is a reserved set id (set_of_promoted), Column is the fixed output column
    // name, ColumnSource says whether that name is the function's named OUT parameter
    // ("out_param" -- a table alias does not rename it) or the function name ("function" -- a
    // table alias replaces it), and Null = "empty_on_null" (any NULL arg -> zero rows). The
    // uniqueness key is (Name, Arity). See spec/design/functions.md §10.
    type setReturningDesc struct {
    \tName          string
    \tSurface       string
    \tArity         int
    \tArgFamilies   []string
    \tArgResolution string
    \tResult        string
    \tColumn        string
    \tColumnSource  string
    \tNull          string
    \tErrors        []string
    }

    // WindowDesc is one window function's metadata, mirroring a [[window]] entry in catalog.toml.
    // A window function is per-row AND a fold over a frame (spec/design/window.md); Args is the
    // argument shape (none | one | value_offset_default | value_n), Result a scalar id or
    // "same_as_input", FrameSensitive whether it reads the per-row frame, RequiresOrder whether a
    // window ORDER BY is mandatory (42P20). The catalog aggregates are ALSO window functions (with
    // OVER); they are not duplicated here. Uniqueness key is Name.
    type windowDesc struct {
    \tName           string
    \tSurface        string
    \tArgs           string
    \tArgFamilies    []string
    \tResult         string
    \tFrameSensitive bool
    \tRequiresOrder  bool
    \tNull           string
    \tErrors         []string
    \t// kernels are the window kernels that implement the row's call forms (kernels.toml builtin),
    \t// attached when the reserved tier is built (reserved_tier.go).
    \tkernels []windowKernel
    }

    // The catalog rows, in catalog order: registerCatalogRows's input, statically allocated so the
    // registry holds them by pointer and the collector never scans a copy. Nothing else reads them.
    var (
    	catalogOperatorRows = [...]operatorDesc{
    #{ops.map { |op| go_entry(op) }.join("\n").gsub(/^/, "\t")}
    	}
    	catalogAggregateRows = [...]aggregateDesc{
    #{aggs.map { |ag| go_agg_entry(ag) }.join("\n").gsub(/^/, "\t")}
    	}
    	catalogSetReturningRows = [...]setReturningDesc{
    #{srfs.map { |sf| go_srf_entry(sf) }.join("\n").gsub(/^/, "\t")}
    	}
    	catalogWindowRows = [...]windowDesc{
    #{wins.map { |w| go_window_entry(w) }.join("\n").gsub(/^/, "\t")}
    	}
    )

    // registerCatalogRows registers every catalog.toml row into t, the reserved component's tier
    // (builtin-registration.md §7 step 6a), in catalog order: the operators and scalar functions, the
    // aggregates, the set-returning functions, the window functions, then the names resolved by hand
    // (each flagged when it returns a set).
    func registerCatalogRows(t *reservedTier) {
    	for i := range catalogOperatorRows {
    		t.registerOperator(&catalogOperatorRows[i])
    	}
    	for i := range catalogAggregateRows {
    		t.registerAggregate(&catalogAggregateRows[i])
    	}
    	for i := range catalogSetReturningRows {
    		t.registerSetReturning(&catalogSetReturningRows[i])
    	}
    	for i := range catalogWindowRows {
    		t.registerWindow(&catalogWindowRows[i])
    	}
    #{go_hand_resolved_calls}
    }

    // castTrapDesc is one cast spec/types/casts.toml classifies traps = false (functions.md §15):
    // it raises nothing for any source value. PreservesEq says equal sources give equal
    // results.
    type castTrapDesc struct {
    \tFrom        string
    \tTo          string
    \tPreservesEq bool
    }

    // nonTrappingCasts lists every non-trapping cast, in casts.toml order (the planner's
    // safe-conjunct gate, planner.md §3.5). A cast absent from it may trap.
    var nonTrappingCasts = []castTrapDesc{
    #{non_trapping_casts.map { |f, t, pe| "\t{From: #{go_str(f)}, To: #{go_str(t)}, PreservesEq: #{pe}}," }.join("\n")}
    }

    // castRowDesc is one row of spec/types/casts.toml: a preloaded entry of every environment's cast
    // registry (layout-classes.md §13.9 item 1), applying in Context.
    type castRowDesc struct {
    \tFrom    string
    \tTo      string
    \tContext CastContext
    }

    // castRows lists every row of casts.toml, in file order.
    var castRows = []castRowDesc{
    #{cast_rows.map { |f, t, m| "\t{From: #{go_str(f)}, To: #{go_str(t)}, Context: #{GO_CAST_CONTEXTS.fetch(m)}}," }.join("\n")}
    }

    // argCoercionDesc is one row of the argument-coercion cost table (arg-coercion.md §3): an
    // argument from From (a scalar id, or "integer_literal" / "decimal_literal") may stand in a slot
    // of scalar type To at Cost.
    type argCoercionDesc struct {
    \tFrom string
    \tTo   string
    \tCost int
    }

    // argCoercions lists every argument coercion: casts.toml's implicit casts, then compare.toml's
    // literal rows. A pair absent from it never coerces.
    var argCoercions = []argCoercionDesc{
    #{arg_coercions.map { |f, t, c| "\t{From: #{go_str(f)}, To: #{go_str(t)}, Cost: #{c}}," }.join("\n")}
    }

    // overloadableOperators are the binary operator symbols a host may overload (catalog.toml
    // overloadable_operators).
    var overloadableOperators = #{go_slice(overloadable_operators)}

    // Infix predicates requiring a host-defined operand and boolean result.
    var hostPredicateOperators = #{go_slice(host_predicate_operators)}
  GO
end

def go_range_entry(r)
  fields = [
    ["ID",       go_str(r["id"])],
    ["Element",  go_str(r["element"])],
    ["Aliases",  go_slice(r["aliases"] || [])],
    ["Discrete", r["discrete"] ? "true" : "false"],
  ]
  w = fields.map { |k, _| k.length }.max
  lines = fields.map { |k, v| "\t\t#{k}:#{' ' * (w - k.length + 1)}#{v}," }
  "\t{\n#{lines.join("\n")}\n\t},"
end

def go_ranges_file(ranges)
  <<~GO
    // Code generated by scripts/gen_catalog.rb from spec/types/ranges.toml. DO NOT EDIT.
    //
    // Range-type descriptor table (CLAUDE.md §4/§5): the six built-in PostgreSQL range types
    // as DATA. The recursive value codec / comparator / text-I/O / canonicalize rule that
    // CONSUME it are hand-written per core (§5 forbids codegenning them; derived from the
    // element type, byte-identical by construction). Regenerate with `mise run codegen`; `mise run
    // verify` fails if stale. Reasoning: ../../spec/design/ranges.md.

    package jed

    // RangeDesc is one range type's metadata, mirroring a [[range]] entry in
    // spec/types/ranges.toml. Element is a scalar id (the subtype the range is built over);
    // Discrete marks an integer/date subtype stored in canonical [) form.
    type rangeDesc struct {
    \tID       string
    \tElement  string
    \tAliases  []string
    \tDiscrete bool
    }

    // Ranges lists every built-in range type, in ranges.toml order.
    var ranges = []rangeDesc{
    #{ranges.map { |r| go_range_entry(r) }.join("\n")}
    }
  GO
end

# --- TypeScript --------------------------------------------------------------

def ts_str(s) = %("#{s}")
def ts_arr(arr) = "[#{arr.map { |x| ts_str(x) }.join(', ')}]"

def ts_entry(op)
  lines = ["  {"]
  lines << "    name: #{ts_str(op['name'])},"
  lines << "    symbol: #{ts_str(op['symbol'])}," if op["symbol"]
  lines << "    kind: #{ts_str(op['kind'])},"
  lines << "    arity: #{op['arity']},"
  lines << "    argFamilies: #{ts_arr(op['arg_families'])},"
  lines << "    argTypes: #{ts_arr(op['arg_types'])}," if op["arg_types"]
  lines << "    argResolution: #{ts_str(op['arg_resolution'])},"
  lines << "    result: #{ts_str(op['result'])},"
  lines << "    null: #{ts_str(op['null'])},"
  lines << "    precedence: #{op['precedence'] || 0},"
  lines << "    errors: #{ts_arr(op['errors'])},"
  lines << "    argNames: #{ts_arr(op['arg_names'] || [])},"
  lines << "    argDefaults: #{ts_arr(op['arg_defaults'] || [])},"
  lines << "    volatility: #{ts_str(op.fetch('volatility'))},"
  lines << "    variadic: #{variadic_bool(op)},"
  lines << "    cost: #{op['cost'] || 0},"
  lines << "    traps: #{op_traps(op)},"
  lines << "    preservesEquality: #{op_preserves_equality(op)},"
  lines << "    commutator: #{ts_str(op['commutator'] || '')},"
  lines << "    negator: #{ts_str(op['negator'] || '')},"
  lines << "    selectivity: #{ts_str(op['selectivity'] || 'opaque')},"
  lines << "  },"
  lines.join("\n")
end

def ts_agg_entry(ag)
  lines = ["  {"]
  lines << "    name: #{ts_str(ag['name'])},"
  lines << "    surface: #{ts_str(ag['surface'])},"
  lines << "    arg: #{ts_str(ag['arg'])},"
  lines << "    argFamilies: #{ts_arr(ag['arg_families'] || [])},"
  lines << "    result: #{ts_str(ag['result'])},"
  lines << "    null: #{ts_str(ag['null'])},"
  lines << "    errors: #{ts_arr(ag['errors'])},"
  lines << "  },"
  lines.join("\n")
end

def ts_srf_entry(sf)
  lines = ["  {"]
  lines << "    name: #{ts_str(sf['name'])},"
  lines << "    surface: #{ts_str(sf['surface'])},"
  lines << "    arity: #{sf['arity']},"
  lines << "    argFamilies: #{ts_arr(sf['arg_families'] || [])},"
  lines << "    argResolution: #{ts_str(sf['arg_resolution'])},"
  lines << "    result: #{ts_str(sf['result'])},"
  lines << "    column: #{ts_str(sf['column'])},"
  lines << "    columnSource: #{ts_str(sf['column_source'])},"
  lines << "    null: #{ts_str(sf['null'])},"
  lines << "    errors: #{ts_arr(sf['errors'])},"
  lines << "  },"
  lines.join("\n")
end

def ts_window_entry(w)
  lines = ["  {"]
  lines << "    name: #{ts_str(w['name'])},"
  lines << "    surface: #{ts_str(w['surface'])},"
  lines << "    args: #{ts_str(w['args'])},"
  lines << "    argFamilies: #{ts_arr(w['arg_families'] || [])},"
  lines << "    result: #{ts_str(w['result'])},"
  lines << "    frameSensitive: #{w['frame_sensitive'] ? 'true' : 'false'},"
  lines << "    requiresOrder: #{w['requires_order'] ? 'true' : 'false'},"
  lines << "    null: #{ts_str(w['null'])},"
  lines << "    errors: #{ts_arr(w['errors'])},"
  lines << "  },"
  lines.join("\n")
end

# The hand-resolved names' registration calls, each flagged when it returns a set.
def ts_hand_resolved_calls
  sets = hand_resolved_set_returning
  hand_resolved_functions.map { |n| "  t.registerHandResolved(#{ts_str(n)}, #{sets.include?(n)});" }.join("\n")
end

def ts_file(ops, aggs, srfs, wins)
  <<~TS
    // @generated by scripts/gen_catalog.rb from spec/functions/catalog.toml — DO NOT EDIT.
    //
    // The built-in function and operator registrations (CLAUDE.md §5: the codegen "middle path"):
    // the descriptor types, the catalog rows, and registerCatalogRows, the function half of
    // registerBuiltins (builtin-registration.md §7 step 6a), which registers each row into the
    // reserved component's tier. DATA only — the resolver, executor, and the evaluation logic that
    // CONSUME the registrations are hand-written (§5 forbids codegenning those) and read them through
    // the registry (reserved_tier.ts), never these arrays. Regenerate with `mise run codegen`;
    // `mise run verify` fails if this file is stale. Reasoning: ../../../spec/design/codegen.md.

    import type { ReservedTier } from "./reserved_tier.ts";

    // One operator's metadata, mirroring a [[operator]] entry in catalog.toml. `symbol` is
    // absent for operators with no infix symbol (the IS [NOT] NULL tests).
    export interface OperatorDesc {
      name: string;
      symbol?: string;
      kind: string;
      arity: number;
      argFamilies: readonly string[];
      /** The one type tuple the row is implemented at; absent = every member tuple. */
      argTypes?: readonly string[];
      argResolution: string;
      result: string;
      null: string;
      precedence: number;
      errors: readonly string[];
      // Parameter names for PostgreSQL named notation (functions.md §11); empty = none.
      argNames: readonly string[];
      // Integer-literal DEFAULTs for the trailing parameters; empty = none.
      argDefaults: readonly string[];
      // Value-stability class (functions.md §12): "immutable" | "stable" | "volatile".
      // Default "immutable"; marks a call non-foldable (advisory today).
      volatility: string;
      // VARIADIC flag (array-functions.md §12): the last parameter collects a spread of trailing
      // args, or a single array via the VARIADIC keyword. Default false.
      variadic: boolean;
      // Per-operator evaluation cost base (functions.md §8): the weight this operator charges in
      // place of operatorEval. 0 = absent ⇒ use the uniform operatorEval. Size-scaled cost
      // (decimalWork / varlenCompare / …) is separate from this static base.
      cost: number;
      // Trap classification (functions.md §15): false asserts the kernel raises nothing for any
      // arguments, is immutable, and reads only its arguments. Name-level. Default true.
      traps: boolean;
      // With traps = false: equal arguments give equal results (functions.md §15).
      preservesEquality: boolean;
      // The commutator symbol (PostgreSQL's COMMUTATOR): `a op b` is `b commutator a`. "" = none.
      commutator: string;
      // The negator symbol (PostgreSQL's NEGATOR): `NOT (a op b)` is `a negator b` for non-NULL
      // operands. "" = none.
      negator: string;
      // The estimator selectivity class (estimator.md §4): "match" | "matching" | "opaque".
      selectivity: string;
    }

    // One aggregate function's metadata, mirroring an [[aggregate]] entry in catalog.toml.
    // Aggregates are not operators (no symbol/precedence/argResolution); `arg` is "star"
    // (COUNT(*)) or "expr"; `result` is a scalar id or a reserved widening id (sum_widen |
    // same_as_input). See spec/design/aggregates.md.
    export interface AggregateDesc {
      name: string;
      surface: string;
      arg: string;
      argFamilies: readonly string[];
      result: string;
      null: string;
      errors: readonly string[];
    }

    // One set-returning function's metadata, mirroring a [[set_returning]] entry in
    // catalog.toml. An SRF expands its args into a row SET (not a scalar/aggregate value);
    // `result` is a reserved set id (set_of_promoted), `column` is the fixed output column
    // name, `columnSource` says whether that name is the function's named OUT parameter
    // ("out_param" — a table alias does not rename it) or the function name ("function" — a
    // table alias replaces it), and `null` = "empty_on_null" (any NULL arg → zero rows). The
    // uniqueness key is (name, arity). See spec/design/functions.md §10.
    export interface SetReturningDesc {
      name: string;
      surface: string;
      arity: number;
      argFamilies: readonly string[];
      argResolution: string;
      result: string;
      column: string;
      columnSource: string;
      null: string;
      errors: readonly string[];
    }

    // One window function's metadata, mirroring a [[window]] entry in catalog.toml. A window
    // function is per-row AND a fold over a frame (spec/design/window.md); `args` is the argument
    // shape (none | one | value_offset_default | value_n), `result` a scalar id or "same_as_input",
    // `frameSensitive` whether it reads the per-row frame, `requiresOrder` whether a window ORDER BY
    // is mandatory (42P20). The catalog aggregates are ALSO window functions (with OVER); they are
    // not duplicated here. Uniqueness key is `name`.
    export interface WindowDesc {
      name: string;
      surface: string;
      args: string;
      argFamilies: readonly string[];
      result: string;
      frameSensitive: boolean;
      requiresOrder: boolean;
      null: string;
      errors: readonly string[];
    }

    // The catalog rows, in catalog order: registerCatalogRows's input, held by reference by the
    // registry. Nothing else reads them.
    const CATALOG_OPERATOR_ROWS: readonly OperatorDesc[] = [
    #{ops.map { |op| ts_entry(op) }.join("\n")}
    ];
    const CATALOG_AGGREGATE_ROWS: readonly AggregateDesc[] = [
    #{aggs.map { |ag| ts_agg_entry(ag) }.join("\n")}
    ];
    const CATALOG_SET_RETURNING_ROWS: readonly SetReturningDesc[] = [
    #{srfs.map { |sf| ts_srf_entry(sf) }.join("\n")}
    ];
    const CATALOG_WINDOW_ROWS: readonly WindowDesc[] = [
    #{wins.map { |w| ts_window_entry(w) }.join("\n")}
    ];

    // registerCatalogRows registers every catalog.toml row into t, the reserved component's tier
    // (builtin-registration.md §7 step 6a), in catalog order: the operators and scalar functions, the
    // aggregates, the set-returning functions, the window functions, then the names resolved by hand
    // (each flagged when it returns a set).
    export function registerCatalogRows(t: ReservedTier): void {
      for (const d of CATALOG_OPERATOR_ROWS) t.registerOperator(d);
      for (const d of CATALOG_AGGREGATE_ROWS) t.registerAggregate(d);
      for (const d of CATALOG_SET_RETURNING_ROWS) t.registerSetReturning(d);
      for (const d of CATALOG_WINDOW_ROWS) t.registerWindow(d);
    #{ts_hand_resolved_calls}
    }

    // One cast spec/types/casts.toml classifies traps = false (functions.md §15): it raises nothing
    // for any source value. `preservesEquality` says equal sources give equal results.
    export interface CastTrapDesc {
      from: string;
      to: string;
      preservesEquality: boolean;
    }

    // Every non-trapping cast, in casts.toml order (the planner's safe-conjunct gate,
    // planner.md §3.5). A cast absent from this table may trap.
    export const NON_TRAPPING_CASTS: readonly CastTrapDesc[] = [
    #{non_trapping_casts.map { |f, t, pe| "  { from: #{ts_str(f)}, to: #{ts_str(t)}, preservesEquality: #{pe} }," }.join("\n")}
    ];

    // One row of spec/types/casts.toml: a preloaded entry of every environment's cast registry
    // (layout-classes.md §13.9 item 1), applying in `context`.
    export interface CastRowDesc {
      from: string;
      to: string;
      context: "explicit" | "assignment" | "implicit";
    }

    // Every row of casts.toml, in file order.
    export const CAST_ROWS: readonly CastRowDesc[] = [
    #{cast_rows.map { |f, t, m| "  { from: #{ts_str(f)}, to: #{ts_str(t)}, context: #{ts_str(m)} }," }.join("\n")}
    ];

    // One row of the argument-coercion cost table (arg-coercion.md §3): an
    // argument from `from` (a scalar id, or "integer_literal" / "decimal_literal") may stand in a slot
    // of scalar type `to` at `cost`.
    export interface ArgCoercionDesc {
      from: string;
      to: string;
      cost: number;
    }

    // Every argument coercion: casts.toml's implicit casts, then compare.toml's literal rows.
    // A pair absent from this table never coerces.
    export const ARG_COERCIONS: readonly ArgCoercionDesc[] = [
    #{arg_coercions.map { |f, t, c| "  { from: #{ts_str(f)}, to: #{ts_str(t)}, cost: #{c} }," }.join("\n")}
    ];

    // The binary operator symbols a host may overload (catalog.toml overloadable_operators).
    export const OVERLOADABLE_OPERATORS: readonly string[] = #{ts_arr(overloadable_operators)};

    // Infix predicates requiring a host-defined operand and boolean result.
    export const HOST_PREDICATE_OPERATORS: readonly string[] = #{ts_arr(host_predicate_operators)};
  TS
end

def ts_range_entry(r)
  lines = ["  {"]
  lines << "    id: #{ts_str(r['id'])},"
  lines << "    element: #{ts_str(r['element'])},"
  lines << "    aliases: #{ts_arr(r['aliases'] || [])},"
  lines << "    discrete: #{r['discrete'] ? 'true' : 'false'},"
  lines << "  },"
  lines.join("\n")
end

def ts_ranges_file(ranges)
  <<~TS
    // @generated by scripts/gen_catalog.rb from spec/types/ranges.toml — DO NOT EDIT.
    //
    // Range-type descriptor table (CLAUDE.md §4/§5): the six built-in PostgreSQL range
    // types as DATA. The recursive value codec / comparator / text-I/O / canonicalize rule
    // that CONSUME this are hand-written per core (§5 forbids codegenning them; derived from
    // the element type, byte-identical by construction). Regenerate with `mise run codegen`;
    // `mise run verify` fails if this file is stale. Reasoning: ../../../spec/design/ranges.md.

    // One range type's metadata, mirroring a [[range]] entry in spec/types/ranges.toml.
    // `element` is a scalar id (the subtype the range is built over); `discrete` marks an
    // integer/date subtype stored in canonical `[)` form.
    export interface RangeDesc {
      id: string;
      element: string;
      aliases: readonly string[];
      discrete: boolean;
    }

    // Every built-in range type, in ranges.toml order.
    export const RANGES: readonly RangeDesc[] = [
    #{ranges.map { |r| ts_range_entry(r) }.join("\n")}
    ];
  TS
end

# --- driver ------------------------------------------------------------------

def main
  check = ARGV.include?("--check")
  ops = operators
  aggs = aggregates
  srfs = set_returning
  wins = windows
  rngs = ranges
  stale = []

  TARGETS.each do |rel, builder, core|
    path = File.join(REPO, rel)
    core_ops = ops.select { |o| Array(o.fetch("cores", CORES)).include?(core) }
    core_srfs = srfs.select { |s| Array(s.fetch("cores", CORES)).include?(core) }
    content = send(builder, core_ops, aggs, core_srfs, wins)
    if check
      current = File.exist?(path) ? File.read(path) : nil
      stale << rel unless current == content
    else
      File.write(path, content)
      puts "wrote #{rel}"
    end
  end

  RANGE_TARGETS.each do |rel, builder|
    path = File.join(REPO, rel)
    content = send(builder, rngs)
    if check
      current = File.exist?(path) ? File.read(path) : nil
      stale << rel unless current == content
    else
      File.write(path, content)
      puts "wrote #{rel}"
    end
  end

  if check
    unless stale.empty?
      stale.each { |rel| warn "STALE: #{rel} — run 'mise run codegen'" }
      exit 1
    end
    puts "OK: #{TARGETS.length + RANGE_TARGETS.length} generated files current " \
         "(#{ops.length} operators, #{aggs.length} aggregates, #{srfs.length} set-returning, " \
         "#{wins.length} window, #{rngs.length} ranges)"
  end
end

main
