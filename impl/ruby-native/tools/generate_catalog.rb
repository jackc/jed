#!/usr/bin/env ruby
# frozen_string_literal: true
# Only shared mechanical metadata is generated; every Ruby kernel is handwritten.
require_relative '../../../scripts/lib/bundle_setup'
require 'toml-rb'
require_relative '../../../spec/functions/arg_coercions'
root = File.expand_path('../../..', __dir__)
catalog = TomlRB.load_file(File.join(root, 'spec/functions/catalog.toml'))
functions = catalog.fetch('operator').select { |entry| entry['kind'] == 'function' }.group_by { |entry| entry.fetch('name') }
lines = ["# frozen_string_literal: true", "# Generated from spec/functions/catalog.toml by tools/generate_catalog.rb.", "module JedNative", "  module FunctionCatalog", "    SIGNATURES = {"]
functions.each do |name, entries|
  values = entries.map do |entry|
    [entry.fetch('arg_families'), entry.fetch('result'), entry.fetch('arg_resolution') == 'promote', !!entry['variadic'], entry.fetch('arg_defaults', []).length]
  end
  lines << "      #{name.inspect} => #{values.inspect},"
end
lines.concat(["    }.freeze", "", "    # Keep overload metadata: immutable and stable overloads may share a name.", "    VOLATILITY = {"])
functions.each do |name, entries|
  values = entries.map { |entry| [entry.fetch('arg_families'), entry.fetch('volatility')] }
  lines << "      #{name.inspect} => #{values.inspect},"
end
sets = catalog.fetch('set_returning').map { |row| row.fetch('name') } | catalog.fetch('hand_resolved_set_returning')
lines.concat(["    }.freeze", "", "    SET_RETURNING = #{sets.sort.inspect}.freeze", "",
              "    # Functions with no signature row: each is resolved by its own code.",
              "    HAND_RESOLVED = #{catalog.fetch('hand_resolved_functions').inspect}.freeze", "", "    # The kind of every built-in name that is not a scalar function's.",
              "    ROUTINE_KINDS = {"])
kinds = catalog.fetch('window').to_h { |row| [row.fetch('name'), 'window'] }
# count_star is the row of COUNT(*), not a name.
catalog.fetch('aggregate').each { |row| kinds[row.fetch('name')] = 'aggregate' unless row.fetch('name') == 'count_star' }
%w[json_object_agg jsonb_object_agg].each { |name| kinds[name] = 'aggregate' }
%w[mode percentile_cont percentile_disc].each { |name| kinds[name] = 'ordered-set aggregate' }
sets.each { |name| kinds[name] = 'set-returning' }
kinds.sort.each { |name, kind| lines << "      #{name.inspect} => #{kind.inspect}," }
lines.concat(["    }.freeze", "", "    ARGUMENTS = {"])
functions.each do |name, entries|
  named = entries.select { |entry| entry['arg_names'] }
  next if named.empty?
  values = named.map { |entry| [entry.fetch('arg_names'), entry.fetch('arg_families'), entry.fetch('arg_defaults', [])] }
  lines << "      #{name.inspect} => #{values.inspect},"
end
# functions.md §15: both facts belong to the name, whichever overload is called.
safe_functions = functions.select { |_, entries| entries.all? { |entry| entry['traps'] == false } }
lossy_functions = safe_functions.reject { |_, entries| entries.all? { |entry| entry['preserves_equality'] } }
lines.concat(["    }.freeze", "", "    # Functions that raise no error, and those of them whose equal arguments can give unequal results.",
              "    SAFE_FUNCTIONS = #{safe_functions.keys.inspect}.freeze", "    EQUALITY_LOSSY_FUNCTIONS = #{lossy_functions.keys.inspect}.freeze"])
casts = TomlRB.load_file(File.join(root, 'spec/types/casts.toml')).fetch('cast')
safe_casts = casts.select { |entry| entry['traps'] == false }.map { |entry| entry.values_at('from', 'to') }
lossy_casts = casts.select { |entry| entry['preserves_equality'] == false }.map { |entry| entry.values_at('from', 'to') }
scalars = TomlRB.load_file(File.join(root, 'spec/types/scalars.toml')).fetch('type')
kernels = TomlRB.load_file(File.join(root, 'spec/functions/kernels.toml')).fetch('kernel')
kernel_slots = scalars.select { |s| %w[integer float decimal boolean interval].include?(s['family']) }
                      .to_h { |s| [s.fetch('id'), s.fetch('class')] }
