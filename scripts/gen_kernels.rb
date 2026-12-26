#!/usr/bin/env ruby
# frozen_string_literal: true

# Codegen "middle path" (CLAUDE.md §5): generate the per-language engine-kernel catalog from
# spec/functions/kernels.toml (builtin-registration.md §2, §3.2 item 5, D2, D3): each kernel's
# public name, contract and declared facts. DATA only: the code that binds a kernel — the inlined
# evaluation arm or node kind it shares with the built-in — is hand-written per core and looked up
# by name (§5 forbids codegenning the evaluator). Each class slot also carries the built-in types it
# admits, derived here from spec/types/scalars.toml (a type of the class whose min/max is the
# class's whole range), so no core lists type names. Cost units are resolved to their weights from
# spec/cost/schedule.toml. Coherence is spec/functions/verify.rb's (check 22). Build-time only.
#
#   ruby scripts/gen_kernels.rb            # (re)write the generated files
#   ruby scripts/gen_kernels.rb --check    # fail if any checked-in file is stale
#
# The reasoning lives in spec/design/builtin-registration.md and spec/design/codegen.md.

require "bundler/setup"
require "toml-rb"

REPO = File.expand_path("..", __dir__)
KERNELS = File.join(REPO, "spec", "functions", "kernels.toml")
CLASSES = File.join(REPO, "spec", "types", "layout_classes.toml")
SCALARS = File.join(REPO, "spec", "types", "scalars.toml")
SCHEDULE = File.join(REPO, "spec", "cost", "schedule.toml")
CATALOG = File.join(REPO, "spec", "functions", "catalog.toml")

TARGETS = [
  ["impl/rust/src/kernels_gen.rs", :rust_file, "rust"],
  ["impl/go/kernels_gen.go",       :go_file,   "go"],
  ["impl/ts/src/kernels_gen.ts",   :ts_file,   "ts"],
].freeze

# The cores of the differential set. A kernel, a catalog row or a resolver hook may name the cores
# it is in so far (`cores`, absent: every core) while a step lands Go first and Rust and TypeScript
# follow (builtin-registration.md §7 step 6c item 4): each file is generated from its core's view.
CORES = %w[go rust ts].freeze

# The core whose file is being generated (main sets it per target).
def core = @core

# Whether a kernels.toml or catalog.toml entry is in the core being generated.
def in_core?(entry) = Array(entry.fetch("cores", CORES)).include?(core)

# The catalog.toml operator and function rows of the core being generated.
def catalog_rows
  @catalog_rows ||= {}
  @catalog_rows[core] ||= TomlRB.load_file(CATALOG).fetch("operator").select { |o| in_core?(o) }
end

# Whether a kernel's builtin entry b names a function row: one marked kind = "function", or one whose
# name no operator row of the core shares (an operator row's internal name, div or mod, is the
# operator's unless the entry says otherwise).
def names_function?(b)
  return true if b[:kind] == "function"

  catalog_rows.none? { |o| o["kind"] != "function" && o["name"] == b[:name] }
end

def fail!(msg)
  warn "FAIL: #{msg}"
  exit 1
end

def pascal(id) = id.split("_").map(&:capitalize).join

def class_by_id
  @class_by_id ||= TomlRB.load_file(CLASSES).fetch("class").to_h { |c| [c["id"], c] }
end

def scalars
  @scalars ||= TomlRB.load_file(SCALARS).fetch("type")
end

def weights
  @weights ||= TomlRB.load_file(SCHEDULE).fetch("unit").to_h { |u| [u["id"], u["weight"]] }
end

# The built-in types a slot admits: its listed types, or the types of its classes whose range is
# the class's whole range (verify.rb's slot_admits?), in scalars.toml order.
def slot_builtins(slot)
  return slot["types"] if slot.key?("types")
  return [] if slot.key?("polymorphic")

  scalars.select do |t|
    cls = class_by_id[t["class"]]
    next false unless cls && slot["classes"].include?(t["class"]) && cls["integer"]

    bits = cls["body_width"] * 8
    t.key?("min") && t.key?("max") && [t["min"], t["max"]] == [-(2**(bits - 1)), (2**(bits - 1)) - 1]
  end.map { |t| t["id"] }
end

def kernels
  @kernels ||= {}
  @kernels[core] ||= TomlRB.load_file(KERNELS).fetch("kernel").select { |k| in_core?(k) }.map do |k|
    slot = lambda do |s|
      { classes: s.fetch("classes", []), builtins: slot_builtins(s), polymorphic: s.fetch("polymorphic", "") }
    end
    unit = lambda do |u|
      w = weights[u] or fail!("#{KERNELS}: kernel #{k['name']}: unknown cost unit #{u.inspect}")
      w
    end
    {
      name: k.fetch("name"),
      args: k.fetch("args").map(&slot),
      result: k.key?("columns") ? { classes: [], builtins: [], polymorphic: "" } : slot.(k.fetch("result")),
      volatility: k.fetch("volatility"),
      strict: k.fetch("strict"),
      traps: k.fetch("traps"),
      preserves_equality: k.fetch("preserves_equality"),
      errors: k.fetch("errors"),
      cost_unit: k.fetch("cost"),
      cost: unit.(k.fetch("cost")),
      byte_unit: k["result_byte_cost"] || "",
      byte_cost: k["result_byte_cost"] ? unit.(k["result_byte_cost"]) : 0,
      keeps_inputs: k.fetch("keeps_inputs", false),
      host: k.fetch("host", true),
      window: k.fetch("window", false),
      frame_sensitive: k.fetch("frame_sensitive", false),
      aggregate: k.fetch("aggregate", false),
      # An ordered-set aggregate kernel's direct-argument count (-1: not ordered-set), and the
      # hypothetical-set and VARIADIC "any" flags.
      direct_args: k.fetch("direct_args", -1),
      hypothetical: k.fetch("hypothetical", false),
      variadic: k.fetch("variadic", false),
      # A set-returning kernel (PostgreSQL's proretset) and its output columns (its OUT
      # parameters, RETURNS TABLE), each [name, slot]; a kernel with columns has no one result.
      set_returning: k.fetch("set_returning", false),
      columns: k.fetch("columns", []).map { |c| [c.fetch("name"), slot.(c)] },
      # The catalog rows the kernel implements: { name, args } (exact types) or { name, families }
      # (a whole row by its argument families), or { name } alone (a hand-resolved aggregate); kind
      # "function" names the function row of a name an operator row shares. An entry naming a
      # function row the core does not have yet is not the core's, nor one whose cores omit it.
      builtin: k.fetch("builtin").filter_map do |b|
        next if b["kind"] == "function" && catalog_rows.none? { |o| o["kind"] == "function" && o["name"] == b["name"] }
        next unless in_core?(b)

        { name: b.fetch("name"), args: b["args"], families: b["families"], kind: b["kind"] }
      end,
    }
  end
end

# The type codecs (kernels.toml [[codec]], builtin-registration.md §3.6 item 1): each codec's name,
# the built-in type it is the codec of, that type's layout class and bytes(n) width (from
# scalars.toml, so no core restates them), its typmod packing, session input and host flag.
CODEC_TYPMODS = %w[none length decimal precision interval].freeze

def codecs
  @codecs ||= TomlRB.load_file(KERNELS).fetch("codec", []).map do |c|
    t = scalars.find { |s| s["id"] == c.fetch("type") } or
      fail!("#{KERNELS}: codec #{c['name']}: unknown type #{c['type'].inspect}")
    CODEC_TYPMODS.include?(c.fetch("typmod")) or
      fail!("#{KERNELS}: codec #{c['name']}: unknown typmod #{c['typmod'].inspect}")
    m = t.fetch("class").match(/\A([a-z][a-z0-9]*)(?:\((\d+)\))?\z/) or
      fail!("#{SCALARS}: type #{t['id']}: bad class #{t['class'].inspect}")
    {
      name: c.fetch("name"),
      type: t["id"],
      class: m[1],
      param: m[2].to_i,
      typmod: c.fetch("typmod"),
      session_input: c.fetch("session_input", false),
      host: c.fetch("host"),
    }
  end
end

# The resolver hooks (kernels.toml [[resolver_hook]], builtin-registration.md §3.1 item 7, §7 step
# 6b): each hook's name, its call position and the function names registered with it.
HOOK_CALLS = %w[scalar from].freeze

