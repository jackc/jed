#!/usr/bin/env ruby
# frozen_string_literal: true

# Validate the function/operator catalog (catalog.toml) for internal coherence and
# cross-references into the type tables and error registry. Test-time only
# (CLAUDE.md §5); run via `mise run verify`. This is a COHERENCE checker — it does NOT
# re-implement three-valued logic. Checks, with no engine required:
#
#   1. schema_version == 2
#   2. each operator has the fields required for its kind; arity == arg_families
#      length; null_test => arity 1; comparison => arity 2
#   3. every arg_families entry is "any", a real `family` in scalars.toml, or a
#      polymorphic pseudo-family (anyarray | anyelement | anycompatiblearray | anycompatible —
#      array-functions.md §2)
#   4. result is a scalar id in scalars.toml ("boolean"), a reserved id (promoted |
#      anyarray | anyelement | anycompatiblearray), or a concrete array result `<scalar>[]`
#      (array_positions → i32[])
#   5. an operator's arg_resolution is "none": a row over a family pair registers once per
#      member type pair, PostgreSQL's per-pair operators, with no promotion before its kernel runs
#      (builtin-registration.md §8 item 14); only a set_returning row may "promote" (12)
#   6. null is "propagates" | "detects" | "kleene" | "null_safe" | "none" (null_safe = the
#      NULL-safe equality discipline of IS [NOT] DISTINCT FROM; none = the non-strict array
#      builders + the range constructors — the kernel handles NULL (a NULL range bound is an
#      infinite bound), the resolver does not short-circuit it)
#   7. every code in `errors` exists in registry.toml
#   8. kind is a known kind (comparison | null_test | arithmetic | logical | concat;
#      function reserved). "concat" is the `||` array concatenation operator (§8).
#   9. each (name, arg_families) signature is unique, and each punctuation symbol is
#      unique per (kind, arity, arg_families). Operators may be OVERLOADED across
#      operand families — one row per family signature sharing name+symbol (e.g. `=`
#      for integer×integer and text×text) — so name/symbol alone need not be unique.
#  10. precedence, if present, is an integer (the parser precedence tower; absent for
#      operators with no infix/prefix precedence, e.g. future named functions)
#  11. each [[aggregate]] (kind = "aggregate") has its own field set (name/kind/surface/
#      arg/result/null/errors, + arg_families unless arg = "star"); result is a scalar id
#      or a reserved aggregate result (sum_widen | same_as_input); null is "aggregate";
#      (name, arg_families) is unique. Aggregates are NOT operators (no symbol/precedence/
#      arg_resolution/arity), so they skip the operator-only checks above (functions.md).
#  12. each [[set_returning]] (kind = "set_returning"; unique on (name, arity, arg_families)) has its own field set (name/kind/
#      surface/arity/arg_families/arg_resolution/result/column/column_source/null/errors); arity ==
#      arg_families length; result is a scalar id, a concrete array `<scalar>[]`, or a
#      reserved set id (set_of_promoted);
#      null is "empty_on_null"; column is a non-empty string. "promote" requires each
#      operand family to have a promotion rule (NOT a comparable pair — an SRF widens its
#      own args among themselves, it never compares two families). (name, arity) is unique. A row
#      may declare PostgreSQL's parameter names (arg_names, one per argument), trailing defaults
#      (arg_defaults, SQL literal text, at most arity), a volatility (absent: immutable) and cores.
#      column_source is out_param|function; a "function" column equals the surface; every
#      overload of one name agrees on column + column_source (the cores look it up by name).
#  13. OPTIONAL named/default args (scalar functions — functions.md §11): if present,
#      arg_names is a string array of length == arity with no duplicates; arg_defaults is a
#      string array of integer literals, length ≤ arity, filling only TRAILING slots. Across
#      a function's overloads a parameter name maps to one position (so named→slot resolution
#      is overload-independent).
#  14. Required volatility: immutable|stable|volatile (persisted-index admission).
#  15. OPTIONAL variadic (array-functions.md §12): if present, a boolean; true only on a scalar
#      function with non-empty arg_families and no arg_defaults.
#  16. OPTIONAL cost (functions.md §8): if present, a positive integer — the per-operator
#      evaluation base. Absent ⇒ the uniform operator_eval. NAME-level: overloads sharing a name
#      must agree.
#  17. OPTIONAL traps (functions.md §15): if present, a boolean, only on a scalar function
#      (kind = "function"); absent ⇒ true. traps = false requires errors = [], volatility =
#      "immutable", and a boolean preserves_equality (which is otherwise absent). NAME-level: every
#      overload sharing a name agrees on both (the planner looks them up by name).
#  18. The argument-coercion cost table (../design/arg-coercion.md §3; arg_coercions.rb): its value
#      rows are casts.toml's implicit casts, each of which declares a positive integer
#      `coercion_cost` (no other cast does); its literal rows are compare.toml's [[arg_coercion]]
#      rows, whose `from` is a literal source (integer_literal | decimal_literal) and whose `to` is a
#      role type (23). Each (from, to) once, costs positive. The bands hold: every row staying in
#      its source's family is cheaper than every row leaving it, and every row entering the float
#      family from outside costs more than every other row (an integer argument prefers decimal to
#      float, arg-coercion.md §6.3).
#  19. OPTIONAL commutator (builtin-registration.md §3.3 item 6): a symbol, only on a binary
#      operator with a symbol. A row with arg_families [L, R] has a commutator row: one with that
#      symbol and arg_families [R, L]. SYMBOL-level: overloads sharing a symbol agree.
#  20. OPTIONAL negator: a symbol other than the row's own, only on a binary operator with a symbol
#      and a boolean result; its row has the same arg_families and a boolean result. SYMBOL-level.
#  21. OPTIONAL selectivity (estimator.md §4): "match" | "matching" | "opaque", only on a boolean
#      operator. NAME-level.
#  22. The engine-kernel catalog, kernels.toml (builtin-registration.md §3.2 item 5, D2, D3): names
#      unique and snake_case; each slot has exactly one non-empty `classes` (layout_classes.toml ids)
#      or `types` (scalars.toml ids); the facts are well-formed (traps = false needs errors = [] and
#      immutable; preserves_equality needs traps = false; errors in registry.toml; cost units in
#      ../cost/schedule.toml; host, when present, a boolean). Each `builtin` signature names a
#      catalog row of that name and arity whose arg_families admit its types (or, in its `families`
#      form, a row with exactly those families, at every tuple of their member types), whose facts
#      equal the kernel's (volatility, traps, preserves_equality, strict ⇔ null = "propagates",
#      errors, cost), and whose argument types and result type meet the kernel's contract.
#  23. scalars.toml's `role` (builtin-registration.md D6): a boolean on every type; boolean, text
#      and each literal source's default type (i64, decimal) are role types.
#  24. compare.toml's [[promotion]] and [[comparable]] rows are derived (D8, D9): over every ordered
#      pair of built-in types, the comparison type the rows give equals the one D9's operator rule
#      gives from casts.toml's implicit casts, their coercion costs and the preferred flags; the
#      promotion rows are exactly the comparable families, max-rank for a tower of one-way implicit
#      casts; and PostgreSQL's select_common_type over the same data unifies exactly the comparable
#      pairs, to the same type when one cast direction is implicit.
#  25. D9's unknown-argument rule (PostgreSQL's category and preferred-type narrowing) selects what
#      the family rule it replaced selected, over every tie set the built-in coercion pass can meet
#      (each function name and arity, unknown-position set and assignment of typed sources), except
#      the shapes listed in UNKNOWN_RULE_EXCEPTIONS (none).
#  26. kernels.toml's type codecs (builtin-registration.md §3.6 item 1): every scalars.toml type has
#      exactly one [[codec]] naming it; names are unique among codecs and kernels; typmod is one of
#      none | length | decimal | precision | interval; host is a boolean and true only on a codec
#      whose class a host may claim (layout_classes.toml host), with typmod "none" and no session
#      input.
#  27. kernels.toml's resolver hooks (builtin-registration.md §3.1 item 7, §7 step 6b): names are
#      unique among hooks, kernels and codecs and spelled resolve_<…>; call is scalar | from; each
#      hook's functions are sorted and unique, and no name has two hooks of one call position. A
#      scalar hook's names are catalog function rows' or hand_resolved_functions names; a FROM
#      hook's are [[set_returning]] rows' or hand-resolved set-returning names (with the
#      hand_resolved_functions FROM-only ones). Every name the generic catalog path cannot resolve has
#      one: every VARIADIC row, every row with a polymorphic slot and every hand_resolved_functions
#      name that is not an aggregate, a window function, a grammar form (grouping, merge_action) or
#      reserved with no resolver (generate_subscripts, string_to_table) has a scalar or FROM hook,
#      and every [[set_returning]] row of the core's view a FROM hook or set kernels (28).
#  28. The row kernels (builtin-registration.md §7 step 6c item 1): every catalog.toml operator row
#      and scalar function row no scalar resolver hook types (the range constructors included in the
#      hooked names) has each tuple of its families' member types implemented by exactly one
#      kernel's `builtin` entry, and every [[window]] row each of its call forms by exactly one window
#      kernel's (window = true; its facts the row's errors and frame_sensitive, immutable, cost
#      window_result), and every [[aggregate]] row each of its argument type tuples by exactly one
#      aggregate kernel's (aggregate = true, builtin-registration.md §8 item 12 (a); its facts the
#      row's errors, non-strict, cost aggregate_accumulate). Every hand-resolved aggregate
#      (HAND_RESOLVED_AGGREGATES: the ordered-set and hypothetical-set ones, which are
#      HOOKLESS_AGGREGATES, and json[b]_object_agg[_unique]) has at least one aggregate kernel
#      naming it alone ({ name }), of its kind (direct_args for an ordered-set one, hypothetical for
#      a hypothetical-set one), no two of one name with the same contract. Every [[set_returning]]
#      row no FROM hook types has each tuple of its families' member types implemented by exactly
#      one set kernel's `builtin` entry (set_returning = true; its facts the row's errors,
#      volatility, strict, cost generated_row; its result the row's, or its columns the function's
#      OUT parameters, the last the row's column and result; builtin-registration.md §7 step 6c
#      item 4).
#  29. The family binding (builtin-registration.md §5 item 1, §7 step 6c item 6b): a family with a
#      non-role member has exactly one member, the type the family is named for (a slot naming it is
#      that type's exact slot), and a family of several members holds role types only (the role
#      groups: integer, float). Every catalog.toml arg_families entry and kernels.toml `families`
#      entry that is not a polymorphic pseudo-family, the numeric pseudo-family or a container
#      `<scalar>[]` names a scalars.toml family.
#
# Exit 0 = catalog is internally coherent and cross-references resolve; nonzero =
# the offending problem.

require "bundler/setup"
require "toml-rb"
require "set"
require_relative "arg_coercions"

FUNC_DIR = __dir__
SPEC_DIR = File.expand_path("..", FUNC_DIR)

# Polymorphic pseudo-families (../design/array-functions.md §2). NOT real families in
# scalars.toml (not storable, no id/codec) — catalog CONTRACT TOKENS the hand-written resolver
# interprets: `anyarray` matches any array arg (binds ELEM := its element type); `anyrange` matches
# any range arg (binds ELEM := its element type — range-functions.md §1); `anyelement` matches any
# arg (binds/checks ELEM). Admitted in arg_families AND, for the array builders' / range constructors'
# result, as reserved result codes (anyarray = ELEM[], anyrange = ELEM-range, anyelement = ELEM).
# `anycompatiblearray` / `anycompatible` are PostgreSQL's widening spellings of the same two slots
# (array-functions.md §2.1): ELEM binds to the COMMON type of their arguments (grammar.md §25)
# rather than requiring equal types, and the result code `anycompatiblearray` = ELEM[].
# `anyenum` matches an argument of any enum type and binds ENUM := that type (../design/enum.md §6);
# its result codes are `anyenum` (= ENUM) and `anyarray` (= ENUM[], enum_range's).
POLYMORPHIC_FAMILIES = %w[anyarray anyrange anyelement anycompatiblearray anycompatible anyenum].to_set

# A fixed container slot of a scalar function row: an array of one scalar type ("text[]"), which
# stands for itself as a polymorphic family does (builtin-registration.md §7 step 6c item 4).
def container_family?(fam, scalar_ids)
  fam.is_a?(String) && fam.end_with?("[]") && scalar_ids.include?(fam.delete_suffix("[]"))
end

# The built-in range types' ids (ranges.toml), a fixed range result's names.
def range_type_ids
  @range_type_ids ||= TomlRB.load_file(File.join(SPEC_DIR, "types", "ranges.toml"))["range"].map { |r| r["id"] }.to_set
end

# An arg_defaults entry: a literal read by its parameter's type — an integer, true / false, or a
# quoted string ('{}', 'use_json_null').
DEFAULT_LITERAL = /\A(-?\d+|true|false|'(?:[^']|'')*')\z/