opclasses = scalars.filter_map { |entry| [entry.fetch('id'), entry['btree_opclass']] if entry['btree_opclass'] }.to_h
operators = catalog.fetch('operator').select { |entry| entry['symbol'] && entry['kind'] != 'function' }.group_by { |entry| entry.fetch('symbol') }
operators.transform_values! { |rows| rows.map { |entry| entry.fetch('arg_families') } }
coercions = ArgCoercions.rows(File.join(root, 'spec'))
coercions = coercions.to_h { |entry| [entry.values_at('from', 'to'), entry.fetch('cost')] }
lines.concat(["    KERNEL_CLASSES = #{kernel_slots.inspect}.freeze", "    KERNELS = {"])
kernels.each do |kernel|
  facts = kernel.slice('args', 'result', 'volatility', 'strict', 'traps', 'cost')
  facts['preserves_equality'] = true if kernel['preserves_equality']
  facts['keeps_inputs'] = true if kernel['keeps_inputs']
  facts['aggregate'] = true if kernel['aggregate']
  facts['reserved'] = true if kernel['host'] == false
  builtin = kernel.dig('builtin', 0, 'name')
  facts['builtin'] = builtin if builtin
  lines << "      #{kernel.fetch('name').inspect} => #{facts.inspect},"
end
lines.concat(["    }.freeze", "    OVERLOADABLE_OPERATORS = #{catalog.fetch('overloadable_operators').inspect}.freeze",
              "    HOST_PREDICATE_OPERATORS = #{catalog.fetch('host_predicate_operators').inspect}.freeze", "    # The operand slots of each operator symbol's rows.", "    OPERATOR_SLOTS = #{operators.inspect}.freeze", "    # Implicit and literal argument-coercion costs (arg-coercion.md §3).", "    ARG_COERCIONS = #{coercions.inspect}.freeze", "    SAFE_CASTS = #{safe_casts.inspect}.freeze", "    # Casts whose equal sources can give unequal results (casts.toml preserves_equality = false).", "    EQUALITY_LOSSY_CASTS = #{lossy_casts.inspect}.freeze", "    CAST_MODES = #{casts.to_h { |entry| [entry.values_at('from', 'to'), entry.fetch('mode')] }.inspect}.freeze", "    BTREE_OPCLASSES = #{opclasses.inspect}.freeze", "  end", "end", ""])
File.write(File.join(root, 'impl/ruby-native/lib/jed_native/function_catalog.rb'), lines.join("\n"))
formatting = TomlRB.load_file(File.join(root, 'spec/types/formatting.toml'))
lines = ["# frozen_string_literal: true", "# Generated from spec/types/formatting.toml; processors are handwritten.", "module JedNative", "  module FormattingTables"]
%w[num dch suffixes words].each { |name| lines << "    #{name.upcase} = #{formatting.fetch(name).inspect}.freeze" }
lines.concat(["  end", "end", ""])
File.write(File.join(root, 'impl/ruby-native/lib/jed_native/formatting_tables.rb'), lines.join("\n"))
units = TomlRB.load_file(File.join(root, 'spec/types/datetime_units.toml'))
lines = ["# frozen_string_literal: true", "# Generated from spec/types/datetime_units.toml; processors are handwritten.", "module JedNative", "  module DateTimeUnits", "    TOKEN_MAX_LEN = #{units.fetch('token_max_len')}"]
%w[delta date].each { |name| lines << "    #{name.upcase} = #{units.fetch(name).to_h { |entry| [entry.fetch('token'), entry.values_at('type', 'value')] }.inspect}.freeze" }
lines << "    INTERVAL_QUALIFIERS = #{units.fetch('interval_qualifier').to_h { |entry| [entry.fetch('name'), [entry.fetch('least'), !!entry['mm_ss']]] }.inspect}.freeze"
lines << "    INTERVAL_QUALIFIER_CODES = #{units.fetch('interval_qualifier').to_h { |entry| [entry.fetch('name'), entry.fetch('code')] }.inspect}.freeze"
lines.concat(["  end", "end", ""])
File.write(File.join(root, 'impl/ruby-native/lib/jed_native/datetime_units.rb'), lines.join("\n"))