def resolver_hooks
  @resolver_hooks ||= {}
  @resolver_hooks[core] ||= TomlRB.load_file(KERNELS).fetch("resolver_hook", []).select { |h| in_core?(h) }.map do |h|
    HOOK_CALLS.include?(h.fetch("call")) or
      fail!("#{KERNELS}: resolver hook #{h['name']}: unknown call #{h['call'].inspect}")
    {
      name: h.fetch("name"),
      from: h.fetch("call") == "from",
      functions: h.fetch("functions"),
      range_constructors: h.fetch("range_constructors", false),
    }
  end
end

HEADER = <<~TXT
  Engine kernels (spec/functions/kernels.toml), CLAUDE.md §5's codegen middle path: each kernel's
  public name, contract (a slot's layout classes and the built-in types it admits) and declared
  facts. DATA only: the binding of a kernel to its evaluation arm is hand-written
  (spec/design/builtin-registration.md §2, D3). Regenerate with `mise run codegen`;
  `mise run verify` fails if this file is stale.
TXT

def comment(prefix) = HEADER.lines.map { |l| "#{prefix} #{l}".rstrip + "\n" }.join

def str_list(list) = Array(list).map { |s| "\"#{s}\"" }.join(", ")

def go_slot(s)
  classes = s[:classes].map { |c| "layout#{pascal(c)}" }.join(", ")
  poly = s[:polymorphic].empty? ? "" : ", polymorphic: \"#{s[:polymorphic]}\""
  "{classes: []layoutClass{#{classes}}, builtins: []string{#{str_list(s[:builtins])}}#{poly}}"
end

def go_volatility(v) = "Volatility#{pascal(v)}"

def go_builtin(b)
  list = b[:families] || b[:args]
  function = b[:kind] == "function" ? ", function: true" : ""
  "{name: \"#{b[:name]}\", types: []string{#{str_list(list)}}, families: #{!b[:families].nil?}#{function}}"
end

def go_codec_rows
  codecs.map do |c|
    "\t{name: \"#{c[:name]}\", builtin: \"#{c[:type]}\", class: layout#{pascal(c[:class])}, param: #{c[:param]}, " \
      "typmod: \"#{c[:typmod]}\", sessionInput: #{c[:session_input]}, host: #{c[:host]}},"
  end.join("\n")
end

def go_hook_rows
  resolver_hooks.map do |h|
    "\t{name: \"#{h[:name]}\", from: #{h[:from]}, functions: []string{#{str_list(h[:functions])}}, " \
      "rangeConstructors: #{h[:range_constructors]}},"
  end.join("\n")
end

# The reserved component's function registrations (builtin-registration.md §7 step 6c item 3): one
# per catalog.toml kind = "function" row a scalar kernel names, in catalog order, as the public
# registration naming that kernel spells it — [name, argument types, result, kernel]. A row the
# kernel names by its families is one registration over the row's slots (a family of several
# members as a family slot, family:integer; a one-member family as its type; a pseudo-type,
# lower(anyrange), as itself); a row whose kernels
# name exact argument types (abs(integer), to_char(integer, text)) is one registration per type
# tuple, as PostgreSQL has abs(int2), abs(int4) and abs(int8). A promoted result is the family
# slot's type (promoted), or with none the tuple's higher-ranked member (gcd(i16, i32) is i32, as the
# arithmetic operators' per-pair results are).
def reserved_functions
  @reserved_functions ||= {}
  @reserved_functions[core] ||= begin
    members = Hash.new { |h, f| h[f] = [] }
    scalars.each { |t| members[t["family"]] << t["id"] }
    family_of = scalars.to_h { |t| [t["id"], t["family"]] }
    rank = scalars.each_with_index.to_h { |t, i| [t["id"], i] }
    slot = lambda do |fam|
      next fam if fam.start_with?("any") # a polymorphic pseudo-type (lower(anyrange))
      next fam if fam.end_with?("[]") # a fixed container slot (jsonb_set's text[] path)

      members[fam].length > 1 ? "family:#{fam}" : members[fam].fetch(0)
    end
    rows = catalog_rows.select { |o| o["kind"] == "function" }
    rows.flat_map do |row|
      fams = row["arg_families"]
      kernels.reject { |k| k[:window] || k[:aggregate] || k[:set_returning] }.flat_map do |k|
        k[:builtin].filter_map do |b|
          next unless b[:name] == row["name"] && names_function?(b)

          if b[:families]
            next unless b[:families] == fams

            args = fams.map(&slot)
            result = row["result"]
            if result == "promoted" && args.none? { |a| a.start_with?("family:") }
              result = args.fetch(0)
            end
          else
            next unless b[:args].length == fams.length && b[:args].each_with_index.all? { |t, i| family_of[t] == fams[i] }
            next unless row["arg_types"].nil? || row["arg_types"] == b[:args]

            args = b[:args]
            result = row["result"] == "promoted" ? args.max_by { |t| rank.fetch(t) } : row["result"]
          end
          [row["name"], args, result, k[:name], row["arg_names"], row["variadic"], row["arg_defaults"]]
        end
      end
    end
  end
end

# A registration of a row with parameter names (make_date(year, month, day)) declares them, so named
# notation reaches it, and of a VARIADIC row its VARIADIC last parameter, so a spread or the VARIADIC
# keyword's array reaches it, and of a row with defaults (arg_defaults) its defaults, each the literal
# read by its parameter's type (reservedDefault), so a call may omit them (builtin-registration.md §7
# step 6c item 4).
def go_reserved_functions
  reserved_functions.map do |name, args, result, kernel, names, variadic, defaults|
    named = names ? ".WithParamNames(#{str_list(names)})" : ""
    named += ".WithVariadic()" if variadic
    if defaults
      first = args.length - defaults.length
      values = defaults.each_with_index.map do |d, i|
        "reservedDefault(\"#{args.fetch(first + i)}\", #{d.dump})"
      end
      named += ".WithDefaults(#{values.join(', ')})"
    end
    "\t\tNewEngineKernelFunction(\"#{name}\", []string{#{str_list(args)}}, \"#{result}\", \"#{kernel}\")#{named},"
  end.join("\n")
end

# The reserved component's set-returning registrations (builtin-registration.md §7 step 6c item 4):
# one per catalog.toml [[set_returning]] row a set kernel names by its families, in catalog order —
# [name, argument types, result, columns, kernel, parameter names, defaults]. A row's slots are its
# families (a one-member family as its type); its result is the row's SETOF type, or, for a kernel
# with columns (json_each), none: the registration returns the kernel's columns, RETURNS TABLE.
def reserved_set_functions
  @reserved_set_functions ||= {}
  @reserved_set_functions[core] ||= begin
    members = Hash.new { |h, f| h[f] = [] }
    scalars.each { |t| members[t["family"]] << t["id"] }
    rows = (TomlRB.load_file(CATALOG)["set_returning"] || []).select { |r| in_core?(r) }
    rows.flat_map do |row|
      fams = row["arg_families"]
      kernels.select { |k| k[:set_returning] }.flat_map do |k|
        k[:builtin].filter_map do |b|
          next unless b[:name] == row["name"] && b[:families] == fams

          args = fams.map { |f| members[f].length > 1 ? "family:#{f}" : members[f].fetch(0) }
          [row["name"], args, row["result"], k[:columns], k[:name], row["arg_names"], row["arg_defaults"]]
        end
      end
    end
  end
end

# A set-returning registration as the public SETOF and TABLE registrations spell it, naming its
# kernel; parameter names and defaults as go_reserved_functions declares them.
def go_reserved_set_functions
  reserved_set_functions.map do |name, args, result, columns, kernel, names, defaults|
    named = names ? ".WithParamNames(#{str_list(names)})" : ""
    if defaults
      first = args.length - defaults.length
      values = defaults.each_with_index.map do |d, i|
        "reservedDefault(\"#{args.fetch(first + i)}\", #{d.dump})"
      end
      named += ".WithDefaults(#{values.join(', ')})"
    end
    if columns.empty?
      "\t\tnewEngineKernelSetFunction(\"#{name}\", []string{#{str_list(args)}}, \"#{result}\", \"#{kernel}\")#{named},"
    else
      cols = columns.map { |cn, s| "{Name: \"#{cn}\", Type: \"#{s[:builtins].fetch(0)}\"}" }.join(", ")
      "\t\tnewEngineKernelTableFunction(\"#{name}\", []string{#{str_list(args)}}, []HostColumn{#{cols}}, \"#{kernel}\")#{named},"
    end
  end.join("\n")
end

# The reserved component's operator registrations (builtin-registration.md §7 step 6c item 3): one
# per type tuple of every catalog.toml operator row with a symbol, in catalog order, as the public
# registration spells it — [symbol, kernel, left, right, result], left "" for a prefix operator. A
# row's kernel named by exact argument types registers at those types; one named by the row's
# families registers at every tuple of its families' member types, as PostgreSQL has one operator per
# type pair (§8 item 14), and a polymorphic row once at its pseudo-types. A promoted result is the
# tuple's higher-ranked member. The operator names its kernel's function (a reserved registration of
# the kernel's name at the tuple's types).
def reserved_operators
  @reserved_operators ||= {}
  @reserved_operators[core] ||= begin
    members = Hash.new { |h, f| h[f] = [] }
    scalars.each { |t| members[t["family"]] << t["id"] }
    rank = scalars.each_with_index.to_h { |t, i| [t["id"], i] }
    family_of = scalars.to_h { |t| [t["id"], t["family"]] }
    rows = catalog_rows.select { |o| o["kind"] != "function" && o["symbol"] }
    rows.flat_map do |row|
      fams = row["arg_families"]
      kernels.reject { |k| k[:window] || k[:aggregate] || k[:set_returning] }.flat_map do |k|
        k[:builtin].flat_map do |b|
          next [] unless b[:name] == row["name"] && b[:kind] != "function"

          tuples =
            if b[:args]
              next [] unless b[:args].length == fams.length && b[:args].each_with_index.all? { |t, i| family_of[t] == fams[i] }
              # A row naming its exact argument types registers only the kernel at those types.
              next [] unless row["arg_types"].nil? || row["arg_types"] == b[:args]

              [b[:args]]
            elsif b[:families] == fams
              if fams.any? { |f| f.start_with?("any") }
                [fams]
              else
                fams.map { |f| members.fetch(f) }.reduce { |acc, m| acc.product(m).map(&:flatten) }.map { |t| Array(t) }
              end
            else
              []
            end
          tuples.map do |tuple|
            result = row["result"] == "promoted" ? tuple.max_by { |t| rank.fetch(t) } : row["result"]
            left, right = tuple.length == 1 ? ["", tuple[0]] : tuple
            [row["symbol"], k[:name], left, right, result]
          end
        end
      end
    end
  end
end

# The reserved component's aggregate registrations (builtin-registration.md §7 step 6c item 3): one
# per argument type tuple of every catalog.toml [[aggregate]] row, in catalog order, as the public
# registration spells it — [name, argument types, result, kernel], the SQL name (the row's surface,
# count for count_star). A row's kernel named by exact argument types registers at those types; one
# named by the row's families registers at every tuple of its families' member types, as PostgreSQL
# has one aggregate per argument type (avg(int2), avg(int4), avg(int8)); a polymorphic family ("any")
# registers once at the kernel's pseudo-type ("any", anyelement); the statistics aggregates' numeric
# pseudo-family registers (f64, f64) only, as PostgreSQL's, an integer or decimal argument reaching it
# by its implicit cast (§8 items 15 and 19); count(*) registers over no argument. The result is the
# kernel's: its pseudo-type, its fixed type, or, for a result named by layout class (bit_and), the
# argument's type.
def reserved_aggregates
  @reserved_aggregates ||= {}
  @reserved_aggregates[core] ||= begin
    members = Hash.new { |h, f| h[f] = [] }
    scalars.each { |t| members[t["family"]] << t["id"] }
    family_of = scalars.to_h { |t| [t["id"], t["family"]] }
    rows = TomlRB.load_file(CATALOG).fetch("aggregate")
    rows.flat_map do |row|
      fams = row["arg"] == "star" ? [] : row.fetch("arg_families")
      kernels.select { |k| k[:aggregate] }.flat_map do |k|
        k[:builtin].flat_map do |b|
          next [] unless b[:name] == row["name"]

          tuples =
            if b[:args]
              next [] unless b[:args].length == fams.length && b[:args].each_with_index.all? { |t, i| family_of[t] == fams[i] }

              [b[:args]]
            elsif b[:families] == fams
              if fams.empty?
                [[]]
              elsif fams.all? { |f| f == "numeric" }
                [fams.map { "f64" }]
              else
                fams.each_with_index.map do |f, i|
                  f.start_with?("any") ? [k[:args][i][:polymorphic]] : members.fetch(f)
                end.reduce { |acc, m| acc.product(m).map(&:flatten) }.map { |t| Array(t) }
              end
            else
              []
            end
          name = row["arg"] == "star" ? row["surface"].downcase : row["name"]
          tuples.map do |tuple|
            res = k[:result]
            result =
              if !res[:polymorphic].empty? then res[:polymorphic]
              elsif !res[:builtins].empty? && res[:classes].empty? then res[:builtins].fetch(0)
              else tuple.fetch(0)
              end
            [name, tuple, result, k[:name]]
          end
        end
      end
    end
  end
end

def go_reserved_aggregates
  reserved_aggregates.map do |name, args, result, kernel|
    "\t\tNewEngineKernelAggregate(\"#{name}\", []string{#{str_list(args)}}, \"#{result}\", \"#{kernel}\"),"
  end.join("\n")
end

def go_reserved_operators
  reserved_operators.map do |symbol, kernel, left, right, result|
    "\t{symbol: \"#{symbol}\", kernel: \"#{kernel}\", left: \"#{left}\", right: \"#{right}\", result: \"#{result}\"},"
  end.join("\n")
end

def go_file
  rows = kernels.map do |k|
    [
      "\t{",
      "\t\tname:              \"#{k[:name]}\",",
      "\t\targs:              []engineKernelSlot{#{k[:args].map { |s| go_slot(s) }.join(', ')}},",
      "\t\tresult:            engineKernelSlot#{go_slot(k[:result])},",
      "\t\tvolatility:        #{go_volatility(k[:volatility])},",
      "\t\tstrict:            #{k[:strict]},",
      "\t\ttraps:             #{k[:traps]},",
      "\t\tpreservesEquality: #{k[:preserves_equality]},",
      "\t\terrors:            []string{#{str_list(k[:errors])}},",
      "\t\tcostUnit:          \"#{k[:cost_unit]}\",",
      "\t\tcost:              #{k[:cost]},",
      "\t\tresultByteUnit:    \"#{k[:byte_unit]}\",",
      "\t\tresultByteCost:    #{k[:byte_cost]},",
      "\t\tkeepsInputs:       #{k[:keeps_inputs]},",
      "\t\thost:              #{k[:host]},",
      *(k[:window] ? ["\t\twindow:            true,", "\t\tframeSensitive:    #{k[:frame_sensitive]},"] : []),
      *(k[:aggregate] ? ["\t\taggregate:         true,", "\t\tdirectArgs:        #{k[:direct_args]},"] : []),
      *(k[:hypothetical] ? ["\t\thypothetical:      true,"] : []),
      *(k[:variadic] ? ["\t\tvariadic:          true,"] : []),
      *(k[:set_returning] ? ["\t\tsetReturning:      true,"] : []),
      *(k[:columns].empty? ? [] : ["\t\tcolumns:           []engineKernelColumn{#{k[:columns].map { |cn, s| "{name: \"#{cn}\", slot: engineKernelSlot#{go_slot(s)}}" }.join(', ')}},"]),
      "\t\tbuiltin:           []engineKernelBuiltin{#{k[:builtin].map { |b| go_builtin(b) }.join(', ')}},",
      "\t},",
    ].join("\n")
  end.join("\n")
  <<~GO
    // Code generated by scripts/gen_kernels.rb. DO NOT EDIT.
    //
    #{comment('//').chomp}

    package jed

    // engineKernelSlot is one slot of an engine kernel's contract: a host type meets it when its
    // layout class is one of classes; a built-in type when it is one of builtins. A polymorphic
    // slot (polymorphic, a PostgreSQL pseudo-type: anyarray, anyrange, …) is bound by its call's
    // resolution; only an unoffered kernel has one.
    type engineKernelSlot struct {
    	classes     []layoutClass
    	builtins    []string
    	polymorphic string
    }

    // engineKernelRow is one engine kernel: its name, contract and declared facts.
    type engineKernelRow struct {
    	name              string
    	args              []engineKernelSlot
    	result            engineKernelSlot
    	volatility        Volatility
    	strict            bool
    	traps             bool
    	preservesEquality bool
    	errors            []string
    	// costUnit is the unit charged once per call, cost its weight.
    	costUnit string
    	cost     int64
    	// resultByteUnit is the unit charged per payload byte of the result ("" when none),
    	// resultByteCost its weight.
    	resultByteUnit string
    	resultByteCost int64
    	// keepsInputs: as an aggregate's transition, the state retains the row's arguments.
    	keepsInputs bool
    	// host: a registration may name the kernel (kernels.toml host); an unoffered kernel binds only
    	// the catalog rows it implements.
    	host bool
    	// window: a window kernel (kernels.toml window), called once per partition row by the window
    	// stage; frameSensitive whether its value depends on the current row's frame.
    	window         bool
    	frameSensitive bool
    	// aggregate: an aggregate kernel (kernels.toml aggregate), the whole aggregate over a state
    	// the engine keeps; binding it gives the accumulator.
    	aggregate bool
    	// directArgs: an ordered-set aggregate kernel's direct-argument count (its first slots), -1
    	// for any other aggregate kernel; hypothetical a hypothetical-set one; variadic its direct and
    	// aggregated slots each repeated, as many direct arguments as aggregated (VARIADIC "any").
    	directArgs   int
    	hypothetical bool
    	variadic     bool
    	// setReturning: a set-returning kernel (kernels.toml set_returning, PostgreSQL's proretset),
    	// a FROM-clause row source whose rows are of its result type, or, with columns, of its
    	// output columns (OUT parameters; result is then empty).
    	setReturning bool
    	columns      []engineKernelColumn
    	// builtin is the catalog rows the kernel implements, in kernels.toml order.
    	builtin []engineKernelBuiltin
    }

    // engineKernelColumn is one output column of a set-returning kernel (kernels.toml columns): its
    // name and the slot its values meet.
    type engineKernelColumn struct {
    	name string
    	slot engineKernelSlot
    }

    // engineKernelBuiltin is one catalog row an engine kernel implements (kernels.toml builtin): the
    // row named name at the argument types types, or, when families, the whole row whose argument
    // families are types.
    type engineKernelBuiltin struct {
    	name     string
    	types    []string
    	families bool
    	// function: the entry names the function row of a name an operator row shares (kernels.toml
    	// kind = "function").
    	function bool
    }

    // engineKernelRows is every engine kernel, in kernels.toml order.
    var engineKernelRows = [...]engineKernelRow{
    #{rows}
    }

    // engineCodecRow is one type codec (kernels.toml [[codec]]): its name, the built-in type it is
    // the codec of, that type's layout class and bytes(n) width, its typmod packing ("none",
    // "length", "decimal", "precision", "interval"), whether its input reads the session time zone,
    // and whether a host type may name it.
    type engineCodecRow struct {
    	name         string
    	builtin      string
    	class        layoutClass
    	param        uint8
    	typmod       string
    	sessionInput bool
    	host         bool
    }

    // engineCodecRows is every type codec, in kernels.toml order.
    var engineCodecRows = [...]engineCodecRow{
    #{go_codec_rows}
    }

    // resolverHookRow is one provisional resolver hook (kernels.toml [[resolver_hook]]): its name,
    // whether it types a set-returning call in FROM (else a call in an expression), the function
    // names registered with it, and whether it also serves the range constructors (every range
    // type's name and alias).
    type resolverHookRow struct {
    	name              string
    	from              bool
    	functions         []string
    	rangeConstructors bool
    }

    // resolverHookRows is every resolver hook, in kernels.toml order.
    var resolverHookRows = [...]resolverHookRow{
    #{go_hook_rows}
    }

    // registerReservedFunctions registers jed's scalar functions — every catalog.toml function row
    // an engine kernel implements, in catalog order — through the public registration a host makes,
    // each naming its row's kernel (builtin-registration.md §7 step 6c item 3). It runs once per
    // process, while the reserved tier is built and its builder seeds (reservedTier.registerFunctions).
    func registerReservedFunctions(b *EnvironmentBuilder) {
    	for _, f := range []*HostFunction{
    #{go_reserved_functions}
    	} {
    		if err := b.RegisterFunction(f); err != nil {
    			panic("BUG: registering a reserved function: " + err.Error())
    		}
    	}
    }

    // registerReservedSetFunctions registers jed's set-returning functions — every catalog.toml
    // [[set_returning]] row a set kernel implements, in catalog order — through the registration a
    // host's SETOF or TABLE function makes, each naming its row's set kernel
    // (builtin-registration.md §7 step 6c item 4). It runs once per process, while the reserved tier
    // is built and its builder seeds (reservedTier.registerSetFunctions).
    func registerReservedSetFunctions(b *EnvironmentBuilder) {
    	for _, f := range []*HostFunction{
    #{go_reserved_set_functions}
    	} {
    		if err := b.RegisterFunction(f); err != nil {
    			panic("BUG: registering a reserved set-returning function: " + err.Error())
    		}
    	}
    }

    // registerReservedAggregates registers jed's aggregates — every catalog.toml [[aggregate]] row at
    // each argument type tuple, in catalog order — through the public registration a host makes,
    // each naming its row's aggregate kernel (builtin-registration.md §7 step 6c item 3). It runs once
    // per process, while the reserved tier is built and its builder seeds
    // (reservedTier.registerAggregates).
    func registerReservedAggregates(b *EnvironmentBuilder) {
    	for _, a := range []*HostAggregate{
    #{go_reserved_aggregates}
    	} {
    		if err := b.RegisterAggregate(a); err != nil {
    			panic("BUG: registering a reserved aggregate: " + err.Error())
    		}
    	}
    }

    // reservedOperatorRows is jed's operators — every catalog.toml operator row with a symbol, one
    // row per type tuple it runs at, in catalog order — each naming its row's kernel; left is "" for
    // a prefix operator (builtin-registration.md §7 step 6c item 3). registerReservedOperators
    // registers them through the public registrations a host makes.
    var reservedOperatorRows = [...]reservedOperatorRow{
    #{go_reserved_operators}
    }
  GO
end

# rust_slot is a slot's struct literal as rustfmt prints it at indent: one field per line.
def rust_slot(s, indent)
  classes = s[:classes].map { |c| "LayoutClass::#{pascal(c)}" }.join(", ")
  pad = " " * indent
  ["EngineKernelSlot {",
   "#{pad}    classes: &[#{classes}],",
   "#{pad}    builtins: &[#{str_list(s[:builtins])}],",
   "#{pad}    polymorphic: \"#{s[:polymorphic]}\",",
   "#{pad}}"].join("\n")
end

# rust_str_slice is a struct field `field: &[...]` of string literals as rustfmt prints it at indent:
# on one line when the list fits rustfmt's array width (60 columns); else, when every literal is
# short (rustfmt's 10-column element threshold), packed onto lines of at most 100 columns; else one
# literal per line.
def rust_str_slice(field, list, indent)
  pad = " " * indent
  text = "[#{str_list(list)}]"
  return ["#{pad}#{field}: &#{text},"] if text.length <= 60

  items = list.map { |a| "\"#{a}\"," }
  inner = "#{pad}    "
  body = if items.all? { |i| i.length - 1 <= 10 }
           items.each_with_object([]) do |item, rows|
             if rows.empty? || "#{rows.last} #{item}".length > 100
               rows << "#{inner}#{item}"
             else
               rows[-1] = "#{rows.last} #{item}"
             end
           end
         else
           items.map { |i| "#{inner}#{i}" }
         end
  ["#{pad}#{field}: &[", *body, "#{pad}],"]
end

def rust_builtin_lit(b, indent)
  pad = " " * indent
  list = b[:families] || b[:args]
  ["EngineKernelBuiltin {",
   "#{pad}    name: \"#{b[:name]}\",",
   *rust_str_slice("types", list, indent + 4),
   "#{pad}    families: #{!b[:families].nil?},",
   "#{pad}    function: #{b[:kind] == 'function'},",
   "#{pad}}"].join("\n")
end

# rust_builtin is a kernel's builtin list as rustfmt prints it.
def rust_builtin(list)
  return "        builtin: &[]," if list.empty?
  return "        builtin: &[#{rust_builtin_lit(list[0], 8)}]," if list.length == 1

  (["        builtin: &["] + list.map { |b| "            #{rust_builtin_lit(b, 12)}," } + ["        ],"]).join("\n")
end

def rust_codec_rows
  codecs.map do |c|
    ["    EngineCodecRow {",
     "        name: \"#{c[:name]}\",",
     "        builtin: \"#{c[:type]}\",",
     "        class: LayoutClass::#{pascal(c[:class])},",
     "        param: #{c[:param]},",
     "        typmod: \"#{c[:typmod]}\",",
     "        session_input: #{c[:session_input]},",
     "        host: #{c[:host]},",
     "    },"].join("\n")
  end.join("\n")
end

# rust_hook_rows is the resolver hook rows as rustfmt prints them: a function list on one line when
# it fits rustfmt's array width (60 columns), else one name per line.
def rust_hook_rows
  resolver_hooks.map do |h|
    list = "[#{str_list(h[:functions])}]"
    functions = if list.length <= 60
                  ["        functions: &#{list},"]
                else
                  ["        functions: &[", *h[:functions].map { |f| "            \"#{f}\"," }, "        ],"]
                end
    ["    ResolverHookRow {",
     "        name: \"#{h[:name]}\",",
     "        from: #{h[:from]},",
     *functions,
     "        range_constructors: #{h[:range_constructors]},",
     "    },"].join("\n")
  end.join("\n")
end

# rust_reserved_functions is reserved_functions as rustfmt prints its rows (rust_str_slice's lists).
def rust_reserved_functions
  reserved_functions.map do |name, args, result, kernel, names, variadic, defaults|
    ["    ReservedFunctionRow {",
     "        name: \"#{name}\",",
     *rust_str_slice("args", args, 8),
     "        result: \"#{result}\",",
     "        kernel: \"#{kernel}\",",
     *rust_str_slice("param_names", Array(names), 8),
     "        variadic: #{variadic ? 'true' : 'false'},",
     *rust_str_slice("defaults", Array(defaults), 8),
     "    },"].join("\n")
  end.join("\n")
end

# rust_columns is a set kernel's output columns as rustfmt prints them: one per line.
def rust_columns(columns)
  return "        columns: &[]," if columns.empty?

  (["        columns: &["] + columns.map do |cn, s|
    ["            EngineKernelColumn {",
     "                name: \"#{cn}\",",
     "                slot: #{rust_slot(s, 16)},",
     "            },"].join("\n")
  end + ["        ],"]).join("\n")
end

# rust_reserved_set_functions is reserved_set_functions as rustfmt prints its rows (rust_str_slice's
# lists); a TABLE registration's columns as (name, type) pairs, its result "record".
def rust_reserved_set_functions
  reserved_set_functions.map do |name, args, result, columns, kernel, names, defaults|
    result = "record" unless columns.empty?
    pairs = columns.map { |cn, s| "(\"#{cn}\", \"#{s[:builtins].fetch(0)}\")" }
    # rustfmt keeps the list on one line within its array width (60 columns).
    cols = if "[#{pairs.join(', ')}]".length <= 60
             ["        columns: &[#{pairs.join(', ')}],"]
           else
             ["        columns: &["] + pairs.map { |pr| "            #{pr}," } + ["        ],"]
           end
    ["    ReservedSetFunctionRow {",
     "        name: \"#{name}\",",
     *rust_str_slice("args", args, 8),
     "        result: \"#{result}\",",
     *cols,
     "        kernel: \"#{kernel}\",",
     *rust_str_slice("param_names", Array(names), 8),
     *rust_str_slice("defaults", Array(defaults), 8),
     "    },"].join("\n")
  end.join("\n")
end

# rust_reserved_operators is reserved_operators as rustfmt prints its rows, one field per line.
def rust_reserved_operators
  reserved_operators.map do |symbol, kernel, left, right, result|
    ["    ReservedOperatorRow {",
     "        symbol: \"#{symbol}\",",
     "        kernel: \"#{kernel}\",",
     "        left: \"#{left}\",",
     "        right: \"#{right}\",",
     "        result: \"#{result}\",",
     "    },"].join("\n")
  end.join("\n")
end

# rust_reserved_aggregates is reserved_aggregates as rustfmt prints its rows, one field per line.
def rust_reserved_aggregates
  reserved_aggregates.map do |name, args, result, kernel|
    ["    ReservedAggregateRow {",
     "        name: \"#{name}\",",
     "        args: &[#{str_list(args)}],",
     "        result: \"#{result}\",",
     "        kernel: \"#{kernel}\",",
     "    },"].join("\n")
  end.join("\n")
end

def rust_file
  rows = kernels.map do |k|
    lines = ["    EngineKernelRow {", "        name: \"#{k[:name]}\","]
    if k[:args].empty?
      lines << "        args: &[],"
    elsif k[:args].length == 1
      # rustfmt hugs a lone struct literal in its slice.
      lines << "        args: &[#{rust_slot(k[:args][0], 8)}],"
    else
      lines << "        args: &["
      k[:args].each { |a| lines << "            #{rust_slot(a, 12)}," }
      lines << "        ],"
    end
    lines += [
      "        result: #{rust_slot(k[:result], 8)},",
      "        volatility: \"#{k[:volatility]}\",",
      "        strict: #{k[:strict]},",
      "        traps: #{k[:traps]},",
      "        preserves_equality: #{k[:preserves_equality]},",
      *rust_str_slice("errors", k[:errors], 8),
      "        cost_unit: \"#{k[:cost_unit]}\",",
      "        cost: #{k[:cost]},",
      "        result_byte_unit: \"#{k[:byte_unit]}\",",
      "        result_byte_cost: #{k[:byte_cost]},",
      "        keeps_inputs: #{k[:keeps_inputs]},",
      "        host: #{k[:host]},",
      "        window: #{k[:window]},",
      "        frame_sensitive: #{k[:frame_sensitive]},",
      "        aggregate: #{k[:aggregate]},",
      "        direct_args: #{k[:direct_args]},",
      "        hypothetical: #{k[:hypothetical]},",
      "        variadic: #{k[:variadic]},",
      "        set_returning: #{k[:set_returning]},",
      rust_columns(k[:columns]),
      rust_builtin(k[:builtin]),
      "    },",
    ]
    lines.join("\n")
  end.join("\n")
  <<~RS
    // @generated by scripts/gen_kernels.rb — DO NOT EDIT.
    //
    #{comment('//').chomp}

    use crate::layout_gen::LayoutClass;

    /// One slot of an engine kernel's contract: a host type meets it when its layout class is one of
    /// `classes`; a built-in type when it is one of `builtins`. A polymorphic slot (`polymorphic`, a
    /// PostgreSQL pseudo-type such as `anyarray`; empty otherwise) is bound by its call's resolution;
    /// only an unoffered kernel has one.
    #[derive(Clone, Copy, Debug)]
    pub struct EngineKernelSlot {
        pub classes: &'static [LayoutClass],
        pub builtins: &'static [&'static str],
        pub polymorphic: &'static str,
    }

    /// One engine kernel: its name, contract and declared facts.
    #[derive(Clone, Copy, Debug)]
    pub struct EngineKernelRow {
        pub name: &'static str,
        pub args: &'static [EngineKernelSlot],
        pub result: EngineKernelSlot,
        /// "immutable", "stable" or "volatile".
        pub volatility: &'static str,
        pub strict: bool,
        pub traps: bool,
        pub preserves_equality: bool,
        pub errors: &'static [&'static str],
        /// The unit charged once per call, and its weight.
        pub cost_unit: &'static str,
        pub cost: i64,
        /// The unit charged per payload byte of the result ("" when none), and its weight.
        pub result_byte_unit: &'static str,
        pub result_byte_cost: i64,
        /// As an aggregate's transition, the state retains the row's arguments.
        pub keeps_inputs: bool,
        /// A registration may name the kernel (kernels.toml `host`); an unoffered kernel binds only
        /// the catalog rows it implements.
        pub host: bool,
        /// A window kernel (kernels.toml `window`), called once per partition row by the window
        /// stage, and whether its value depends on the current row's frame.
        pub window: bool,
        #[allow(dead_code)] // read once the core binds the window rows by kernel (6c item 1 (c))
        pub frame_sensitive: bool,
        /// An aggregate kernel (kernels.toml `aggregate`): the whole aggregate over a state the
        /// engine keeps; binding it gives the accumulator.
        pub aggregate: bool,
        /// An ordered-set aggregate kernel's direct-argument count (its first slots; -1 for any
        /// other kernel), a hypothetical-set one, and its direct and aggregated slots each repeated
        /// (VARIADIC "any").
        pub direct_args: i32,
        #[allow(dead_code)] // a hypothetical-set call is told by its WITHIN GROUP syntax
        pub hypothetical: bool,
        pub variadic: bool,
        /// A set-returning kernel (kernels.toml `set_returning`, PostgreSQL's proretset): a
        /// FROM-clause row source whose rows are of its result type, or, with `columns`, of its
        /// output columns (OUT parameters; `result` is then empty).
        pub set_returning: bool,
        pub columns: &'static [EngineKernelColumn],
        /// The catalog rows the kernel implements, in kernels.toml order.
        pub builtin: &'static [EngineKernelBuiltin],
    }

    /// One output column of a set-returning kernel (kernels.toml `columns`): its name and the slot
    /// its values meet.
    #[derive(Clone, Copy, Debug)]
    pub struct EngineKernelColumn {
        pub name: &'static str,
        pub slot: EngineKernelSlot,
    }

    /// One catalog row an engine kernel implements (kernels.toml `builtin`): the row named `name` at
    /// the argument types `types`, or, when `families`, the whole row whose argument families are
    /// `types`. `function`: the entry names the function row of a name an operator row shares
    /// (kernels.toml kind = "function", `div`).
    #[derive(Clone, Copy, Debug)]
    pub struct EngineKernelBuiltin {
        pub name: &'static str,
        pub types: &'static [&'static str],
        pub families: bool,
        pub function: bool,
    }

    /// Every engine kernel, in kernels.toml order.
    pub const ENGINE_KERNEL_ROWS: &[EngineKernelRow] = &[
    #{rows}
    ];

    /// One type codec (kernels.toml `[[codec]]`): its name, the built-in type it is the codec of,
    /// that type's layout class and bytes(n) width, its typmod packing ("none", "length",
    /// "decimal", "precision", "interval"), whether its input reads the session time zone, and
    /// whether a host type may name it.
    #[allow(dead_code)] // read once the core registers its types through RegisterType (step 5b)
    #[derive(Clone, Copy, Debug)]
    pub struct EngineCodecRow {
        pub name: &'static str,
        pub builtin: &'static str,
        pub class: LayoutClass,
        pub param: u8,
        pub typmod: &'static str,
        pub session_input: bool,
        pub host: bool,
    }

    /// Every type codec, in kernels.toml order.
    #[allow(dead_code)] // read once the core registers its types through RegisterType (step 5b)
    pub const ENGINE_CODEC_ROWS: &[EngineCodecRow] = &[
    #{rust_codec_rows}
    ];

    /// One provisional resolver hook (kernels.toml `[[resolver_hook]]`): its name, whether it types a
    /// set-returning call in FROM (else a call in an expression), the function names registered with
    /// it, and whether it also serves the range constructors (every range type's name and alias).
    #[derive(Clone, Copy, Debug)]
    pub struct ResolverHookRow {
        pub name: &'static str,
        pub from: bool,
        pub functions: &'static [&'static str],
        pub range_constructors: bool,
    }

    /// Every resolver hook, in kernels.toml order.
    pub const RESOLVER_HOOK_ROWS: &[ResolverHookRow] = &[
    #{rust_hook_rows}
    ];

    /// One of jed's scalar function registrations (builtin-registration.md §7 step 6c item 3): a
    /// catalog.toml function row an engine kernel implements, as the public registration naming
    /// that kernel spells it — its name, argument types (a family slot `family:integer`), result
    /// (`promoted` its family), kernel and the row's parameter names (`make_date(year, month,
    /// day)`; empty for none), which the registration declares so named notation reaches it; whether
    /// the row is VARIADIC (its last parameter takes a spread or the VARIADIC keyword's array); and
    /// the row's defaults (catalog.toml `arg_defaults`: an integer, true / false or a 'quoted'
    /// literal, each read by its parameter's type), so a call may omit them.
    #[derive(Clone, Copy, Debug)]
    pub struct ReservedFunctionRow {
        pub name: &'static str,
        pub args: &'static [&'static str],
        pub result: &'static str,
        pub kernel: &'static str,
        pub param_names: &'static [&'static str],
        pub variadic: bool,
        pub defaults: &'static [&'static str],
    }

    /// jed's scalar functions — every catalog.toml function row an engine kernel implements, in
    /// catalog order — which the reserved tier registers once per process through the public
    /// registration a host makes, each naming its row's kernel
    /// (reserved_tier.rs, `ReservedTier::function_registrations`).
    pub const RESERVED_FUNCTION_ROWS: &[ReservedFunctionRow] = &[
    #{rust_reserved_functions}
    ];

    /// One of jed's set-returning function registrations (builtin-registration.md §7 step 6c item 4):
    /// a catalog.toml `[[set_returning]]` row a set kernel implements, as the public SETOF or TABLE
    /// registration naming that kernel spells it — its name, argument types (a row's families, a
    /// one-member family its type), result (the SETOF type, or "record" for a TABLE registration),
    /// output columns (a TABLE registration's (name, type) pairs, the kernel's; empty for SETOF),
    /// kernel, and the row's parameter names and defaults (catalog.toml `arg_names`,
    /// `arg_defaults`; empty for none).
    #[derive(Clone, Copy, Debug)]
    pub struct ReservedSetFunctionRow {
        pub name: &'static str,
        pub args: &'static [&'static str],
        pub result: &'static str,
        pub columns: &'static [(&'static str, &'static str)],
        pub kernel: &'static str,
        pub param_names: &'static [&'static str],
        pub defaults: &'static [&'static str],
    }

    /// jed's set-returning functions — every catalog.toml `[[set_returning]]` row a set kernel
    /// implements, in catalog order — which the reserved tier registers once per process through
    /// the registration a host's SETOF or TABLE function makes, each naming its row's set kernel
    /// (reserved_tier.rs, `ReservedTier::set_registrations`).
    pub const RESERVED_SET_FUNCTION_ROWS: &[ReservedSetFunctionRow] = &[
    #{rust_reserved_set_functions}
    ];

    /// One of jed's operator registrations (builtin-registration.md §7 step 6c item 3): `symbol` over
    /// (`left`, `right`) — `left` empty for a prefix operator — computed by the function of `kernel`'s
    /// name at those types, returning `result` (a type or a polymorphic pseudo-type).
    #[derive(Clone, Copy, Debug)]
    pub struct ReservedOperatorRow {
        pub symbol: &'static str,
        pub kernel: &'static str,
        pub left: &'static str,
        pub right: &'static str,
        pub result: &'static str,
    }

    /// jed's operators — every catalog.toml operator row with a symbol, one row per type tuple it
    /// runs at, in catalog order — each naming its row's kernel, which the reserved tier registers
    /// once per process through the public registrations a host makes
    /// (reserved_tier.rs, `ReservedTier::operator_registrations`).
    pub const RESERVED_OPERATOR_ROWS: &[ReservedOperatorRow] = &[
    #{rust_reserved_operators}
    ];

    /// One of jed's aggregate registrations (builtin-registration.md §7 step 6c item 3): a
    /// catalog.toml `[[aggregate]]` row at one argument type tuple, as the public registration naming
    /// its kernel spells it — its SQL name, argument types (a type or a polymorphic pseudo-type; none
    /// for `count(*)`), result (the kernel's) and kernel.
    #[derive(Clone, Copy, Debug)]
    pub struct ReservedAggregateRow {
        pub name: &'static str,
        pub args: &'static [&'static str],
        pub result: &'static str,
        pub kernel: &'static str,
    }

    /// jed's aggregates — every catalog.toml `[[aggregate]]` row at each argument type tuple, in
    /// catalog order — each naming its row's aggregate kernel, which the reserved tier registers
    /// once per process through the public registration a host makes
    /// (reserved_tier.rs, `ReservedTier::aggregate_entries`).
    pub const RESERVED_AGGREGATE_ROWS: &[ReservedAggregateRow] = &[
    #{rust_reserved_aggregates}
    ];
  RS
