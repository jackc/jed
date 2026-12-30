# frozen_string_literal: true

module JedNative
  module HostExt
    module Layouts
      module_function

      # The functions of extensibility.md §4.2.6–4.2.8: families, polymorphic slots, call notation and
      # prepare hooks.
      def register_signatures(env)
        add = lambda do |name, args, result, **options, &kernel|
          env = env.register_function(name: name, args: args, returns: result, component_id: component_of(name, args),
                                      volatility: :immutable, cross_core: true, **options, &kernel)
        end
        add.call('fam_double', %w[family:integer], 'same_as_input') { |v| v * 2 }
        add.call('fam_double', %w[i32], 'text') { |v| "exact #{v}" }
        add.call('fam_max', %w[family:integer family:integer], 'promoted') { |a, b| [a, b].max }
        add.call('same', %w[anyelement], 'anyelement') { |v| v }
        add.call('first_elem', %w[anyarray], 'anyelement') { |array| array.first }
        add.call('pick', %w[anycompatible anycompatible], 'anycompatible') { |a, _| a }
        add.call('append_to', %w[anycompatiblearray anycompatible], 'anycompatiblearray', context: true) do |ctx, array, value|
          ArrayValue.new(array.to_a + [value], element_type: ctx.argument_type(1))
        end
        add.call('range_lo', %w[anyrange], 'anyelement') { |range| range.lower unless range.empty }
        add.call('enum_text', %w[anyenum], 'text') { |v| v.label }
        add.call('enum_first', %w[anyenum anyenum], 'anyenum') { |a, _| a }
        add.call('arr_total', %w[i64[]], 'i64') { |array| array.compact.sum }
        add.call('span_len', %w[int8range], 'i64') { |r| r.upper - r.lower if !r.empty && r.lower && r.upper }
        add.call('words', %w[text], 'text[]') { |text| ArrayValue.new(text.scan(/[^[:space:]]+/), element_type: 'text') }
        add.call('greet', %w[text text text], 'text', names: %w[name greeting punct], defaults: %w[hello !]) do |name, greeting, punct|
          "#{greeting}, #{name}#{punct}"
        end
        add.call('span_days', %w[i32 i32], 'i64', names: %w[weeks days], defaults: [0, 0]) { |weeks, days| 7 * weeks + days }
        add.call('dflt', %w[i64], 'text') { |_| 'one' }
        add.call('dflt', %w[i64 i64], 'text', defaults: [10]) { |_, b| "two #{b}" }
        add.call('total', %w[i64[]], 'i64', variadic: true) { |array| array.compact.sum }
        add.call('joined', %w[text anyarray], 'text', names: %w[sep items], variadic: true) do |separator, items|
          items.compact.map { |item| Types.format(item, items.element_type) }.join(separator)
        end
        add.call('first_of', %w[anycompatiblearray], 'anycompatible', variadic: true) { |array| array.first }
        add.call('one_or_many', %w[i64], 'text') { |_| 'one' }
        add.call('one_or_many', %w[i64[]], 'text', variadic: true) { |array| "many #{array.length}" }
        add.call('describe', %w[anyelement], 'text', strict: false, context: true) { |ctx, _| describe_type(ctx.argument_info(0)) }
        add.call('any_type', %w[any], 'text', strict: false, context: true) { |ctx, _| ctx.argument_type(0) }
        add.call('zero_of', %w[anyelement], 'anyelement', strict: false, context: true) { |ctx, _| zero_value(ctx.result_type) }
        add.call('join_any', %w[text any], 'text', names: ['sep', ''], strict: false, variadic: true, context: true) do |ctx, separator, *values|
          next if separator.nil?
          values = values.first.to_a if ctx.variadic?
          values.each_with_index.map do |item, index|
            type = ctx.variadic? ? ctx.argument_type(1).delete_suffix('[]') : ctx.argument_type(index + 1)
            "#{item.nil? ? 'NULL' : Types.format(item, type)}::#{type}"
          end.join(separator)
        end
        add.call('matches', %w[text text], 'boolean', context: true, prepare: method(:prepare_alternatives)) do |ctx, text, pattern|
          (ctx.prepared || split_alternatives(ctx, pattern)).any? { |alternative| text.include?(alternative) }
        end
        env
      end

      def describe_type(info)
        return "#{info.name}<#{describe_type(info.element)}>" if info.element
        return "#{info.name}{#{info.labels.join(',')}}" if info.labels
        return "#{info.name}@#{info.component_id}" if info.component_id
        return "#{info.name}(#{info.fields.map { |field| "#{field.first} #{describe_type(field.last)}" }.join(', ')})" if info.fields
        info.name
      end

      def zero_value(type)
        case type
        when 'i16', 'i32', 'i64' then 0
        when 'f32', 'f64' then 0.0
        when 'boolean' then false
        when 'text' then ''
        end
      end

      def prepare_alternatives(ctx)
        pattern, constant = ctx.constant(1)
        split_alternatives(ctx, pattern) if constant && pattern
      end

      def split_alternatives(ctx, pattern)
        ctx.charge(10)
        parts = pattern.split('|', -1)
        raise Error.new('2201B', 'empty alternative') if parts.empty? || parts.any?(&:empty?)
        parts
      end
    end
  end
end