# `none` is the non-strict discipline (array_append/prepend/cat): the resolver does NOT
# short-circuit a NULL argument — the kernel handles NULL itself (array-functions.md §4).
RESERVED_RESULTS = %w[promoted anyarray anyrange anyelement anycompatiblearray anyenum].to_set
# "concat" is the `||` array concatenation operator's kind (array-functions.md §8): a binary infix
# operator with its own precedence, polymorphic over anyarray/anyelement like the array functions.
# "containment" is the kind of the array containment/overlap operators `@>`/`<@`/`&&`
# (array-functions.md §10): binary infix, `(anyarray, anyarray) → boolean`, sharing `||`'s precedence.
KNOWN_KINDS      = %w[comparison null_test arithmetic logical function concat containment].to_set
NULL_BEHAVIORS   = %w[propagates detects null_safe kleene none].to_set
RESOLUTIONS      = %w[promote none].to_set # set_returning rows; an operator row is "none"
OPERATOR_RESOLUTIONS = %w[none].to_set
VOLATILITIES     = %w[immutable stable volatile].to_set
REQUIRED_FIELDS  = %w[name kind arity arg_families arg_resolution result null errors].freeze

# Aggregate functions (kind = "aggregate") use a distinct field set and validation
# branch — they are not operators (functions.md). `result` accepts a scalar id or one of
# these reserved widening ids; `null` is the single "aggregate" skip-NULL discipline.
RESERVED_AGG_RESULTS = %w[sum_widen same_as_input array_of_input].to_set
AGG_ARGS             = %w[star expr].to_set
# Aggregate argument pseudo-families: "any" (unconstrained) and "numeric" (the integer, decimal, or
# float family — the two-argument statistical aggregates, ../design/aggregates.md §23).
AGG_PSEUDO_FAMILIES  = %w[any numeric].to_set
AGG_NULL_BEHAVIORS   = %w[aggregate].to_set
AGG_REQUIRED_FIELDS  = %w[name kind surface arg result null errors].freeze

# Set-returning functions (kind = "set_returning") use a distinct field set and validation
# branch — they expand args into a row set, fitting neither operator nor aggregate (functions.md
# §10). `result` accepts a scalar id, a concrete array `<scalar>[]`, or a reserved set id; `null`
# is the single "empty_on_null"
# discipline; the uniqueness key is (name, arity). An SRF arg_family may also be a polymorphic
# pseudo-family (anyarray/anyelement — unnest, array-functions.md §2), interpreted by the
# hand-written resolver exactly as for the array functions. The reserved set results:
#   set_of_promoted — a row set of one column at the promoted integer type of the args (generate_series).
#   set_of_element  — a row set of one column at the ELEM bound from the anyarray arg (unnest).
RESERVED_SRF_RESULTS = %w[set_of_promoted set_of_element].to_set
SRF_NULL_BEHAVIORS   = %w[empty_on_null].to_set
SRF_REQUIRED_FIELDS  = %w[name kind surface arity arg_families arg_resolution result column column_source null errors].freeze
# PostgreSQL's parameter names and trailing defaults, the volatility (absent: immutable) and the
# cores whose view has the row (a Go-first step's, builtin-registration.md §7 step 6c item 4).
SRF_OPTIONAL_FIELDS  = %w[arg_names arg_defaults volatility cores].freeze
# Where an SRF's output column name comes from (functions.md §10): a named OUT parameter (a table
# alias does not rename it) or the function name (a table alias replaces it).
SRF_COLUMN_SOURCES   = %w[out_param function].to_set

# Window functions (kind = "window") use a distinct field set and validation branch — per-row
# AND a fold over a frame (window.md). `result` accepts a scalar id or "same_as_input"; `args` is
# the argument shape; `null` one of the window NULL disciplines; uniqueness key is `name`.
WIN_ARGS             = %w[none one value_offset_default value_n].to_set
WIN_NULL_BEHAVIORS   = %w[never offset frame aggregate].to_set
RESERVED_WIN_RESULTS = %w[same_as_input].to_set
WIN_REQUIRED_FIELDS  = %w[name kind surface args result frame_sensitive requires_order null errors].freeze

def fail!(msg)
  warn "FAIL: #{msg}"
  exit 1
end

# The cores of the differential set. A catalog row, kernel or resolver hook may name the cores it is
# in so far (`cores`, absent: every core) while a step lands Go first and Rust and TypeScript follow
# (builtin-registration.md §7 step 6c item 4); checks 27 and 28 hold in each core's view.
CORES = %w[go rust ts].freeze

def check_cores(entry, what)
  return unless entry.key?("cores")

  c = entry["cores"]
  ok = c.is_a?(Array) && !c.empty? && c == c.uniq && c.all? { |x| CORES.include?(x) } && c.length < CORES.length
  fail!("#{what}: cores must be a non-empty proper subset of #{CORES.inspect}") unless ok
end