end

def ts_slot(s)
  poly = s[:polymorphic].empty? ? "" : ", polymorphic: \"#{s[:polymorphic]}\""
  "{ classes: [#{str_list(s[:classes])}], builtins: [#{str_list(s[:builtins])}]#{poly} }"
end

def ts_builtin_lit(b)
  list = b[:families] || b[:args]
  function = b[:kind] == "function" ? ", function: true" : ""
  "{ name: \"#{b[:name]}\", types: [#{str_list(list)}], families: #{!b[:families].nil?}#{function} }"
end

# ts_builtin is a kernel's builtin list as biome prints it: one line for a single entry that fits.
def ts_builtin(list)
  one = "    builtin: [#{list.map { |b| ts_builtin_lit(b) }.join(', ')}],"
  return one if list.length <= 1 && one.length <= 100

  (["    builtin: ["] + list.map { |b| ts_builtin_entry(b) } + ["    ],"]).join("\n")
end

# ts_builtin_entry is one entry of a multi-line builtin list, as biome prints it: one line when it
# fits, else one field per line.
def ts_builtin_entry(b)
  one = "      #{ts_builtin_lit(b)},"
  return one if one.length <= 100

  list = b[:families] || b[:args]
  ["      {", "        name: \"#{b[:name]}\",", "        types: [#{str_list(list)}],",
   "        families: #{!b[:families].nil?},", *(b[:kind] == "function" ? ["        function: true,"] : []),
   "      },"].join("\n")
