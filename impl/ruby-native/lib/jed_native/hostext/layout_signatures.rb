# frozen_string_literal: true

module JedNative
  module HostExt
    module Layouts
      module_function

      def register_signatures(env)
        add = lambda do |name, args, result, **opts, &fn|
          env = env.register_signature(name, args: args, returns: result, component_id: component_of(name, args), **opts, &fn)
        end
        add.call('fam_double', %w[family:integer], 'same_as_input') { |v| v.first * 2 }
        add.call('fam_double', %w[i32], 'text') { |v| "exact #{v.first}" }
        add.call('fam_max', %w[family:integer family:integer], 'promoted') { |v| v.max }
        add.call('same', %w[anyelement], 'anyelement') { |v| v.first }
        add.call('first_elem', %w[anyarray], 'anyelement') { |v| v.first.first }
        add.call('pick', %w[anycompatible anycompatible], 'anycompatible') { |v| v.first }
        add.call('append_to', %w[anycompatiblearray anycompatible], 'anycompatiblearray') do |v, types|
          ArrayValue.new(v.first.to_a + [v.last], element_type: types.last)
        end
        add.call('range_lo', %w[anyrange], 'anyelement') { |v| v.first.lower unless v.first.empty }
        add.call('enum_text', %w[anyenum], 'text') { |v| v.first.label }
        add.call('enum_first', %w[anyenum anyenum], 'anyenum') { |v| v.first }
        add.call('arr_total', %w[i64[]], 'i64') { |v| v.first.compact.sum }
        add.call('span_len', %w[i64range], 'i64') { |v| r = v.first; r.upper - r.lower if !r.empty && r.lower && r.upper }
        add.call('words', %w[text], 'text[]') { |v| ArrayValue.new(v.first.scan(/[^[:space:]]+/), element_type: 'text') }
        add.call('greet', %w[text text text], 'text', names: %w[name greeting punct], defaults: %w[hello !]) do |v|
          "#{v[1]}, #{v[0]}#{v[2]}"
        end
        add.call('span_days', %w[i32 i32], 'i64', names: %w[weeks days], defaults: [0, 0]) { |v| 7 * v[0] + v[1] }
        add.call('dflt', %w[i64], 'text') { 'one' }
        add.call('dflt', %w[i64 i64], 'text', defaults: [10]) { |v| "two #{v[1]}" }
        add.call('total', %w[i64[]], 'i64', variadic: true) { |v| v.first.compact.sum }
        add.call('joined', %w[text anyarray], 'text', names: %w[sep items], variadic: true) do |v|
          v[1].compact.map { |item| Types.format(item, v[1].element_type) }.join(v[0])
        end
        add.call('first_of', %w[anycompatiblearray], 'anycompatible', variadic: true) { |v| v.first.first }
        add.call('one_or_many', %w[i64], 'text') { 'one' }
        add.call('one_or_many', %w[i64[]], 'text', variadic: true) { |v| "many #{v.first.length}" }
        add.call('describe', %w[anyelement], 'text', strict: false) { |_, _, descriptions| descriptions.first }
        add.call('any_type', %w[any], 'text', strict: false) { |_, types| types.first }
        add.call('zero_of', %w[anyelement], 'anyelement', strict: false) do |_, types|
          case types.first
          when 'i16', 'i32', 'i64' then 0
          when 'f32', 'f64' then 0.0
          when 'decimal' then Decimal.new(0)
          when 'boolean' then false
          when 'text' then ''
          end
        end
        add.call('join_any', %w[text any], 'text', strict: false, variadic: true) do |v, types, _, explicit|
          next if v.first.nil?
          values = explicit ? v[1].to_a : v.drop(1)
          values.each_with_index.map do |item, i|
            type = explicit ? types[1].delete_suffix('[]') : types[i + 1]
            "#{item.nil? ? 'NULL' : Types.format(item, type)}::#{type}"
          end.join(v.first)
        end
        prepare = lambda do |engine, text|
          engine.charge_checked(10)
          parts = text.split('|', -1)
          raise Error.new('2201B', 'empty alternative') if parts.empty? || parts.any?(&:empty?)
          parts
        end
        add.call('matches', %w[text text], 'boolean', prepare: prepare) do |v, _, _, _, parts|
          parts.any? { |pattern| v.first.include?(pattern) }
        end
        env
      end
    end
  end
end