def main
  catalog = TomlRB.load_file(File.join(FUNC_DIR, "catalog.toml"))
  scalars = TomlRB.load_file(File.join(SPEC_DIR, "types", "scalars.toml"))
  compare = TomlRB.load_file(File.join(SPEC_DIR, "types", "compare.toml"))
  registry = TomlRB.load_file(File.join(SPEC_DIR, "errors", "registry.toml"))
  ranges = TomlRB.load_file(File.join(SPEC_DIR, "types", "ranges.toml"))

  # (1) schema_version
  fail!("catalog.toml: schema_version must be 2") unless catalog["schema_version"] == 2

  # reference sets drawn from the canonical type/error tables
  families   = (scalars["type"] || []).map { |t| t["family"] }.to_set
  scalar_ids = (scalars["type"] || []).map { |t| t["id"] }.to_set
  range_ids  = (ranges["range"] || []).map { |r| r["id"] }.to_set
  error_codes = (registry["error"] || []).map { |e| e["code"] }.to_set
  promotion_families = (compare["promotion"] || []).map { |p| p["family"] }.to_set

  operators = catalog["operator"] || []
  fail!("catalog.toml: no [[operator]] entries") if operators.empty?

  name_sigs = []   # [name, arg_families] — unique per overload
  symbol_sigs = [] # [symbol, kind, arity, arg_families] — unique per overload
  param_pos = {}   # [name, param_name] => position — cross-overload name→slot consistency
  costs_by_name = Hash.new { |h, k| h[k] = [] } # name => [explicit cost weights] — must agree (16)
  traps_by_name = Hash.new { |h, k| h[k] = [] } # name => [[traps, preserves_equality]] — must agree (17)

  operators.each do |op|
    id = op["name"] || "(unnamed)"

    # (2) required fields, arity vs arg_families, kind vs arity
    REQUIRED_FIELDS.each do |f|
      fail!("operator #{id}: missing field `#{f}`") unless op.key?(f)
    end
    args = op["arg_families"]
    fail!("operator #{id}: arg_families must be an array") unless args.is_a?(Array)
    fail!("operator #{id}: arity #{op['arity']} != arg_families length #{args.length}") unless op["arity"] == args.length

    kind = op["kind"]
    # (8) known kind
    fail!("operator #{id}: unknown kind #{kind.inspect}") unless KNOWN_KINDS.include?(kind)
    fail!("operator #{id}: null_test must have arity 1") if kind == "null_test" && op["arity"] != 1
    fail!("operator #{id}: comparison must have arity 2") if kind == "comparison" && op["arity"] != 2
    # A comparison spelled with punctuation (= < > <= >=) must carry its `symbol` (catches
    # a forgotten spelling). Keyword-form comparisons have no punctuation symbol — exempt
    # them, like null tests: the NULL-safe comparisons (IS [NOT] DISTINCT FROM,
    # null = "null_safe") and the keyword pattern operators LIKE / ILIKE.
    keyword_comparison =
      op["null"] == "null_safe" || op["name"] == "like" || op["name"] == "ilike"
    if kind == "comparison" && !keyword_comparison && !op.key?("symbol")
      fail!("operator #{id}: comparison must have a `symbol`")
    end

    # (3) arg_families reference real families (or "any", or a polymorphic pseudo-family)
    args.each do |fam|
      next if fam == "any" || POLYMORPHIC_FAMILIES.include?(fam)
      # A fixed container slot: an array of one scalar type ("text[]"), a scalar function's only
      # (jsonb_set's path; builtin-registration.md §7 step 6c item 4).
      next if kind == "function" && container_family?(fam, scalar_ids)

      fail!("operator #{id}: arg family #{fam.inspect} is not a family in scalars.toml") unless families.include?(fam)
    end

    # (4) result is a scalar id, a reserved id, a concrete array result `<scalar>[]`
    # (array_positions → "i32[]"; the resolver reads it as Array(scalar) — array-functions.md §8),
    # or a concrete RANGE id (the range constructors → "i32range" etc.; the resolver reads it via the
    # RANGES table as Range(element) — range-functions.md §2).
    result = op["result"]
    array_result = result.is_a?(String) && result.end_with?("[]") && scalar_ids.include?(result[0..-3])
    unless scalar_ids.include?(result) || RESERVED_RESULTS.include?(result) || array_result || range_ids.include?(result)
      fail!("operator #{id}: result #{result.inspect} is neither a scalar id, a reserved id (#{RESERVED_RESULTS.to_a.join('|')}), a concrete array `<scalar>[]`, nor a range id")
    end

    # (5) arg_resolution: an operator row runs at each of its type pairs as written (§8 item 14)
    res = op["arg_resolution"]
    fail!("operator #{id}: arg_resolution #{res.inspect} must be none (one registration per type pair)") unless OPERATOR_RESOLUTIONS.include?(res)

    # (6) null behavior
    fail!("operator #{id}: null #{op['null'].inspect} not in (#{NULL_BEHAVIORS.to_a.join('|')})") unless NULL_BEHAVIORS.include?(op["null"])

    # (10) precedence is an integer if present
    if op.key?("precedence")
      fail!("operator #{id}: precedence #{op['precedence'].inspect} must be an integer") unless op["precedence"].is_a?(Integer)
    end

    # (7) declared errors exist in the registry
    (op["errors"] || []).each do |code|
      fail!("operator #{id}: error code #{code.inspect} is not in registry.toml") unless error_codes.include?(code)
    end

    # (13) optional named/default arguments (scalar functions — functions.md §11).
    if op.key?("arg_names")
      names = op["arg_names"]
      fail!("operator #{id}: arg_names must be an array") unless names.is_a?(Array)
      fail!("operator #{id}: arg_names length #{names.length} != arity #{op['arity']}") unless names.length == op["arity"]
      names.each do |nm|
        fail!("operator #{id}: arg_names entry #{nm.inspect} must be a non-empty string") unless nm.is_a?(String) && !nm.empty?
      end
      fail!("operator #{id}: duplicate parameter name in arg_names #{names.inspect}") unless names.uniq.length == names.length
      # cross-overload consistency: a parameter name maps to one position for this function.
      names.each_with_index do |pn, i|
        key = [op["name"], pn]
        if param_pos.key?(key) && param_pos[key] != i
          fail!("operator #{id}: parameter #{pn.inspect} maps to position #{param_pos[key]} and #{i} across overloads of #{op['name']}")
        end
        param_pos[key] = i
      end
    end
    if op.key?("arg_defaults")
      defs = op["arg_defaults"]
      fail!("operator #{id}: arg_defaults must be an array") unless defs.is_a?(Array)
      fail!("operator #{id}: arg_defaults length #{defs.length} > arity #{op['arity']}") if defs.length > op["arity"]
      defs.each do |d|
        fail!("operator #{id}: arg_defaults entry #{d.inspect} must be an integer, true / false or a quoted-string literal") unless d.is_a?(String) && d.match?(DEFAULT_LITERAL)
      end
    end

    # (14) explicit volatility class (index-dependencies.md).
    fail!("operator #{id}: volatility #{op['volatility'].inspect} not in (#{VOLATILITIES.to_a.join('|')})") unless VOLATILITIES.include?(op["volatility"])

    # (15) optional VARIADIC flag (array-functions.md §12); absent ⇒ false. A boolean; true is
    # valid only on a scalar function (kind = "function") with a non-empty arg_families (the last
    # entry is the variadic element family) and no arg_defaults (defaults + variadic are not
    # modeled — PG allows a default on the variadic param, but jed has no such built-in).
    if op.key?("variadic")
      v = op["variadic"]
      fail!("operator #{id}: variadic #{v.inspect} must be a boolean") unless [true, false].include?(v)
      if v
        fail!("operator #{id}: variadic is valid only on a scalar function (kind = \"function\")") unless kind == "function"
        fail!("operator #{id}: variadic function needs a non-empty arg_families") if args.empty?
        fail!("operator #{id}: variadic + arg_defaults is not supported") if op.key?("arg_defaults")
      end
    end

    # (16) optional per-operator cost weight (functions.md §8); absent ⇒ the uniform operator_eval.
    # A positive integer; NAME-LEVEL, so overloads sharing a name must agree (checked after the loop)
    # — the evaluator looks the base up by name.
    if op.key?("cost")
      c = op["cost"]
      fail!("operator #{id}: cost #{c.inspect} must be a positive integer") unless c.is_a?(Integer) && c.positive?
      costs_by_name[op["name"]] << c
    end

    # (17) optional trap classification (functions.md §15); absent ⇒ traps. NAME-level (checked
    # after the loop) — the planner's safe-conjunct gate looks it up by the call's name.
    if op.key?("traps")
      tr = op["traps"]
      fail!("operator #{id}: traps #{tr.inspect} must be a boolean") unless [true, false].include?(tr)
      fail!("operator #{id}: traps is valid only on a scalar function (kind = \"function\")") unless kind == "function"
    end
    traps = op.fetch("traps", true)
    if traps
      fail!("operator #{id}: preserves_equality is meaningful only with traps = false") if op.key?("preserves_equality")
    else
      fail!("operator #{id}: traps = false requires errors = []") unless (op["errors"] || []).empty?
      fail!("operator #{id}: traps = false requires volatility = \"immutable\"") unless op["volatility"] == "immutable"
      pe = op["preserves_equality"]
      fail!("operator #{id}: traps = false requires a boolean preserves_equality") unless [true, false].include?(pe)
    end
    traps_by_name[op["name"]] << [traps, op["preserves_equality"]] if kind == "function"

    # (9) collect for uniqueness — keyed by operand-family signature, so an operator
    # overloaded across families (one row per arg_families) is allowed; a true
    # duplicate (same name AND same operand families) is still rejected.
    # A row narrowed to exact argument types (arg_types) is its own signature, as PostgreSQL's
    # mod(int2, int2) and mod(int4, int4) are two.
    name_sigs << [kind == "function", op["name"], op["arg_types"] || args]
    check_cores(op, "operator #{id}")
    symbol_sigs << [op["symbol"], kind, op["arity"], args] if op.key?("symbol")
  end

  # (16) same-named operators must agree on their cost base (it is looked up by name).
  costs_by_name.each do |name, cs|
    next if cs.uniq.length <= 1
    fail!("operator #{name.inspect}: overloads disagree on cost (#{cs.uniq.sort.join(', ')}); the base is name-level")
  end

  # (17) same-named functions must agree on their trap classification (it is looked up by name).
  traps_by_name.each do |name, cls|
    next if cls.uniq.length <= 1
    fail!("function #{name.inspect}: overloads disagree on traps/preserves_equality (#{cls.uniq.inspect}); the classification is name-level")
  end

  check_operator_facts(operators)

  # (9) uniqueness of overload signatures
  dup_names = name_sigs.tally.select { |_, n| n > 1 }.keys
  unless dup_names.empty?
    fail!("duplicate operator (name, arg_families): #{dup_names.map { |_, n, a| "#{n}#{a.inspect}" }.join(', ')}")
  end
  dup_syms = symbol_sigs.tally.select { |_, n| n > 1 }.keys
  unless dup_syms.empty?
    fail!("duplicate (symbol, kind, arity, arg_families): #{dup_syms.map { |s, k, ar, a| "#{s} #{k}/arity-#{ar} #{a.inspect}" }.join(', ')}")
  end

  # (11) aggregates (kind = "aggregate") — a separate array + field set. Aggregates are
  # not operators, so they skip the symbol/precedence/arg_resolution/arity checks above.
  aggregates = catalog["aggregate"] || []
  agg_sigs = [] # [name, arg_families] — unique per overload, like operators
  aggregates.each do |ag|
    id = ag["name"] || "(unnamed)"

    AGG_REQUIRED_FIELDS.each do |f|
      fail!("aggregate #{id}: missing field `#{f}`") unless ag.key?(f)
    end
    fail!("aggregate #{id}: kind must be \"aggregate\"") unless ag["kind"] == "aggregate"
    fail!("aggregate #{id}: surface must be a non-empty string") unless ag["surface"].is_a?(String) && !ag["surface"].empty?

    arg = ag["arg"]
    fail!("aggregate #{id}: arg #{arg.inspect} not in (#{AGG_ARGS.to_a.join('|')})") unless AGG_ARGS.include?(arg)
    fams = ag["arg_families"]
    if arg == "expr"
      fail!("aggregate #{id}: arg=expr needs a non-empty arg_families") unless fams.is_a?(Array) && !fams.empty?
      fams.each do |fam|
        next if AGG_PSEUDO_FAMILIES.include?(fam)
        fail!("aggregate #{id}: arg family #{fam.inspect} is not a family in scalars.toml") unless families.include?(fam)
      end
    elsif fams && !fams.empty?
      fail!("aggregate #{id}: arg=star takes no arg_families")
    end

    result = ag["result"]
    unless scalar_ids.include?(result) || RESERVED_AGG_RESULTS.include?(result)
      fail!("aggregate #{id}: result #{result.inspect} is neither a scalar id nor a reserved aggregate result (#{RESERVED_AGG_RESULTS.to_a.join('|')})")
    end

    fail!("aggregate #{id}: null #{ag['null'].inspect} must be \"aggregate\"") unless AGG_NULL_BEHAVIORS.include?(ag["null"])

    (ag["errors"] || []).each do |code|
      fail!("aggregate #{id}: error code #{code.inspect} is not in registry.toml") unless error_codes.include?(code)
    end

    agg_sigs << [ag["name"], (fams || [])]
  end
  dup_aggs = agg_sigs.tally.select { |_, n| n > 1 }.keys
  unless dup_aggs.empty?
    fail!("duplicate aggregate (name, arg_families): #{dup_aggs.map { |n, a| "#{n}#{a.inspect}" }.join(', ')}")
  end

  # (12) set-returning functions (kind = "set_returning") — a separate array + field set.
  # SRFs are neither operators nor aggregates, so they skip the operator/aggregate checks above.
  set_returning = catalog["set_returning"] || []
  srf_sigs = [] # [name, arity] — unique per overload (the 2-arg and 3-arg forms share a name)
  srf_columns = {} # name -> [column, column_source] — must agree across a name's overloads
  set_returning.each do |sf|
    id = sf["name"] || "(unnamed)"

    SRF_REQUIRED_FIELDS.each do |f|
      fail!("set_returning #{id}: missing field `#{f}`") unless sf.key?(f)
    end
    fail!("set_returning #{id}: kind must be \"set_returning\"") unless sf["kind"] == "set_returning"
    fail!("set_returning #{id}: surface must be a non-empty string") unless sf["surface"].is_a?(String) && !sf["surface"].empty?
    fail!("set_returning #{id}: column must be a non-empty string") unless sf["column"].is_a?(String) && !sf["column"].empty?
    unless SRF_COLUMN_SOURCES.include?(sf["column_source"])
      fail!("set_returning #{id}: column_source #{sf['column_source'].inspect} not in (#{SRF_COLUMN_SOURCES.to_a.join('|')})")
    end
    if sf["column_source"] == "function" && sf["column"] != sf["surface"]
      fail!("set_returning #{id}: a column_source = \"function\" column must equal the surface")
    end
    first = srf_columns[sf["name"]] ||= [sf["column"], sf["column_source"]]
    unless first == [sf["column"], sf["column_source"]]
      fail!("set_returning #{id}: overloads disagree on column/column_source")
    end

    args = sf["arg_families"]
    fail!("set_returning #{id}: arg_families must be an array") unless args.is_a?(Array)
    fail!("set_returning #{id}: arity #{sf['arity']} != arg_families length #{args.length}") unless sf["arity"] == args.length
    args.each do |fam|
      next if fam == "any"
      # A polymorphic pseudo-family (anyarray/anyelement) is interpreted by the hand-written
      # resolver, not a real family in scalars.toml (unnest, array-functions.md §2).
      next if POLYMORPHIC_FAMILIES.include?(fam)
      fail!("set_returning #{id}: arg family #{fam.inspect} is not a family in scalars.toml") unless families.include?(fam)
    end

    res = sf["arg_resolution"]
    fail!("set_returning #{id}: arg_resolution #{res.inspect} not in (#{RESOLUTIONS.to_a.join('|')})") unless RESOLUTIONS.include?(res)
    # "promote" widens an SRF's OWN args among themselves (never compares two families), so —
    # unlike a binary operator — it requires each family to have a promotion rule, not a
    # comparable pair. This is the one deliberate divergence from the operator promote check.
    if res == "promote"
      args.uniq.each do |fam|
        fail!("set_returning #{id}: no promotion rule for family #{fam.inspect} in compare.toml") unless promotion_families.include?(fam)
      end
    end

    result = sf["result"]
    # A concrete array result `<scalar>[]` (regexp_matches → "text[]") is a row set of one array
    # column, read exactly as the operator array result (4).
    srf_array_result = result.is_a?(String) && result.end_with?("[]") && scalar_ids.include?(result[0..-3])
    unless scalar_ids.include?(result) || RESERVED_SRF_RESULTS.include?(result) || srf_array_result
      fail!("set_returning #{id}: result #{result.inspect} is neither a scalar id, a concrete array `<scalar>[]`, nor a reserved set result (#{RESERVED_SRF_RESULTS.to_a.join('|')})")
    end

    fail!("set_returning #{id}: null #{sf['null'].inspect} must be \"empty_on_null\"") unless SRF_NULL_BEHAVIORS.include?(sf["null"])

    (sf["errors"] || []).each do |code|
      fail!("set_returning #{id}: error code #{code.inspect} is not in registry.toml") unless error_codes.include?(code)
    end

    check_cores(sf, "set_returning #{id}")
    if sf.key?("arg_names")
      an = sf["arg_names"]
      ok = an.is_a?(Array) && an.length == sf["arity"] && an.all? { |n| n.is_a?(String) && n.match?(/\A[a-z_][a-z0-9_]*\z/) } && an.uniq == an
      fail!("set_returning #{id}: arg_names must be one unique lowercase name per argument") unless ok
    end
    if sf.key?("arg_defaults")
      ad = sf["arg_defaults"]
      ok = ad.is_a?(Array) && !ad.empty? && ad.length <= sf["arity"] && ad.all? { |d| d.is_a?(String) && !d.empty? }
      fail!("set_returning #{id}: arg_defaults must be 1..arity non-empty SQL literal texts") unless ok
    end
    if sf.key?("volatility") && !VOLATILITIES.include?(sf["volatility"])
      fail!("set_returning #{id}: volatility must be immutable|stable|volatile")
    end
    extra = sf.keys - SRF_REQUIRED_FIELDS - SRF_OPTIONAL_FIELDS
    fail!("set_returning #{id}: unknown field(s) #{extra.join(', ')}") unless extra.empty?

    srf_sigs << [sf["name"], sf["arity"], args]
  end
  dup_srfs = srf_sigs.tally.select { |_, n| n > 1 }.keys
  unless dup_srfs.empty?
    fail!("duplicate set_returning (name, arity, arg_families): #{dup_srfs.map { |n, a, f| "#{n}/arity-#{a}(#{f.join(',')})" }.join(', ')}")
  end

  # (13) window functions (kind = "window") — a separate array + field set. Window functions are
  # neither operators, aggregates, nor SRFs, so they skip every check above. The catalog aggregates
  # double as window functions (with OVER) and are NOT re-listed here; this array is window-only.
  windows = catalog["window"] || []
  win_names = []
  windows.each do |w|
    id = w["name"] || "(unnamed)"

    WIN_REQUIRED_FIELDS.each do |f|
      fail!("window #{id}: missing field `#{f}`") unless w.key?(f)
    end
    fail!("window #{id}: kind must be \"window\"") unless w["kind"] == "window"
    fail!("window #{id}: surface must be a non-empty string") unless w["surface"].is_a?(String) && !w["surface"].empty?

    args = w["args"]
    fail!("window #{id}: args #{args.inspect} not in (#{WIN_ARGS.to_a.join('|')})") unless WIN_ARGS.include?(args)
    # args = "none" takes no arg_families; the others may constrain their argument(s).
    fams = w["arg_families"] || []
    fail!("window #{id}: arg_families must be an array") unless fams.is_a?(Array)
    fail!("window #{id}: args=none takes no arg_families") if args == "none" && !fams.empty?
    fams.each do |fam|
      next if fam == "any"
      fail!("window #{id}: arg family #{fam.inspect} is not a family in scalars.toml") unless families.include?(fam)
    end

    result = w["result"]
    unless scalar_ids.include?(result) || RESERVED_WIN_RESULTS.include?(result)
      fail!("window #{id}: result #{result.inspect} is neither a scalar id nor a reserved window result (#{RESERVED_WIN_RESULTS.to_a.join('|')})")
    end

    fail!("window #{id}: frame_sensitive must be a boolean") unless [true, false].include?(w["frame_sensitive"])
    fail!("window #{id}: requires_order must be a boolean") unless [true, false].include?(w["requires_order"])
    fail!("window #{id}: null #{w['null'].inspect} not in (#{WIN_NULL_BEHAVIORS.to_a.join('|')})") unless WIN_NULL_BEHAVIORS.include?(w["null"])

    (w["errors"] || []).each do |code|
      fail!("window #{id}: error code #{code.inspect} is not in registry.toml") unless error_codes.include?(code)
    end

    win_names << w["name"]
  end
  dup_wins = win_names.tally.select { |_, n| n > 1 }.keys
  fail!("duplicate window name: #{dup_wins.join(', ')}") unless dup_wins.empty?

  # (18) the argument-coercion cost table
  casts = TomlRB.load_file(File.join(SPEC_DIR, "types", "casts.toml"))
  coercions = check_arg_coercion(compare, scalars, casts)

  # (22) the engine-kernel catalog and its cross-check against the built-in rows
  kernels = check_kernels(operators, windows, aggregates, scalars, error_codes, set_returning)

  # (26) the type codecs
  codecs = check_codecs(scalars, kernels)

  # (27) the resolver hooks and (28) every operator row, scalar function row no hook types, aggregate
  # row and window row has its kernels — each in every core's view (`cores`, a Go-first step's rows,
  # kernels and hooks, builtin-registration.md §7 step 6c item 4)
  hooks = nil
  row_kernels = nil
  CORES.each do |core|
    in_core = ->(e) { Array(e.fetch("cores", CORES)).include?(core) }
    core_ops = operators.select(&in_core)
    # An entry naming a function row the core does not have yet is not the core's (gen_kernels.rb).
    fn_names = core_ops.select { |o| o["kind"] == "function" }.map { |o| o["name"] }.to_set
    core_kernels = kernels.select(&in_core).map do |k|
      k.merge("builtin" => k["builtin"].reject do |b|
        (b["kind"] == "function" && !fn_names.include?(b["name"])) || !Array(b.fetch("cores", CORES)).include?(core)
      end)
    end
    core_srfs = set_returning.select(&in_core)
    core_hooks = check_resolver_hooks(catalog, core_ops, core_srfs, core_kernels, codecs, core)
    covered = check_row_kernels(core_ops, windows, aggregates, scalars["type"] || [], core_kernels, core_hooks, ranges["range"] || [], core_srfs)
    hooks ||= core_hooks
    row_kernels ||= covered
  end

  # (23)–(25) the role types and D9's one algorithm against the tables it derives from
  check_roles(compare, scalars)
  # (29) the family binding: role groups only, every other family its one type
  check_family_binding(scalars, operators + aggregates + windows + set_returning, kernels)
  pairs = check_derived_comparison(compare, scalars, casts)
  sets = check_unknown_rule(operators, scalars, coercions)

  puts "OK: #{operators.length} operators, #{aggregates.length} aggregates, #{set_returning.length} set-returning, #{windows.length} window, #{coercions.length} argument coercions, #{kernels.length} engine kernels, #{codecs.length} type codecs, #{hooks.length} resolver hooks, #{row_kernels} catalog rows implemented by kernels, #{pairs} type pairs and #{sets} unknown-argument candidate sets cross-checked — catalog coherent"
end

# The literal sources of the [[arg_coercion]] table and the family each belongs to (its default
# type's family: an integer constant defaults to i64, a decimal constant to decimal).
LITERAL_SOURCES = { "integer_literal" => "integer", "decimal_literal" => "decimal" }.freeze

# (19)–(21) the operator facts the planner and estimator read: commutator, negator, selectivity.
SELECTIVITY_CLASSES = %w[match matching opaque].to_set

def check_operator_facts(operators)
  by_symbol = Hash.new { |h, k| h[k] = [] }
  operators.each { |op| by_symbol[op["symbol"]] << op if op.key?("symbol") }
  agree = Hash.new { |h, k| h[k] = [] } # [field, symbol or name] => values
  operators.each do |op|
    id = "#{op['name']}#{op['arg_families'].inspect}"
    %w[commutator negator].each do |field|
      next unless op.key?(field)
      target = op[field]
      fail!("operator #{id}: #{field} #{target.inspect} must be a symbol") unless target.is_a?(String) && !target.empty?
      fail!("operator #{id}: #{field} is valid only on a binary operator with a symbol") unless op.key?("symbol") && op["arity"] == 2
      want = field == "commutator" ? op["arg_families"].reverse : op["arg_families"]
      row = by_symbol[target].find { |o| o["arity"] == 2 && o["arg_families"] == want }
      fail!("operator #{id}: #{field} #{target} has no row with arg_families #{want.inspect}") unless row
      if field == "negator"
        fail!("operator #{id}: an operator cannot be its own negator") if target == op["symbol"]
        fail!("operator #{id}: only boolean operators can have negators") unless op["result"] == "boolean" && row["result"] == "boolean"
      end
      agree[[field, op["symbol"]]] << target
    end
    next unless op.key?("selectivity")
    sel = op["selectivity"]
    fail!("operator #{id}: selectivity #{sel.inspect} must be one of #{SELECTIVITY_CLASSES.to_a.join(', ')}") unless SELECTIVITY_CLASSES.include?(sel)
    fail!("operator #{id}: selectivity is valid only on a boolean operator") unless op["result"] == "boolean" && op["kind"] != "function"
    agree[["selectivity", op["name"]]] << sel
  end
  # Absent counts as a value of its own, so a symbol's overloads all carry the fact or none does.
  agree.each_key do |field, key|
    rows = field == "selectivity" ? operators.select { |o| o["name"] == key } : by_symbol[key].select { |o| o["arity"] == 2 }
    vals = rows.map { |o| o[field] }.uniq
    fail!("operator #{key}: overloads disagree on #{field} (#{vals.inspect}); it is #{field == 'selectivity' ? 'name' : 'symbol'}-level") if vals.length > 1
  end
end

def check_arg_coercion(compare, scalars, casts)
  family_of = (scalars["type"] || []).to_h { |t| [t["id"], t["family"]] }
  role = (scalars["type"] || []).to_h { |t| [t["id"], t["role"]] }
  # The value rows: every implicit cast declares its coercion cost, and no other cast does.
  (casts["cast"] || []).each do |c|
    id = "casts.toml cast #{c['from']} -> #{c['to']}"
    if c["mode"] == "implicit"
      fail!("#{id}: an implicit cast needs a positive integer coercion_cost") unless c["coercion_cost"].is_a?(Integer) && c["coercion_cost"].positive?
    elsif c.key?("coercion_cost")
      fail!("#{id}: coercion_cost is valid only on an implicit cast")
    end
  end
  literal = ArgCoercions.literal_rows(compare)
  fail!("compare.toml: no [[arg_coercion]] rows") if literal.empty?
  literal.each do |r|
    id = "arg_coercion #{r['from']} -> #{r['to']}"
    fail!("#{id}: needs exactly from/to/cost") unless r.keys.sort == %w[cost from to]
    fail!("#{id}: from must be a literal source (#{LITERAL_SOURCES.keys.join(', ')}); a value row is an implicit cast in casts.toml") unless LITERAL_SOURCES.key?(r["from"])
    fail!("#{id}: to is not a scalar id") unless family_of.key?(r["to"])
    fail!("#{id}: a literal adapts only to a role type (builtin-registration.md D6)") unless role[r["to"]]
  end
  rows = ArgCoercions.value_rows(casts) + literal
  seen = Set.new
  rows.each do |r|
    id = "arg_coercion #{r['from']} -> #{r['to']}"
    fail!("#{id}: cost must be a positive integer") unless r["cost"].is_a?(Integer) && r["cost"].positive?
    fail!("#{id}: duplicate") unless seen.add?([r["from"], r["to"]])
    fail!("#{id}: a row into its own type") if r["from"] == r["to"]
  end
  source_family = ->(r) { LITERAL_SOURCES[r["from"]] || family_of[r["from"]] }
  staying, leaving = rows.partition { |r| source_family.(r) == family_of[r["to"]] }
  into_float, other = rows.partition { |r| family_of[r["to"]] == "float" && source_family.(r) != "float" }
  if !staying.empty? && !leaving.empty? && staying.map { |r| r["cost"] }.max >= leaving.map { |r| r["cost"] }.min
    fail!("arg_coercion: a row staying in its family must cost less than every row leaving it")
  end
  if !into_float.empty? && !other.empty? && into_float.map { |r| r["cost"] }.min <= other.map { |r| r["cost"] }.max
    fail!("arg_coercion: a row entering the float family must cost more than every other row")
  end
  rows
end

# (23) the role types (builtin-registration.md D6): `role` is a boolean on every type; the types the
# engine's own rules name are roles — boolean (conditions), text (a string literal), and each default
# type of a literal source (i64, decimal); the literal rows' targets are checked by (18).
def check_roles(_compare, scalars)
  types = scalars["type"] || []
  types.each do |t|
    fail!("scalars.toml #{t['id']}: role must be a boolean") unless [true, false].include?(t["role"])
  end
  role = types.to_h { |t| [t["id"], t["role"]] }
  (%w[boolean text] + ArgCoercions::LITERAL_SOURCES.values).each do |id|
    fail!("scalars.toml #{id}: the engine's own rules name it, so it must be a role type (D6)") unless role[id]
  end
end

# (29) the family binding (builtin-registration.md §7 step 6c item 6b): a family holding a non-role
# type is that type alone, named for it, so a slot naming it is the type's exact slot; a family of
# several members holds role types only. Every slot the catalog and the kernels' `families` name is
# a family, a polymorphic or the numeric pseudo-family, or a container.
def check_family_binding(scalars, rows, kernels)
  types = scalars["type"] || []
  ids = types.map { |t| t["id"] }
  types.group_by { |t| t["family"] }.each do |fam, members|
    nonrole = members.reject { |t| t["role"] }
    next if nonrole.empty?
    next if members.length == 1 && members[0]["id"] == fam

    fail!("scalars.toml family #{fam}: a family with a non-role member (#{nonrole.map { |t| t['id'] }.join(', ')}) " \
          "must be that one type, named for it (builtin-registration.md §7 step 6c item 6b)")
  end
  families = types.map { |t| t["family"] }.to_set
  check = lambda do |where, fam|
    return if POLYMORPHIC.include?(fam) || fam == "numeric" || container_family?(fam, ids) || families.include?(fam)

    fail!("#{where}: slot #{fam.inspect} names no scalars.toml family")
  end
  rows.each { |r| Array(r["arg_families"]).each { |f| check.("#{r['kind'] || 'row'} #{r['name']}", f) } }
  kernels.each do |k|
    Array(k["builtin"]).each { |b| Array(b["families"]).each { |f| check.("kernel #{k['name']}", f) } }
  end
end

# The category and preferred flag of a scalar type (scalars.toml).
def type_pair(t) = [t["category"], t["preferred"]]

# (24) compare.toml's [[promotion]] and [[comparable]] rows are DERIVED (builtin-registration.md D8,
# D9): for every ordered pair of built-in types, the comparison type the tables give must equal the
# one D9's operator rule gives over casts.toml's implicit casts (the cheaper conversion's target, a
# cost tie going to the preferred type), and PostgreSQL's select_common_type over the same data must
# agree on which pairs unify. Returns the number of pairs checked.
def check_derived_comparison(compare, scalars, casts)
  types = (scalars["type"] || [])
  by_id = types.to_h { |t| [t["id"], t] }
  by_family = types.group_by { |t| t["family"] }
  comparable = ->(t) { t["equality"] != "none" }
  cost = (casts["cast"] || []).select { |c| c["mode"] == "implicit" }.to_h { |c| [[c["from"], c["to"]], c["coercion_cost"]] }
  implicit = ->(a, b) { cost.key?([a, b]) }

  # [[promotion]]: one row per comparable family; max-rank for a tower, else none.
  derived_promotion = {}
  by_family.each do |fam, members|
    next unless members.all?(&comparable)

    if members.length == 1
      derived_promotion[fam] = "none"
      next
    end
    fail!("family #{fam}: several members need a rank to form a tower") unless members.all? { |t| t["rank"].is_a?(Integer) }
    tower = members.sort_by { |t| t["rank"] }.combination(2).all? do |lo, hi|
      implicit.(lo["id"], hi["id"]) && !implicit.(hi["id"], lo["id"])
    end
    fail!("family #{fam}: its members are not a tower of one-way implicit casts") unless tower
    derived_promotion[fam] = "max-rank"
  end
  rows_promotion = (compare["promotion"] || []).to_h { |p| [p["family"], p["strategy"]] }
  unless rows_promotion == derived_promotion
    fail!("compare.toml [[promotion]] differs from the derivation: rows #{rows_promotion.sort.inspect}, derived #{derived_promotion.sort.inspect}")
  end

  via = (compare["comparable"] || []).to_h { |c| [[c["left_family"], c["right_family"]], c["via"]] }
  # The comparison type the rows give for types a and b, or nil when they do not compare.
  from_rows = lambda do |a, b|
    v = via[[a["family"], b["family"]]]
    case v
    when nil then nil
    when "none" then a["id"] == b["id"] ? a["id"] : (fail!("compare.toml: via none over two types #{a['id']}, #{b['id']}"))
    when "promote" then [a, b].max_by { |t| t["rank"] }["id"]
    when /\Apromote-to-(.+)\z/ then [a, b].find { |t| t["family"] == Regexp.last_match(1) }&.fetch("id")
    else fail!("compare.toml: unknown via #{v.inspect}")
    end
  end
  # The comparison type D9's operator rule gives: = (T, T) for each operand type T the other reaches
  # by an implicit cast, the cheapest wins, a tie goes to the preferred type; nil when none.
  derived = lambda do |a, b|
    return nil unless comparable.(a) && comparable.(b)
    return a["id"] if a["id"] == b["id"]

    opts = []
    opts << [cost[[a["id"], b["id"]]], b] if implicit.(a["id"], b["id"])
    opts << [cost[[b["id"], a["id"]]], a] if implicit.(b["id"], a["id"])
    return nil if opts.empty?

    min = opts.map(&:first).min
    best = opts.select { |c, _| c == min }.map(&:last)
    best = best.select { |t| t["preferred"] } if best.length > 1 && best.any? { |t| t["preferred"] }
    fail!("comparison #{a['id']} × #{b['id']}: the implicit casts tie and neither type is preferred") if best.length > 1
    best.first["id"]
  end
  # PostgreSQL's select_common_type over the pair (a first): nil when it fails.
  common = lambda do |a, b|
    return a["id"] if a["id"] == b["id"]
    return nil unless a["category"] == b["category"]

    cand = !a["preferred"] && implicit.(a["id"], b["id"]) && !implicit.(b["id"], a["id"]) ? b : a
    other = cand.equal?(a) ? b : a
    implicit.(other["id"], cand["id"]) ? cand["id"] : nil
  end
  n = 0
  types.each do |a|
    types.each do |b|
      n += 1
      want = from_rows.(a, b)
      got = derived.(a, b)
      fail!("comparison #{a['id']} × #{b['id']}: compare.toml gives #{want.inspect}, the derivation #{got.inspect}") unless want == got
      cm = common.(a, b)
      next if a["id"] == b["id"] && !comparable.(a)

      fail!("common type #{a['id']}, #{b['id']}: select_common_type gives #{cm.inspect} where the pair #{got ? 'compares' : 'does not'}") unless cm.nil? == got.nil?
      one_way = implicit.(a["id"], b["id"]) != implicit.(b["id"], a["id"])
      fail!("common type #{a['id']}, #{b['id']}: select_common_type gives #{cm}, comparison #{got}") if one_way && cm != got
    end
  end
  n
end

# The (category, preferred) pair of a catalog slot family (resolve_func.go familyCategory): a
# polymorphic family is PostgreSQL's pseudo-type category P; "numeric" is f64's; a scalar family is
# its default member's (the highest-rank one, i64 and f64; a one-type family its type).
def family_pair(fam, by_family, by_id)
  return ["P", false] if fam.start_with?("any")
  return type_pair(by_id.fetch("f64")) if fam == "numeric"

  members = by_family.fetch(fam)
  type_pair(members.max_by { |t| t["rank"] || 0 })
end

# The unknown-argument rule as it stood before D9 (functions.md §9.1 step 3, the family rule): text
# if any candidate takes text at an unknown position, else the family every candidate agrees on.
def old_family_rule(cands, unknown)
  picked = {}
  unknown.each do |i|
    fams = cands.map { |c| c[i] }
    if fams.include?("text")
      picked[i] = "text"
    elsif fams.uniq.length == 1
      picked[i] = fams.first
    else
      return nil
    end
  end
  kept = cands.each_index.select { |k| picked.all? { |i, f| cands[k][i] == f } }
  kept.length == 1 ? kept.first : nil
end

# D9's rule (PostgreSQL's func_select_candidate unknown-position step, host-types.md §6.2): at each
# unknown position the category is S if any candidate offers it, else the one category all share;
# drop the other categories, then the non-preferred when some slot is preferred.
def category_rule(pairs, unknown)
  chosen = {}
  unknown.each do |i|
    cats = pairs.map { |c| c[i][0] }
    cat = cats.include?("S") ? "S" : (cats.uniq.length == 1 ? cats.first : nil)
    return nil unless cat

    chosen[i] = [cat, pairs.any? { |c| c[i][0] == cat && c[i][1] }]
  end
  kept = pairs.each_index.select do |k|
    chosen.all? { |i, (cat, pref)| pairs[k][i][0] == cat && (!pref || pairs[k][i][1]) }
  end
  kept.length == 1 ? kept.first : nil
end

# (25) D9's unknown-argument rule against the family rule it replaces, over every candidate set the
# built-in resolution can meet: for each scalar function name and arity with several rows, each
# non-empty set of unknown positions and each assignment of typed sources (every scalar type and the
# literal sources) to the others, the rows the coercion pass keeps at the minimum score. A set on
# which the two rules disagree fails unless listed in UNKNOWN_RULE_EXCEPTIONS (none: no overload set
# has a bpchar slot without a text one at an unknown position, the one shape where they can differ,
# builtin-registration.md D9). Returns the number of distinct candidate sets checked.
UNKNOWN_RULE_EXCEPTIONS = [].freeze

def check_unknown_rule(operators, scalars, coercions)
  types = scalars["type"] || []
  by_id = types.to_h { |t| [t["id"], t] }
  by_family = types.group_by { |t| t["family"] }
  family_of = types.to_h { |t| [t["id"], t["family"]] }
  sources = types.map { |t| t["id"] } + ArgCoercions::LITERAL_SOURCES.keys
  slot_cost = lambda do |slot, src|
    own = ArgCoercions::LITERAL_SOURCES.fetch(src, src)
    return 0 if slot == "any" || family_of[own] == slot || (slot == "numeric" && %w[integer decimal float].include?(family_of[own]))
    return nil if slot.start_with?("any")

    best = coercions.select { |r| (r["from"] == own || r["from"] == src) && (family_of[r["to"]] == slot) }.map { |r| r["cost"] }.min
    best
  end
  seen = Set.new
  groups = operators.select { |o| o["kind"] == "function" }.group_by { |o| [o["name"], o["arg_families"].length] }
  groups.each do |(name, arity), rows|
    next if rows.length < 2 || arity.zero?

    (1..arity).each do |k|
      (0...arity).to_a.combination(k).each do |unknown|
        typed = (0...arity).to_a - unknown
        choices = typed.map { |_| sources }
        assignments = typed.empty? ? [[]] : choices.first.product(*choices.drop(1))
        assignments.each do |assign|
          scored = rows.filter_map do |r|
            total = 0
            ok = typed.each_with_index.all? do |pos, j|
              c = slot_cost.(r["arg_families"][pos], assign[j])
              total += c if c
              !c.nil?
            end
            ok ? [total, r] : nil
          end
          next if scored.length < 2

          min = scored.map(&:first).min
          cands = scored.select { |s, _| s == min }.map(&:last)
          next if cands.length < 2

          fams = cands.map { |r| r["arg_families"] }
          next unless seen.add?([name, fams, unknown])

          old = old_family_rule(fams, unknown)
          new = category_rule(fams.map { |f| f.map { |s| family_pair(s, by_family, by_id) } }, unknown)
          next if old == new
          next if UNKNOWN_RULE_EXCEPTIONS.include?([name, fams, unknown])

          fail!("unknown-argument rule: #{name}#{fams.inspect} with unknown positions #{unknown.inspect}: the family rule picks #{old.inspect}, D9's category rule #{new.inspect}")
        end
      end
    end
  end
  seen.length
end

# (27) the resolver hooks (kernels.toml [[resolver_hook]], builtin-registration.md §3.1 item 7, §7
# step 6b).
HOOK_FIELDS = %w[name call functions retires].freeze
HOOK_OPTIONAL = %w[range_constructors cores].freeze
HOOK_CALLS = %w[scalar from].to_set
# hand_resolved_functions names with no hook: the grammar forms (§3.1 item 6), the names reserved
# for a set-returning function no core resolves yet (functions.md §10), and the aggregates and
# window functions, which keep the aggregate and window resolvers.
HOOKLESS_GRAMMAR = %w[grouping merge_action].to_set
HOOKLESS_RESERVED = %w[generate_subscripts string_to_table].to_set
HOOKLESS_AGGREGATES = %w[cume_dist dense_rank mode percent_rank percentile_cont percentile_disc rank].to_set

def check_resolver_hooks(catalog, operators, set_returning, kernels, codecs, core)
  hooks = TomlRB.load_file(File.join(FUNC_DIR, "kernels.toml"))["resolver_hook"] || []
  fail!("kernels.toml: no [[resolver_hook]] entries") if hooks.empty?
  hooks.each { |h| check_cores(h, "resolver hook #{h['name']}") }
  hooks = hooks.select { |h| Array(h.fetch("cores", CORES)).include?(core) }
  taken = (kernels.map { |k| k["name"] } + codecs.map { |c| c["name"] }).to_set
  names = hooks.map { |h| h["name"] }
  dup = names.tally.select { |_, n| n > 1 }.keys
  fail!("kernels.toml: duplicate resolver hook name #{dup.join(', ')}") unless dup.empty?
  hand = catalog["hand_resolved_functions"].to_set
  hand_sets = catalog["hand_resolved_set_returning"].to_set
  fn_rows = operators.select { |o| o["kind"] == "function" }
  fn_names = fn_rows.map { |o| o["name"] }.to_set
  srf_names = set_returning.map { |s| s["name"] }.to_set
  hooked = { "scalar" => {}, "from" => {} }
  hooks.each do |h|
    id = h["name"] || "(unnamed)"
    HOOK_FIELDS.each { |f| fail!("resolver hook #{id}: missing field `#{f}`") unless h.key?(f) }
    extra = h.keys - HOOK_FIELDS - HOOK_OPTIONAL
    fail!("resolver hook #{id}: unknown field(s) #{extra.join(', ')}") unless extra.empty?
    fail!("resolver hook #{id}: name must be resolve_<snake_case>") unless id.match?(/\Aresolve(_[a-z0-9]+)+\z/)
    fail!("resolver hook #{id}: name is a kernel's or codec's too") if taken.include?(id)
    fail!("resolver hook #{id}: call must be scalar | from") unless HOOK_CALLS.include?(h["call"])
    fns = h["functions"]
    fail!("resolver hook #{id}: functions must be a sorted, unique array") unless fns.is_a?(Array) && fns == fns.uniq.sort
    rc = h.fetch("range_constructors", false)
    fail!("resolver hook #{id}: range_constructors must be a boolean") unless [true, false].include?(rc)
    fail!("resolver hook #{id}: range_constructors only on a scalar hook") if rc && h["call"] != "scalar"
    fail!("resolver hook #{id}: no functions") if fns.empty? && !rc
    fail!("resolver hook #{id}: retires must be a non-empty string") unless h["retires"].is_a?(String) && !h["retires"].empty?
    fns.each do |n|
      known = if h["call"] == "scalar"
                fn_names.include?(n) || hand.include?(n)
              else
                srf_names.include?(n) || hand.include?(n)
              end
      fail!("resolver hook #{id}: #{n} is not a built-in function of its call position") unless known
      other = hooked[h["call"]][n]
      fail!("resolver hook #{id}: #{n} already has resolver hook #{other} (#{core})") if other
      hooked[h["call"]][n] = id
    end
  end
  # Every name the generic catalog path cannot resolve has a hook: a polymorphic or VARIADIC row a
  # scalar kernel names by its families registers as a signature (lower(anyrange), concat(VARIADIC
  # "any"), §7 step 6c item 4).
  registered = kernels.reject { |k| k["window"] || k["aggregate"] }.flat_map do |k|
    Array(k["builtin"]).filter_map { |b| [b["name"], b["families"]] if b["families"] }
  end.to_set
  fn_rows.each do |o|
    poly = o["arg_families"].any? { |f| POLYMORPHIC_FAMILIES.include?(f) }
    next unless o["variadic"] || poly
    next if hooked["scalar"][o["name"]]
    next if registered.include?([o["name"], o["arg_families"]])
    fail!("catalog.toml: function #{o['name']} (#{o['variadic'] ? 'VARIADIC' : 'a polymorphic slot'}) has no scalar resolver hook (#{core})")
  end
  # A set-returning name a FROM hook does not type resolves through its rows' set kernels (28).
  set_kernel_names = kernels.select { |k| k.fetch("set_returning", false) }.flat_map { |k| k["builtin"].map { |b| b["name"] } }.to_set
  srf_names.each do |n|
    next if hooked["from"][n] || set_kernel_names.include?(n)

    fail!("catalog.toml: set-returning function #{n} has no FROM resolver hook or set kernel (#{core})")
  end
  hand.each do |n|
    next if HOOKLESS_GRAMMAR.include?(n) || HOOKLESS_RESERVED.include?(n) || HOOKLESS_AGGREGATES.include?(n)
    next if hooked["scalar"][n] || hooked["from"][n]
    # A name whose hook has retired in this core resolves through its rows' registrations.
    next if fn_names.include?(n)
    next if srf_names.include?(n) && set_kernel_names.include?(n)

    fail!("catalog.toml: hand-resolved function #{n} has no resolver hook (#{core})")
  end
  (HOOKLESS_RESERVED - hand_sets).each { |n| fail!("verify.rb: #{n} is not a hand-resolved set-returning name") }
  hooks
end

# (26) the type codecs (kernels.toml [[codec]], builtin-registration.md §3.6 item 1).
CODEC_FIELDS = %w[name type typmod host].freeze
CODEC_TYPMODS = %w[none length decimal precision interval].to_set

def check_codecs(scalars, kernels)
  codecs = TomlRB.load_file(File.join(FUNC_DIR, "kernels.toml"))["codec"] || []
  classes = TomlRB.load_file(File.join(SPEC_DIR, "types", "layout_classes.toml"))["class"].to_h { |c| [c["id"], c] }
  scalar_by_id = (scalars["type"] || []).to_h { |t| [t["id"], t] }
  kernel_names = kernels.map { |k| k["name"] }.to_set
  names = codecs.map { |c| c["name"] }
  dup = names.tally.select { |_, n| n > 1 }.keys
  fail!("kernels.toml: duplicate codec name #{dup.join(', ')}") unless dup.empty?
  codecs.each do |c|
    id = c["name"] || "(unnamed)"
    CODEC_FIELDS.each { |f| fail!("codec #{id}: missing field `#{f}`") unless c.key?(f) }
    extra = c.keys - CODEC_FIELDS - %w[session_input host_cores]
    fail!("codec #{id}: unknown field(s) #{extra.join(', ')}") unless extra.empty?
    fail!("codec #{id}: name is a kernel's too") if kernel_names.include?(id)
    fail!("codec #{id}: name must be snake_case ending in _io") unless id.match?(/\A[a-z][a-z0-9_]*_io\z/)
    t = scalar_by_id[c["type"]] or fail!("codec #{id}: unknown type #{c['type'].inspect}")
    fail!("codec #{id}: unknown typmod #{c['typmod'].inspect}") unless CODEC_TYPMODS.include?(c["typmod"])
    session = c.fetch("session_input", false)
    fail!("codec #{id}: session_input must be a boolean") unless [true, false].include?(session)
    fail!("codec #{id}: host must be a boolean") unless [true, false].include?(c["host"])
    cls = classes[t["class"].sub(/\(\d+\)\z/, "")] or fail!("codec #{id}: type #{t['id']} has no known class")
    if c["host"] && !(cls["host"] && %w[none precision].include?(c["typmod"]))
      fail!("codec #{id}: host = true needs a class a host may claim and a typmod a host registration expresses (none or precision)")
    end
    if c.key?("host_cores")
      cores = c["host_cores"]
      unless cores.is_a?(Array) && !cores.empty? && (cores - %w[go rust ts]).empty? && c["host"]
        fail!("codec #{id}: host_cores must be a non-empty list of go, rust, ts on a codec with host = true")
      end
    end
  end
  missing = scalar_by_id.keys - codecs.map { |c| c["type"] }
  fail!("kernels.toml: no codec for type(s) #{missing.join(', ')}") unless missing.empty?
  twice = codecs.map { |c| c["type"] }.tally.select { |_, n| n > 1 }.keys
  fail!("kernels.toml: more than one codec for #{twice.join(', ')}") unless twice.empty?
  codecs
end

# (22) the engine-kernel catalog (kernels.toml).
# A set kernel (set_returning = true, PostgreSQL's proretset) declares its result or, returning
# TABLE(...), its columns (OUT parameters) in its place.
KERNEL_FIELDS = %w[name args volatility strict traps preserves_equality errors cost builtin].freeze
KERNEL_OPTIONAL = %w[result columns set_returning result_byte_cost keeps_inputs builtin_cast host window frame_sensitive aggregate direct_args hypothetical variadic cores].freeze
# The aggregate-only fields: an ordered-set kernel's direct-argument count, and the hypothetical-set
# and VARIADIC "any" flags (PostgreSQL's aggkind, aggnumdirectargs, provariadic).
AGGREGATE_ONLY_FIELDS = %w[direct_args hypothetical variadic].freeze
# The row kernels besides the sequence kernels that need resolve-time state, so stay unoffered.
RESOLVE_STATE_KERNELS = %w[
  text_substring_regex text_substring_similar text_regex_match text_regex_imatch
  range_contains range_contains_elem range_contained_by range_elem_contained_by range_overlaps
  range_strictly_left range_strictly_right range_not_extend_right range_not_extend_left range_adjacent
].freeze
# The aggregates with no [[aggregate]] row (builtin-registration.md §7 step 6c item 1 (c)), typed by
# their own resolvers, and the kind of each: an ordered-set or hypothetical-set aggregate (the
# hand_resolved_functions names HOOKLESS_AGGREGATES lists) or a plain one (the object aggregates).
HAND_RESOLVED_AGGREGATES = {
  "mode" => :ordered_set, "percentile_cont" => :ordered_set, "percentile_disc" => :ordered_set,
  "rank" => :hypothetical, "dense_rank" => :hypothetical, "percent_rank" => :hypothetical,
  "cume_dist" => :hypothetical, "json_object_agg" => :plain, "jsonb_object_agg" => :plain,
  "json_object_agg_unique" => :plain, "jsonb_object_agg_unique" => :plain,
}.freeze

# The value range an integer layout class holds: a two's-complement integer of its body width.
def class_range(cls)
  bits = cls["body_width"] * 8
  [-(2**(bits - 1)), (2**(bits - 1)) - 1]
end

# PostgreSQL's polymorphic pseudo-types as a catalog row's family and a kernel's polymorphic slot name
# them (a host signature's polymorphic slots, extensibility.md §4.2.6).
POLYMORPHIC = %w[any anyelement anyarray anycompatible anycompatiblearray anyrange anyenum].freeze

# Whether built-in type `ty` meets kernel slot `slot`: one of its listed types, or a type of one of
# its classes whose scalars.toml range is the class's whole range (a type with a value invariant —
# date, the timestamps — is not). A polymorphic pseudo-type (a polymorphic row's family) meets only
# the polymorphic slot of its own name, and that slot nothing else.
def slot_admits?(slot, ty, scalar_by_id, class_by_id)
  return slot["polymorphic"] == ty if slot.key?("polymorphic") || POLYMORPHIC.include?(ty)
  return slot["types"].include?(ty) if slot.key?("types")

  t = scalar_by_id.fetch(ty)
  cls = class_by_id[t["class"]]
  return false unless cls && slot["classes"].include?(t["class"])
  return false unless cls["integer"]

  t.key?("min") && t.key?("max") && [t["min"], t["max"]] == class_range(cls)
end

def check_kernel_slot(id, what, slot, scalar_ids, class_by_id)
  fail!("kernel #{id}: #{what} must be a table") unless slot.is_a?(Hash)
  ok = slot.keys.length == 1 && (slot.key?("classes") || slot.key?("types") || slot.key?("polymorphic"))
  fail!("kernel #{id}: #{what} needs exactly one of classes / types / polymorphic") unless ok
  if slot.key?("polymorphic")
    fail!("kernel #{id}: #{what} names unknown pseudo-type #{slot['polymorphic'].inspect} (#{POLYMORPHIC.join(', ')})") unless POLYMORPHIC.include?(slot["polymorphic"])
    return
  end
  list = slot.values.first
  fail!("kernel #{id}: #{what} lists nothing") unless list.is_a?(Array) && !list.empty? && list.uniq.length == list.length
  if slot.key?("classes")
    list.each { |c| fail!("kernel #{id}: #{what} names unknown layout class #{c.inspect}") unless class_by_id.key?(c) }
  else
    # A type, or an array of one ("f64[]", a host signature's container slot spelling).
    list.each { |t| fail!("kernel #{id}: #{what} names unknown type #{t.inspect}") unless scalar_ids.include?(t.delete_suffix("[]")) }
  end
end

def check_kernels(operators, windows, aggregates, scalars, error_codes, set_returning)
  doc = TomlRB.load_file(File.join(FUNC_DIR, "kernels.toml"))
  fail!("kernels.toml: schema_version must be 1") unless doc["schema_version"] == 1
  kernels = doc["kernel"] || []
  fail!("kernels.toml: no [[kernel]] entries") if kernels.empty?
  classes = TomlRB.load_file(File.join(SPEC_DIR, "types", "layout_classes.toml"))["class"]
  class_by_id = classes.to_h { |c| [c["id"], c] }
  scalar_by_id = (scalars["type"] || []).to_h { |t| [t["id"], t] }
  scalar_ids = scalar_by_id.keys.to_set
  # A kernel's fixed result may also be a built-in range type (the range constructors' i32range;
  # builtin-registration.md §7 step 6c item 4).
  result_ids = scalar_ids + range_type_ids
  units = TomlRB.load_file(File.join(SPEC_DIR, "cost", "schedule.toml"))["unit"].map { |u| u["id"] }.to_set
  casts = TomlRB.load_file(File.join(SPEC_DIR, "types", "casts.toml"))["cast"]
  dup = kernels.map { |k| k["name"] }.tally.select { |_, n| n > 1 }.keys
  fail!("kernels.toml: duplicate kernel name #{dup.join(', ')}") unless dup.empty?

  kernels.each do |k|
    id = k["name"] || "(unnamed)"
    KERNEL_FIELDS.each { |f| fail!("kernel #{id}: missing field `#{f}`") unless k.key?(f) }
    extra = k.keys - KERNEL_FIELDS - KERNEL_OPTIONAL
    fail!("kernel #{id}: unknown field(s) #{extra.join(', ')}") unless extra.empty?
    check_cores(k, "kernel #{id}")
    fail!("kernel #{id}: name must be lowercase snake_case") unless id.match?(/\A[a-z][a-z0-9]*(_[a-z0-9]+)+\z/)
    fail!("kernel #{id}: args must be an array") unless k["args"].is_a?(Array)
    k["args"].each_with_index { |s, i| check_kernel_slot(id, "argument #{i + 1}", s, scalar_ids, class_by_id) }
    set = k.fetch("set_returning", false)
    fail!("kernel #{id}: set_returning must be a boolean") unless [true, false].include?(set)
    if k.key?("columns")
      cols = k["columns"]
      fail!("kernel #{id}: columns only on a set kernel, in place of result") unless set && !k.key?("result")
      ok = cols.is_a?(Array) && cols.length >= 2 && cols.all? { |c| c.is_a?(Hash) && c["name"].is_a?(String) && !c["name"].empty? }
      fail!("kernel #{id}: columns must be two or more { name, <slot> } tables") unless ok
      fail!("kernel #{id}: column names must be unique") unless cols.map { |c| c["name"] }.uniq.length == cols.length
      cols.each { |c| check_kernel_slot(id, "column #{c['name']}", c.reject { |key, _| key == "name" }, result_ids, class_by_id) }
    else
      fail!("kernel #{id}: missing field `result`") unless k.key?("result")
      check_kernel_slot(id, "result", k["result"], result_ids, class_by_id)
    end
    fail!("kernel #{id}: volatility must be immutable|stable|volatile") unless VOLATILITIES.include?(k["volatility"])
    %w[strict traps preserves_equality].each do |f|
      fail!("kernel #{id}: #{f} must be a boolean") unless [true, false].include?(k[f])
    end
    errors = k["errors"]
    fail!("kernel #{id}: errors must be a sorted array of codes") unless errors.is_a?(Array) && errors == errors.sort.uniq
    errors.each { |c| fail!("kernel #{id}: error code #{c.inspect} is not in registry.toml") unless error_codes.include?(c) }
    if !k["traps"] && (!errors.empty? || k["volatility"] != "immutable")
      fail!("kernel #{id}: traps = false requires errors = [] and volatility = \"immutable\"")
    end
    fail!("kernel #{id}: preserves_equality requires traps = false") if k["preserves_equality"] && k["traps"]
    fail!("kernel #{id}: cost #{k['cost'].inspect} is not a schedule.toml unit") unless units.include?(k["cost"])
    if k.key?("keeps_inputs") && ![true, false].include?(k["keeps_inputs"])
      fail!("kernel #{id}: keeps_inputs must be a boolean")
    end
    fail!("kernel #{id}: host must be a boolean") if k.key?("host") && ![true, false].include?(k["host"])
    # A sequence kernel (its call traces the sequence a view depends on, by the function's name), a
    # regular-expression substring or match kernel (its pattern is compiled at resolve) and a range
    # containment, positional or adjacency kernel (its node carries the range's element type, which
    # the operator's resolver supplies) need resolve-time state no registration supplies
    # (builtin-registration.md §7 step 6c item 3).
    if (id.start_with?("sequence_") || RESOLVE_STATE_KERNELS.include?(id)) && k["host"] != false
      fail!("kernel #{id}: needs resolve-time state, so it is not offered to a registration (host = false)")
    end
    if k.key?("result_byte_cost") && !units.include?(k["result_byte_cost"])
      fail!("kernel #{id}: result_byte_cost #{k['result_byte_cost'].inspect} is not a schedule.toml unit")
    end
    fail!("kernel #{id}: builtin must be an array") unless k["builtin"].is_a?(Array)
    %w[window aggregate].each do |f|
      fail!("kernel #{id}: #{f} must be a boolean") if k.key?(f) && ![true, false].include?(k[f])
    end
    fail!("kernel #{id}: a kernel is a window or an aggregate kernel, not both") if k.fetch("window", false) && k.fetch("aggregate", false)
    if k.fetch("aggregate", false)
      # A hand-resolved aggregate's kernel ({ name } alone: an ordered-set, hypothetical-set or
      # object aggregate) is typed by its resolver, so it is not offered yet.
      if k["builtin"].any? { |b| !b.key?("args") && !b.key?("families") } && k["host"] != false
        fail!("kernel #{id}: a hand-resolved aggregate's kernel is not offered to a registration yet (host = false)")
      end
      check_aggregate_shape(k)
      fail!("kernel #{id}: an aggregate kernel takes no builtin_cast") if k.key?("builtin_cast")
      fail!("kernel #{id}: only a window kernel declares frame_sensitive") if k.key?("frame_sensitive")
      k["builtin"].each { |b| check_aggregate_builtin(k, b, aggregates, scalar_by_id, class_by_id) }
      next
    end
    if k.fetch("window", false)
      fail!("kernel #{id}: a window kernel needs a boolean frame_sensitive") unless [true, false].include?(k["frame_sensitive"])
      fail!("kernel #{id}: a window kernel is not offered to a registration yet (host = false)") unless k["host"] == false
      fail!("kernel #{id}: a window kernel takes no builtin_cast") if k.key?("builtin_cast")
      k["builtin"].each { |b| check_window_builtin(k, b, windows, scalar_by_id, class_by_id) }
      next
    end
    fail!("kernel #{id}: only a window kernel declares frame_sensitive") if k.key?("frame_sensitive")
    AGGREGATE_ONLY_FIELDS.each { |f| fail!("kernel #{id}: only an aggregate kernel declares #{f}") if k.key?(f) }
    if set
      fail!("kernel #{id}: a set kernel is not offered to a registration yet (host = false)") unless k["host"] == false
      fail!("kernel #{id}: a set kernel takes no builtin_cast") if k.key?("builtin_cast")
      k["builtin"].each { |b| check_set_kernel_builtin(k, b, set_returning, scalar_by_id, class_by_id) }
      next
    end
    k["builtin"].each { |b| check_kernel_builtin(k, b, operators, scalar_by_id, class_by_id) }
    Array(k["builtin_cast"]).each { |c| check_kernel_cast(k, c, casts, scalar_by_id, class_by_id) }
  end
  kernels
end

# One `builtin` entry of set kernel k against the [[set_returning]] row it names ({ name, families }):
# the row exists in a core of the kernel's, its member type tuples meet the kernel's argument slots,
# its result the kernel's result (or the last of its columns, the row's column), and its facts are the
# kernel's: errors, volatility (absent: immutable), strict (empty_on_null), cost generated_row.
def check_set_kernel_builtin(k, b, set_returning, scalar_by_id, class_by_id)
  id = k["name"]
  ok = b.is_a?(Hash) && b.keys.sort == %w[families name]
  fail!("kernel #{id}: builtin #{b.inspect} needs exactly name and families") unless ok
  sig = "#{b['name']}(#{b['families'].join(', ')})"
  cores = Array(k.fetch("cores", CORES))
  row = set_returning.find do |r|
    r["name"] == b["name"] && r["arg_families"] == b["families"] && (Array(r.fetch("cores", CORES)) & cores).any?
  end
  fail!("kernel #{id}: builtin #{sig}: no [[set_returning]] row of that name has those families") unless row
  fail!("kernel #{id}: builtin #{sig}: arity #{b['families'].length} != the kernel's #{k['args'].length}") unless b["families"].length == k["args"].length
  builtin_tuples(b, scalar_by_id).each do |args|
    args.each_with_index do |t, i|
      fail!("kernel #{id}: builtin #{sig}: argument #{i + 1} (#{t}) does not meet the kernel's contract") unless slot_admits?(k["args"][i], t, scalar_by_id, class_by_id)
    end
  end
  result = row["result"]
  slot = k["result"]
  if k.key?("columns")
    last = k["columns"].last
    fail!("kernel #{id}: builtin #{sig}: the last column #{last['name']} is not the row's column #{row['column']}") unless last["name"] == row["column"]
    slot = last.reject { |key, _| key == "name" }
  end
  container = result.end_with?("[]") && scalar_by_id.key?(result.delete_suffix("[]"))
  result_ok = container ? slot.fetch("types", []).include?(result) : scalar_by_id.key?(result) && slot_admits?(slot, result, scalar_by_id, class_by_id)
  fail!("kernel #{id}: builtin #{sig}: result #{result} does not meet the kernel's contract") unless result_ok
  facts = {
    "volatility" => row.fetch("volatility", "immutable"),
    "strict" => true,
    "errors" => row["errors"].sort,
    "cost" => "generated_row",
  }
  facts.each do |f, v|
    fail!("kernel #{id}: builtin #{sig}: #{f} #{k[f].inspect} differs from the set-returning row's #{v.inspect}") unless k[f] == v
  end
end

# One `builtin_cast` of kernel k against the casts.toml row it names: the row exists, its types meet
# the kernel's slots, and its traps (absent => true) and preserves_equality are the kernel's.
def check_kernel_cast(k, c, casts, scalar_by_id, class_by_id)
  id = k["name"]
  fail!("kernel #{id}: builtin_cast #{c.inspect} needs exactly from and to") unless c.is_a?(Hash) && c.keys.sort == %w[from to]
  fail!("kernel #{id}: builtin_cast needs a one-argument kernel") unless k["args"].length == 1
  pair = "#{c['from']} -> #{c['to']}"
  row = casts.find { |r| r["from"] == c["from"] && r["to"] == c["to"] }
  fail!("kernel #{id}: builtin_cast #{pair} is no casts.toml row") unless row
  fail!("kernel #{id}: builtin_cast #{pair}: #{c['from']} does not meet the argument slot") unless slot_admits?(k["args"][0], c["from"], scalar_by_id, class_by_id)
  fail!("kernel #{id}: builtin_cast #{pair}: #{c['to']} does not meet the result slot") unless slot_admits?(k["result"], c["to"], scalar_by_id, class_by_id)
  fail!("kernel #{id}: builtin_cast #{pair}: traps differs from casts.toml") unless row.fetch("traps", true) == k["traps"]
  fail!("kernel #{id}: builtin_cast #{pair}: preserves_equality differs from casts.toml") unless row.fetch("preserves_equality", false) == k["preserves_equality"]
end

# The scalars.toml types of each family, in file order.
def family_members(scalar_by_id)
  scalar_by_id.values.group_by { |t| t["family"] }.transform_values { |ts| ts.map { |t| t["id"] } }
end

# The argument type tuples a `builtin` entry names: its args, or every tuple of its families'
# member types (an operator row over a family pair runs at each member type pair, §8 item 14); a
# polymorphic family stands for itself.
def builtin_tuples(b, scalar_by_id)
  return [b["args"]] if b.key?("args")

  members = family_members(scalar_by_id)
  lists = b["families"].map { |f| POLYMORPHIC.include?(f) || container_family?(f, scalar_by_id.keys) ? [f] : members.fetch(f, []) }
  lists.empty? ? [[]] : lists[0].product(*lists[1..])
end

# The type a `promoted` result names at argument types args: the higher-ranked of them
# (scalars.toml rank), PostgreSQL's oprresult for every integer and float operator pair (int24pl
# is int4, float48pl float8); a family without ranks has one member.
def promoted_result(args, scalar_by_id)
  args.max_by { |t| scalar_by_id.dig(t, "rank") || 0 }
end

# The catalog row a `builtin` entry names: by exact argument types ({ name, args }: the one row of
# that name and arity whose families admit them) or as a whole row ({ name, families }).
def builtin_row(k, b, operators, scalar_by_id)
  id = k["name"]
  keys = b.is_a?(Hash) ? b.keys.sort - %w[kind cores] : []
  ok = b.is_a?(Hash) && (keys == %w[args name] || keys == %w[families name]) && [nil, "function"].include?(b["kind"])
  fail!("kernel #{id}: builtin #{b.inspect} needs exactly name and args, or name and families (and kind = \"function\")") unless ok
  # An entry names a function row when it says so, or when no operator row shares its name (an
  # operator row's internal name, div or mod, is the operator's otherwise).
  function = b["kind"] == "function" || operators.none? { |o| o["kind"] != "function" && o["name"] == b["name"] }
  operators = operators.select { |o| (o["kind"] == "function") == function }
  list = b["args"] || b["families"]
  sig = "#{b['name']}(#{Array(list).join(', ')})"
  fail!("kernel #{id}: builtin #{sig}: arity #{list.length} != the kernel's #{k['args'].length}") unless list.length == k["args"].length
  if b.key?("families")
    members = family_members(scalar_by_id)
    list.each { |f| fail!("kernel #{id}: builtin #{sig}: #{f.inspect} is no scalars.toml family") unless members.key?(f) || POLYMORPHIC.include?(f) || container_family?(f, scalar_by_id.keys) }
    rows = operators.select { |o| o["name"] == b["name"] && o["arg_families"] == list }
    fail!("kernel #{id}: builtin #{sig}: no catalog row of that name has those families") if rows.empty?
    return [rows.first, sig]
  end
  list.each { |t| fail!("kernel #{id}: builtin #{sig}: unknown type #{t.inspect}") unless scalar_by_id.key?(t) }
  rows = operators.select do |o|
    o["name"] == b["name"] && o["arity"] == list.length &&
      o["arg_families"].zip(list).all? { |fam, t| fam == "any" || fam == scalar_by_id[t]["family"] } &&
      (o["arg_types"].nil? || o["arg_types"] == list)
  end
  fail!("kernel #{id}: builtin #{sig}: no catalog row of that name admits those types") if rows.empty?
  fail!("kernel #{id}: builtin #{sig}: more than one catalog row admits those types") if rows.length > 1
  [rows.first, sig]
end

# One `builtin` signature of kernel k against the catalog row it names: at each of its argument type
# tuples the types and the row's result meet the kernel's contract, and the row's facts are the
# kernel's.
def check_kernel_builtin(k, b, operators, scalar_by_id, class_by_id)
  id = k["name"]
  row, sig = builtin_row(k, b, operators, scalar_by_id)
  builtin_tuples(b, scalar_by_id).each do |args|
    result = row["result"]
    result = promoted_result(args, scalar_by_id) if result == "promoted"
    # A fixed container result (string_to_array → text[]) is an array of a scalar id, which the
    # kernel's result names (builtin-registration.md §7 step 6c item 4).
    # A built-in range type (i32range(lo, hi) → i32range) is one too.
    container = (result.end_with?("[]") && scalar_by_id.key?(result.delete_suffix("[]"))) || range_type_ids.include?(result)
    fail!("kernel #{id}: builtin #{sig}: result #{result.inspect} is not a scalar id") unless scalar_by_id.key?(result) || POLYMORPHIC.include?(result) || container
    args.each_with_index do |t, i|
      fail!("kernel #{id}: builtin #{sig}: argument #{i + 1} (#{t}) does not meet the kernel's contract") unless slot_admits?(k["args"][i], t, scalar_by_id, class_by_id)
    end
    result_ok = container ? k["result"].fetch("types", []).include?(result) : slot_admits?(k["result"], result, scalar_by_id, class_by_id)
    fail!("kernel #{id}: builtin #{sig}: result #{result} does not meet the kernel's contract") unless result_ok
  end
  facts = {
    "volatility" => row["volatility"],
    "traps" => row.fetch("traps", true),
    "preserves_equality" => row.fetch("preserves_equality", false),
    "strict" => row["null"] == "propagates",
    "errors" => row["errors"].sort,
  }
  facts.each do |f, v|
    fail!("kernel #{id}: builtin #{sig}: #{f} #{k[f].inspect} differs from the catalog row's #{v.inspect}") unless k[f] == v
  end
  return if !row.key?("cost") && k["cost"] == "operator_eval"

  fail!("kernel #{id}: builtin #{sig}: the catalog row's cost #{row['cost'].inspect} differs from the kernel's #{k['cost']}")
end

# The call forms of a [[window]] row, each its argument families in order: the row's arg_families
# (the value's family, or ntile's count's) with the args shape's other arguments — lag/lead's integer
# offset and a default of the value's family, nth_value's integer position.
def window_forms(row)
  fams = row.fetch("arg_families", [])
  case row["args"]
  when "none" then [[]]
  when "one" then [fams]
  when "value_n" then [[fams[0], "integer"]]
  when "value_offset_default" then [[fams[0]], [fams[0], "integer"], [fams[0], "integer", fams[0]]]
  else fail!("window #{row['name']}: unknown args shape #{row['args'].inspect}")
  end
end

# The kernel slot spelling of a window row's family or result: its "any" value and same_as_input
# result are PostgreSQL's anyelement (the result is the value's type).
def window_slot_type(t) = %w[any same_as_input].include?(t) ? "anyelement" : t

# One `builtin` entry of window kernel k against the [[window]] row and call form it names: the form
# is one of the row's, its argument types (each family's members, a polymorphic family as itself)
# and the row's result meet the kernel's contract, and the row's facts are the kernel's.
def check_window_builtin(k, b, windows, scalar_by_id, class_by_id)
  id = k["name"]
  fail!("kernel #{id}: builtin #{b.inspect} needs exactly name and families") unless b.is_a?(Hash) && b.keys.sort == %w[families name]
  sig = "#{b['name']}(#{b['families'].join(', ')})"
  row = windows.find { |w| w["name"] == b["name"] }
  fail!("kernel #{id}: builtin #{sig}: no [[window]] row of that name") unless row
  fail!("kernel #{id}: builtin #{sig}: not a call form of the window row") unless window_forms(row).include?(b["families"])
  fail!("kernel #{id}: builtin #{sig}: arity #{b['families'].length} != the kernel's #{k['args'].length}") unless b["families"].length == k["args"].length
  members = family_members(scalar_by_id)
  b["families"].each_with_index do |f, i|
    tys = f == "any" ? [window_slot_type(f)] : members.fetch(f) { fail!("kernel #{id}: builtin #{sig}: #{f.inspect} is no scalars.toml family") }
    tys.each do |t|
      fail!("kernel #{id}: builtin #{sig}: argument #{i + 1} (#{t}) does not meet the kernel's contract") unless slot_admits?(k["args"][i], t, scalar_by_id, class_by_id)
    end
  end
  result = window_slot_type(row["result"])
  fail!("kernel #{id}: builtin #{sig}: result #{result} does not meet the kernel's contract") unless slot_admits?(k["result"], result, scalar_by_id, class_by_id)
  facts = { "errors" => row["errors"].sort, "frame_sensitive" => row["frame_sensitive"], "volatility" => "immutable", "cost" => "window_result" }
  facts.each do |f, v|
    fail!("kernel #{id}: builtin #{sig}: #{f} #{k[f].inspect} differs from the window row's #{v.inspect}") unless k[f] == v
  end
end

# The argument type tuples an aggregate kernel's `builtin` entry names: its args, or every tuple of
# its families' members, the "numeric" pseudo-family standing for the integer, decimal and float
# members and "any" for itself; count(*) is the empty tuple.
def aggregate_tuples(b, scalar_by_id)
  return [b["args"]] if b.key?("args")

  members = family_members(scalar_by_id)
  lists = b["families"].map do |f|
    case f
    when "any" then ["any"]
    when "numeric" then %w[integer decimal float].flat_map { |m| members.fetch(m) }
    else members.fetch(f, [])
    end
  end
  lists.empty? ? [[]] : lists[0].product(*lists[1..])
end

# The [[aggregate]] row an aggregate kernel's `builtin` entry names (by the row's name: count_star
# is count(*)): the row of that name whose arg_families are the entry's families, or the one whose
# families admit its args.
def aggregate_builtin_row(k, b, aggregates, scalar_by_id)
  id = k["name"]
  ok = b.is_a?(Hash) && (b.keys.sort == %w[args name] || b.keys.sort == %w[families name])
  fail!("kernel #{id}: builtin #{b.inspect} needs exactly name and args, or name and families") unless ok
  list = b["args"] || b["families"]
  sig = "#{b['name']}(#{list.join(', ')})"
  fail!("kernel #{id}: builtin #{sig}: arity #{list.length} != the kernel's #{k['args'].length}") unless list.length == k["args"].length
  rows = aggregates.select { |a| a["name"] == b["name"] }
  rows = if b.key?("families")
           rows.select { |a| a.fetch("arg_families", []) == list }
         else
           list.each { |t| fail!("kernel #{id}: builtin #{sig}: unknown type #{t.inspect}") unless scalar_by_id.key?(t) }
           rows.select do |a|
             fams = a.fetch("arg_families", [])
             fams.length == list.length && fams.zip(list).all? do |f, t|
               fam = scalar_by_id[t]["family"]
               f == "any" || f == fam || (f == "numeric" && %w[integer decimal float].include?(fam))
             end
           end
         end
  fail!("kernel #{id}: builtin #{sig}: no [[aggregate]] row of that name #{b.key?('args') ? 'admits those types' : 'has those families'}") if rows.empty?
  fail!("kernel #{id}: builtin #{sig}: more than one [[aggregate]] row admits those types") if rows.length > 1
  [rows.first, sig]
end

# The result type of aggregate row `row` at argument tuple `args`, as a kernel slot spells it: the
# row's scalar result, sum_widen's i64 (over i16, i32) or decimal (over i64), same_as_input's
# argument type (anyelement over "any"), array_of_input's anyarray.
def aggregate_result(row, args)
  case row["result"]
  when "sum_widen" then args.first == "i64" ? "decimal" : "i64"
  when "same_as_input" then args.first == "any" ? "anyelement" : args.first
  when "array_of_input" then "anyarray"
  else row["result"]
  end
end

# One `builtin` entry of aggregate kernel k against the [[aggregate]] row it names: at each of its
# argument type tuples the types and the row's result meet the kernel's contract — the "any" family
# meets an any or anyelement slot, and anyelement where the result is the argument's type or its
# array — and the row's facts are the kernel's (its errors; non-strict, as PostgreSQL's pg_proc
# declares every aggregate; cost aggregate_accumulate).
def check_aggregate_builtin(k, b, aggregates, scalar_by_id, class_by_id)
  id = k["name"]
  return check_hand_aggregate_builtin(k, b) if b.is_a?(Hash) && b.keys == ["name"]
  if k.key?("direct_args")
    fail!("kernel #{id}: builtin #{b.inspect}: an ordered-set kernel implements a hand-resolved aggregate ({ name } alone)")
  end

  row, sig = aggregate_builtin_row(k, b, aggregates, scalar_by_id)
  derived = %w[same_as_input array_of_input].include?(row["result"])
  aggregate_tuples(b, scalar_by_id).each do |args|
    args.each_with_index do |t, i|
      slot = k["args"][i]
      ok = if t == "any"
             derived ? slot["polymorphic"] == "anyelement" : %w[any anyelement].include?(slot["polymorphic"])
           else
             slot_admits?(slot, t, scalar_by_id, class_by_id)
           end
      fail!("kernel #{id}: builtin #{sig}: argument #{i + 1} (#{t}) does not meet the kernel's contract") unless ok
    end
    result = aggregate_result(row, args)
    fail!("kernel #{id}: builtin #{sig}: result #{result} does not meet the kernel's contract") unless slot_admits?(k["result"], result, scalar_by_id, class_by_id)
  end
  facts = { "errors" => row["errors"].sort, "strict" => false, "cost" => "aggregate_accumulate" }
  facts.each do |f, v|
    fail!("kernel #{id}: builtin #{sig}: #{f} #{k[f].inspect} differs from the aggregate row's #{v.inspect}") unless k[f] == v
  end
end

# An aggregate kernel's ordered-set fields: direct_args (PostgreSQL's aggnumdirectargs) a count
# leaving at least one aggregated slot; hypothetical only on an ordered-set kernel; variadic only on
# a hypothetical-set kernel of one direct and one aggregated slot.
def check_aggregate_shape(k)
  id = k["name"]
  if k.key?("direct_args")
    n = k["direct_args"]
    fail!("kernel #{id}: direct_args must leave at least one aggregated argument") unless n.is_a?(Integer) && n >= 0 && n < k["args"].length
  end
  %w[hypothetical variadic].each do |f|
    fail!("kernel #{id}: #{f} must be a boolean") if k.key?(f) && ![true, false].include?(k[f])
  end
  fail!("kernel #{id}: only an ordered-set kernel (direct_args) is hypothetical") if k.fetch("hypothetical", false) && !k.key?("direct_args")
  return unless k.fetch("variadic", false)

  ok = k.fetch("hypothetical", false) && k["direct_args"] == 1 && k["args"].length == 2
  fail!("kernel #{id}: variadic needs a hypothetical-set kernel of one direct and one aggregated slot") unless ok
end

# A `builtin` entry naming a hand-resolved aggregate (an aggregate with no [[aggregate]] row,
# HAND_RESOLVED_AGGREGATES): its kind is the kernel's — an ordered-set aggregate's kernel has
# direct_args and is not hypothetical, a hypothetical-set one's is hypothetical, a plain one's has
# neither — and its facts are PostgreSQL's (non-strict, cost aggregate_accumulate).
def check_hand_aggregate_builtin(k, b)
  id = k["name"]
  name = b["name"]
  kind = HAND_RESOLVED_AGGREGATES[name] or fail!("kernel #{id}: builtin #{name}: no [[aggregate]] row or hand-resolved aggregate of that name")
  have = if k.fetch("hypothetical", false) then :hypothetical
         elsif k.key?("direct_args") then :ordered_set
         else :plain
         end
  fail!("kernel #{id}: builtin #{name}: a #{kind} aggregate's kernel, not a #{have} one") unless have == kind
  fail!("kernel #{id}: builtin #{name}: an aggregate kernel is non-strict with cost aggregate_accumulate") unless !k["strict"] && k["cost"] == "aggregate_accumulate"
end

# (28) the row kernels (builtin-registration.md §7 step 6c item 1 (a)–(c)): every catalog operator
# row, and every scalar function row no resolver hook types, has each of its argument type tuples
# (builtin_tuples: every member type tuple, the families themselves for a polymorphic one)
# implemented by exactly one kernel's `builtin` entry, and every [[window]] row each of its call
# forms (window_forms) by exactly one window kernel's, and every [[aggregate]] row each of its
# argument type tuples (aggregate_tuples) by exactly one aggregate kernel's (§8 item 12 (a)). The
# Every [[set_returning]] row no FROM hook types has its set kernels (check 27). Returns the number of
# rows covered.
def check_row_kernels(operators, windows, aggregates, scalars, kernels, hooks, ranges, set_returning)
  scalar_by_id = scalars.to_h { |t| [t["id"], t] }
  agg_covered = Hash.new { |h, key| h[key] = [] }
  hand_forms = Hash.new { |h, key| h[key] = [] }
  kernels.select { |k| k.fetch("aggregate", false) }.each do |k|
    k["builtin"].each do |b|
      if b.keys == ["name"]
        # A hand-resolved aggregate's forms are its kernels' contracts: no two alike.
        form = [k["direct_args"], k["args"]]
        fail!("kernels.toml: hand-resolved aggregate #{b['name']} has two kernels of one contract: #{k['name']}") if hand_forms[b["name"]].include?(form)
        hand_forms[b["name"]] << form
        next
      end
      row, = aggregate_builtin_row(k, b, aggregates, scalar_by_id)
      aggregate_tuples(b, scalar_by_id).each { |args| agg_covered[[row.object_id, args]] << k["name"] }
    end
  end
  aggregates.each do |a|
    fams = a.fetch("arg_families", [])
    sig = "#{a['name']}(#{fams.join(', ')})"
    aggregate_tuples({ "families" => fams }, scalar_by_id).each do |args|
      ks = agg_covered[[a.object_id, args]]
      fail!("catalog.toml: aggregate #{sig} has no kernel at (#{args.join(', ')}) (kernels.toml builtin)") if ks.empty?
      fail!("catalog.toml: aggregate #{sig} has more than one kernel at (#{args.join(', ')}): #{ks.join(', ')}") if ks.length > 1
    end
  end
  window_covered = Hash.new { |h, key| h[key] = [] }
  kernels.select { |k| k.fetch("window", false) }.each do |k|
    k["builtin"].each { |b| window_covered[[b["name"], b["families"]]] << k["name"] }
  end
  windows.each do |w|
    window_forms(w).each do |form|
      ks = window_covered[[w["name"], form]]
      sig = "#{w['name']}(#{form.join(', ')})"
      fail!("catalog.toml: window #{sig} has no kernel (kernels.toml builtin)") if ks.empty?
      fail!("catalog.toml: window #{sig} has more than one kernel: #{ks.join(', ')}") if ks.length > 1
    end
  end
  from_hooked = hooks.select { |h| h["call"] == "from" }.flat_map { |h| h["functions"] }.to_set
  set_covered = Hash.new { |h, key| h[key] = [] }
  kernels.select { |k| k.fetch("set_returning", false) }.each do |k|
    k["builtin"].each do |b|
      builtin_tuples(b, scalar_by_id).each { |args| set_covered[[b["name"], b["families"], args]] << k["name"] }
    end
  end
  set_rows = set_returning.reject { |s| from_hooked.include?(s["name"]) }
  set_rows.each do |s|
    sig = "#{s['name']}(#{s['arg_families'].join(', ')})"
    builtin_tuples({ "families" => s["arg_families"] }, scalar_by_id).each do |args|
      ks = set_covered[[s["name"], s["arg_families"], args]]
      fail!("catalog.toml: set_returning #{sig} has no set kernel at (#{args.join(', ')}) (kernels.toml builtin)") if ks.empty?
      fail!("catalog.toml: set_returning #{sig} has more than one set kernel at (#{args.join(', ')}): #{ks.join(', ')}") if ks.length > 1
    end
  end
  kernels = kernels.reject { |k| k.fetch("window", false) || k.fetch("aggregate", false) || k.fetch("set_returning", false) }
  hooked = hooks.select { |h| h["call"] == "scalar" }.flat_map { |h| h["functions"] }.to_set
  if hooks.any? { |h| h.fetch("range_constructors", false) }
    ranges.each { |r| hooked << r["id"]; Array(r["aliases"]).each { |a| hooked << a } }
  end
  covered = Hash.new { |h, key| h[key] = [] }
  kernels.each do |k|
    k["builtin"].each do |b|
      row, = builtin_row(k, b, operators, scalar_by_id)
      builtin_tuples(b, scalar_by_id).each { |args| covered[[row.object_id, args]] << k["name"] }
    end
  end
  rows = operators.select { |o| o["kind"] != "function" || !hooked.include?(o["name"]) }
  rows.each do |o|
    what = o["kind"] == "function" ? "function" : "operator"
    sig = "#{o['name']}(#{o['arg_families'].join(', ')})"
    o["arg_families"].each do |f|
      next if POLYMORPHIC.include?(f) || container_family?(f, scalar_by_id.keys)

      fail!("catalog.toml: #{what} #{sig}: family #{f} has no member types to implement") if family_members(scalar_by_id).fetch(f, []).empty?
    end
    # A row narrowed to exact argument types (arg_types: PostgreSQL has interval * float8 only, not
    # one per float type) is implemented at those types alone.
    if (types = o["arg_types"])
      ok = types.length == o["arg_families"].length &&
           types.zip(o["arg_families"]).all? { |t, f| scalar_by_id.dig(t, "family") == f }
      fail!("catalog.toml: #{what} #{sig}: arg_types #{types.inspect} are not members of its families") unless ok
    end
    (types ? [types] : builtin_tuples({ "families" => o["arg_families"] }, scalar_by_id)).each do |args|
      ks = covered[[o.object_id, args]]
      fail!("catalog.toml: #{what} #{sig} has no kernel at (#{args.join(', ')}) (kernels.toml builtin)") if ks.empty?
      fail!("catalog.toml: #{what} #{sig} has more than one kernel at (#{args.join(', ')}): #{ks.join(', ')}") if ks.length > 1
    end
  end
  HAND_RESOLVED_AGGREGATES.each_key do |n|
    fail!("kernels.toml: hand-resolved aggregate #{n} has no aggregate kernel") if hand_forms[n].empty?
    fail!("verify.rb: hand-resolved aggregate #{n} has an [[aggregate]] row") if aggregates.any? { |a| a["name"] == n }
  end
  ordered = HAND_RESOLVED_AGGREGATES.reject { |_, kind| kind == :plain }.keys.to_set
  fail!("verify.rb: the ordered-set and hypothetical-set HAND_RESOLVED_AGGREGATES are not HOOKLESS_AGGREGATES") unless ordered == HOOKLESS_AGGREGATES
  rows.length + windows.length + aggregates.length + HAND_RESOLVED_AGGREGATES.length + set_rows.length
end

main