end

def ts_codec_rows
  codecs.map do |c|
    ["  {",
     "    name: \"#{c[:name]}\",",
     "    builtin: \"#{c[:type]}\",",
     "    class: \"#{c[:class]}\",",
     "    param: #{c[:param]},",
     "    typmod: \"#{c[:typmod]}\",",
     "    sessionInput: #{c[:session_input]},",
     "    host: #{c[:host]},",
     "  },"].join("\n")
  end.join("\n")
end

def ts_hook_rows
  resolver_hooks.map do |h|
    # One line for the function names when it fits, else one name per line, as biome prints them.
    one = "    functions: [#{str_list(h[:functions])}],"
    functions = if one.length <= 100
                  [one]
                else
                  ["    functions: ["] + h[:functions].map { |f| "      \"#{f}\"," } + ["    ],"]
                end
    (["  {", "    name: \"#{h[:name]}\",", "    from: #{h[:from]},"] + functions +
      ["    rangeConstructors: #{h[:range_constructors]},", "  },"]).join("\n")
  end.join("\n")
end

# ts_reserved_functions is reserved_functions as TypeScript rows, as biome prints them: one line
# when it fits, else one field per line.
def ts_reserved_functions
  reserved_functions.map do |name, args, result, kernel, names, variadic, defaults|
    # A row with parameter names declares them (paramNames), so named notation reaches it; a VARIADIC
    # row its VARIADIC last parameter (variadic); a row with defaults their literals (defaults), each
    # read by its parameter's type at registration (reserved_functions.ts reservedDefault).
    extra = ""
    extra += ", paramNames: [#{str_list(names)}]" if names
    extra += ", variadic: true" if variadic
    extra += ", defaults: [#{defaults.map(&:dump).join(', ')}]" if defaults
    one = "  { name: \"#{name}\", args: [#{str_list(args)}], result: \"#{result}\", kernel: \"#{kernel}\"#{extra} },"
    next one if one.length <= 100

    ["  {", "    name: \"#{name}\",", ts_wrapped_list("args", args), "    result: \"#{result}\",",
     "    kernel: \"#{kernel}\",", *(names ? [ts_wrapped_list("paramNames", names)] : []),
     *(variadic ? ["    variadic: true,"] : []),
     *(defaults ? ["    defaults: [#{defaults.map(&:dump).join(', ')}],"] : []), "  },"].join("\n")
  end.join("\n")
end

# ts_columns is a set kernel's output columns as biome prints them: one per line (an array of several
# objects breaks).
def ts_columns(columns)
  (["    columns: ["] + columns.map { |cn, s| "      { name: \"#{cn}\", slot: #{ts_slot(s)} }," } +
    ["    ],"]).join("\n")
end

# ts_reserved_set_functions is reserved_set_functions as TypeScript rows, as biome prints them: one
# line when it fits, else one field per line; a TABLE registration's columns one per line.
def ts_reserved_set_functions
  reserved_set_functions.map do |name, args, result, columns, kernel, names, defaults|
    result = "record" unless columns.empty?
    extra = ""
    extra += ", paramNames: [#{str_list(names)}]" if names
    extra += ", defaults: [#{defaults.map(&:dump).join(', ')}]" if defaults
    one = "  { name: \"#{name}\", args: [#{str_list(args)}], result: \"#{result}\", kernel: \"#{kernel}\"#{extra} },"
    next one if one.length <= 100 && columns.empty?

    cols = if columns.empty?
             []
           else
             ["    columns: ["] + columns.map { |cn, s| "      { name: \"#{cn}\", type: \"#{s[:builtins].fetch(0)}\" }," } +
               ["    ],"]
           end
    ["  {", "    name: \"#{name}\",", ts_wrapped_list("args", args), "    result: \"#{result}\",",
     "    kernel: \"#{kernel}\",", *cols, *(names ? [ts_wrapped_list("paramNames", names)] : []),
     *(defaults ? ["    defaults: [#{defaults.map(&:dump).join(', ')}],"] : []), "  },"].join("\n")
  end.join("\n")
end

# ts_wrapped_list is a row's field holding a list of strings, as biome prints it inside a row broken
# one field per line: on one line when it fits, else one entry per line.
def ts_wrapped_list(field, list)
  one = "    #{field}: [#{str_list(list)}],"
  return one if one.length <= 100

  (["    #{field}: ["] + list.map { |x| "      \"#{x}\"," } + ["    ],"]).join("\n")
end

# ts_reserved_operators is reserved_operators as TypeScript rows, as biome prints them: one line
# when it fits, else one field per line.
def ts_reserved_operators
  reserved_operators.map do |symbol, kernel, left, right, result|
    one = "  { symbol: \"#{symbol}\", kernel: \"#{kernel}\", left: \"#{left}\", right: \"#{right}\", result: \"#{result}\" },"
    next one if one.length <= 100

    ["  {", "    symbol: \"#{symbol}\",", "    kernel: \"#{kernel}\",", "    left: \"#{left}\",",
     "    right: \"#{right}\",", "    result: \"#{result}\",", "  },"].join("\n")
  end.join("\n")
end

# ts_reserved_aggregates is reserved_aggregates as TypeScript rows, as biome prints them: one line
# when it fits, else one field per line.
def ts_reserved_aggregates
  reserved_aggregates.map do |name, args, result, kernel|
    one = "  { name: \"#{name}\", args: [#{str_list(args)}], result: \"#{result}\", kernel: \"#{kernel}\" },"
    next one if one.length <= 100

    ["  {", "    name: \"#{name}\",", "    args: [#{str_list(args)}],", "    result: \"#{result}\",",
     "    kernel: \"#{kernel}\",", "  },"].join("\n")
  end.join("\n")
end

def ts_file
  rows = kernels.map do |k|
    lines = ["  {", "    name: \"#{k[:name]}\","]
    # One line for a single slot, as biome prints it (an array of several objects breaks).
    one = "    args: [#{k[:args].map { |a| ts_slot(a) }.join(', ')}],"
    if k[:args].length <= 1 && one.length <= 100
      lines << one
    else
      lines << "    args: ["
      k[:args].each { |a| lines << "      #{ts_slot(a)}," }
      lines << "    ],"
    end
    lines += [
      "    result: #{ts_slot(k[:result])},",
      "    volatility: \"#{k[:volatility]}\",",
      "    strict: #{k[:strict]},",
      "    traps: #{k[:traps]},",
      "    preservesEquality: #{k[:preserves_equality]},",
      ts_wrapped_list("errors", k[:errors]),
      "    costUnit: \"#{k[:cost_unit]}\",",
      "    cost: #{k[:cost]},",
      "    resultByteUnit: \"#{k[:byte_unit]}\",",
      "    resultByteCost: #{k[:byte_cost]},",
      "    keepsInputs: #{k[:keeps_inputs]},",
      "    host: #{k[:host]},",
      *(k[:window] ? ["    window: true,", "    frameSensitive: #{k[:frame_sensitive]},"] : []),
      *(k[:aggregate] ? ["    aggregate: true,", "    directArgs: #{k[:direct_args]},"] : []),
      *(k[:hypothetical] ? ["    hypothetical: true,"] : []),
      *(k[:variadic] ? ["    variadic: true,"] : []),
      *(k[:set_returning] ? ["    setReturning: true,"] : []),
      *(k[:columns].empty? ? [] : [ts_columns(k[:columns])]),
      ts_builtin(k[:builtin]),
      "  },",
    ]
    lines.join("\n")
  end.join("\n")
  <<~TS
    // @generated by scripts/gen_kernels.rb — DO NOT EDIT.
    //
    #{comment('//').chomp}

    import type { LayoutClass } from "./layout_gen.js";

    // One slot of an engine kernel's contract: a host type meets it when its layout class is one of
    // `classes`; a built-in type when it is one of `builtins`.
    export interface EngineKernelSlot {
      readonly classes: readonly LayoutClass[];
      readonly builtins: readonly string[];
      // A polymorphic slot's PostgreSQL pseudo-type (anyarray, anyrange, …), bound by its call's
      // resolution; only an unoffered kernel has one.
      readonly polymorphic?: string;
    }

    // One engine kernel: its name, contract and declared facts.
    export interface EngineKernelRow {
      readonly name: string;
      readonly args: readonly EngineKernelSlot[];
      readonly result: EngineKernelSlot;
      readonly volatility: "immutable" | "stable" | "volatile";
      readonly strict: boolean;
      readonly traps: boolean;
      readonly preservesEquality: boolean;
      readonly errors: readonly string[];
      // The unit charged once per call, and its weight.
      readonly costUnit: string;
      readonly cost: number;
      // The unit charged per payload byte of the result ("" when none), and its weight.
      readonly resultByteUnit: string;
      readonly resultByteCost: number;
      // As an aggregate's transition, the state retains the row's arguments.
      readonly keepsInputs: boolean;
      // A registration may name the kernel (kernels.toml host); an unoffered kernel binds only the
      // catalog rows it implements.
      readonly host: boolean;
      // A window kernel (kernels.toml window), called once per partition row by the window stage,
      // and whether its value depends on the current row's frame; absent on any other kernel.
      readonly window?: boolean;
      readonly frameSensitive?: boolean;
      // An aggregate kernel (kernels.toml aggregate), the whole aggregate over a state the engine
      // keeps; absent on any other kernel.
      readonly aggregate?: boolean;
      // An aggregate kernel's direct-argument count (-1 unless ordered-set), whether it is
      // hypothetical-set and whether its direct and aggregated slots repeat (VARIADIC "any").
      readonly directArgs?: number;
      readonly hypothetical?: boolean;
      readonly variadic?: boolean;
      // A set-returning kernel (kernels.toml set_returning, PostgreSQL's proretset): a FROM-clause
      // row source whose rows are of its result type, or, with columns, of its output columns (OUT
      // parameters; result is then empty); absent on any other kernel.
      readonly setReturning?: boolean;
      readonly columns?: readonly EngineKernelColumn[];
      // The catalog rows the kernel implements, in kernels.toml order.
      readonly builtin: readonly EngineKernelBuiltin[];
    }

    // One output column of a set-returning kernel (kernels.toml columns): its name and the slot its
    // values meet.
    export interface EngineKernelColumn {
      readonly name: string;
      readonly slot: EngineKernelSlot;
    }

    // One catalog row an engine kernel implements (kernels.toml builtin): the row named name at the
    // argument types types, or, when families, the whole row whose argument families are types.
    export interface EngineKernelBuiltin {
      readonly name: string;
      readonly types: readonly string[];
      readonly families: boolean;
      // The entry names the function row of a name an operator row shares (kernels.toml kind =
      // "function"); absent otherwise.
      readonly function?: boolean;
    }

    // Every engine kernel, in kernels.toml order.
    export const ENGINE_KERNEL_ROWS: readonly EngineKernelRow[] = [
    #{rows}
    ];

    // One type codec (kernels.toml [[codec]]): its name, the built-in type it is the codec of, that
    // type's layout class and bytes(n) width, its typmod packing, whether its input reads the
    // session time zone, and whether a host type may name it.
    export interface EngineCodecRow {
      readonly name: string;
      readonly builtin: string;
      readonly class: LayoutClass;
      readonly param: number;
      readonly typmod: "none" | "length" | "decimal" | "precision" | "interval";
      readonly sessionInput: boolean;
      readonly host: boolean;
    }

    // Every type codec, in kernels.toml order.
    export const ENGINE_CODEC_ROWS: readonly EngineCodecRow[] = [
    #{ts_codec_rows}
    ];

    // One provisional resolver hook (kernels.toml [[resolver_hook]]): its name, whether it types a
    // set-returning call in FROM (else a call in an expression), the function names registered with
    // it, and whether it also serves the range constructors (every range type's name and alias).
    export interface ResolverHookRow {
      readonly name: string;
      readonly from: boolean;
      readonly functions: readonly string[];
      readonly rangeConstructors: boolean;
    }

    // Every resolver hook, in kernels.toml order.
    export const RESOLVER_HOOK_ROWS: readonly ResolverHookRow[] = [
    #{ts_hook_rows}
    ];

    // One of the reserved component's scalar function registrations (builtin-registration.md §7 step
    // 6c item 3): a catalog.toml function row an engine kernel implements, as the public registration
    // naming that kernel spells it — its name, argument types (a family slot family:F), result (a
    // type, or promoted) and kernel.
    export interface ReservedFunctionRow {
      readonly name: string;
      readonly args: readonly string[];
      readonly result: string;
      readonly kernel: string;
      // The row's parameter names (catalog.toml arg_names), which the registration declares so named
      // notation reaches it; absent when it has none.
      readonly paramNames?: readonly string[];
      // The row is VARIADIC (catalog.toml variadic): its last parameter takes a spread or the VARIADIC
      // keyword's array; absent otherwise.
      readonly variadic?: boolean;
      // The trailing parameters' DEFAULT literals (catalog.toml arg_defaults: an integer, true / false
      // or a 'quoted' string), each read by its parameter's type; absent when it has none.
      readonly defaults?: readonly string[];
    }

    // The reserved component's scalar function registrations, in catalog order (registered once per
    // process by reserved_functions.ts registerReservedFunctions).
    export const RESERVED_FUNCTION_ROWS: readonly ReservedFunctionRow[] = [
    #{ts_reserved_functions}
    ];

    // One of the reserved component's set-returning registrations (builtin-registration.md §7 step 6c
    // item 4): a catalog.toml [[set_returning]] row a set kernel implements, as the public SETOF or
    // TABLE registration naming that kernel spells it — its name, argument types (a family slot
    // family:F), result (the SETOF type, or record for a TABLE registration) and kernel.
    export interface ReservedSetFunctionRow {
      readonly name: string;
      readonly args: readonly string[];
      readonly result: string;
      readonly kernel: string;
      // A TABLE registration's output columns (the kernel's columns: json_each's key and value),
      // each a name and a type; absent for a SETOF one.
      readonly columns?: readonly { readonly name: string; readonly type: string }[];
      // The row's parameter names (catalog.toml arg_names); absent when it has none.
      readonly paramNames?: readonly string[];
      // The trailing parameters' DEFAULT literals (catalog.toml arg_defaults), each read by its
      // parameter's type; absent when it has none.
      readonly defaults?: readonly string[];
    }

    // The reserved component's set-returning registrations, one per catalog.toml [[set_returning]]
    // row a set kernel implements, in catalog order (registered once per process by
    // reserved_set_functions.ts registerReservedSetFunctions).
    export const RESERVED_SET_FUNCTION_ROWS: readonly ReservedSetFunctionRow[] = [
    #{ts_reserved_set_functions}
    ];

    // One of the reserved component's operator registrations (builtin-registration.md §7 step 6c
    // item 3): symbol over (left, right) — left "" for a prefix operator — computed by the function
    // of kernel's name at those types, returning result (a type or a polymorphic pseudo-type).
    export interface ReservedOperatorRow {
      readonly symbol: string;
      readonly kernel: string;
      readonly left: string;
      readonly right: string;
      readonly result: string;
    }

    // jed's operators — every catalog.toml operator row with a symbol, one row per type tuple it runs
    // at, in catalog order — each naming its row's kernel (registered once per process by
    // reserved_operators.ts registerReservedOperators through the public registrations a host makes).
    export const RESERVED_OPERATOR_ROWS: readonly ReservedOperatorRow[] = [
    #{ts_reserved_operators}
    ];

    // One of the reserved component's aggregate registrations (builtin-registration.md §7 step 6c
    // item 3): a catalog.toml [[aggregate]] row at one argument type tuple, as the public registration
    // naming its aggregate kernel spells it — its name, argument types, result and kernel.
    export interface ReservedAggregateRow {
      readonly name: string;
      readonly args: readonly string[];
      readonly result: string;
      readonly kernel: string;
    }

    // jed's aggregates — every catalog.toml [[aggregate]] row at each argument type tuple, in catalog
    // order — each naming its row's aggregate kernel (registered once per process by
    // reserved_aggregates.ts registerReservedAggregates through the public registration a host makes).
    export const RESERVED_AGGREGATE_ROWS: readonly ReservedAggregateRow[] = [
    #{ts_reserved_aggregates}
    ];
  TS
end

def main
  check = ARGV.include?("--check")
  stale = []
  TARGETS.each do |rel, builder, target_core|
    @core = target_core
    path = File.join(REPO, rel)
    content = send(builder)
    if check
      current = File.exist?(path) ? File.read(path) : nil
      stale << rel unless current == content
    else
      File.write(path, content)
      puts "wrote #{rel}"
    end
  end
  return if stale.empty?

  fail!("stale generated kernel files (run `mise run codegen`): #{stale.join(', ')}")
end

main
