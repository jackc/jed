# frozen_string_literal: true

module JedNative
  # Specialize one primitive aggregate inside the existing grouping executor.
  # Each row is reduced before the next is read, as in the evaluator, so an
  # overflow over the first rows precedes the input error of a later one.
  # The generated method owns only its immutable scalar pool, never a group,
  # engine, resolved expression, or parameter binding.
  class CompiledAggregate < CompiledExpression
    class Kernel < CompiledExpression::Kernel; end

    class Program < CompiledExpression::Program
      def materialize
        materialize_with(Kernel, '(jed compiled aggregate)')
      end
    end

    def self.prepare(expression, types: {}, text: true)
      new(types, text: text).prepare(expression)
    rescue Unsupported
      nil
    end

    def self.build(expression, types: {}, text: true)
      prepare(expression, types: types, text: text)&.materialize
    end

    def prepare(expression)
      raise Unsupported unless expression.is_a?(Expression) && expression.kind == :call &&
                               expression.args.is_a?(Array) && expression.args.length == 1 &&
                               !@types.key?(expression.type) &&
                               !expression.instance_variable_get(:@native_collation)
      extra = expression.extra || {}
      raise Unsupported unless extra.is_a?(Hash)
      raise Unsupported if extra[:distinct] || extra[:within_group] || extra[:over] || extra[:window_id] ||
                           !(extra[:aggregate_order] || []).empty? || !(extra[:order_by] || []).empty?
      argument = expression.args.first
      raise Unsupported unless argument.is_a?(Expression) && !@types.key?(argument.type) &&
                               !argument.instance_variable_get(:@native_collation)
      name = expression.value
      case name
      when 'count', 'count_star'
        raise Unsupported unless expression.type == 'i64' &&
                                 (primitive?(argument) || name == 'count' && argument.kind == :star)
      when 'sum'
        raise Unsupported unless expression.type == 'i64' && %w[i16 i32].include?(argument.type)
      when 'min', 'max'
        raise Unsupported unless (integer?(argument.type) || argument.type == 'boolean') && expression.type == argument.type
      when 'bool_and', 'bool_or', 'every'
        raise Unsupported unless expression.type == 'boolean' && argument.type == 'boolean'
      when 'bit_and', 'bit_or', 'bit_xor'
        raise Unsupported unless integer?(argument.type) && expression.type == argument.type
      else
        raise Unsupported
      end
      filter = extra[:filter_expr]
      raise Unsupported if filter && (!filter.is_a?(Expression) || !boolean?(filter.type))

      # Reserve a node for the aggregate itself; children use the same emitter
      # and limits as the scalar tier. All names below select fixed templates.
      @node_count = 1
      line('def call(engine, group, params)')
      @indent += 1
      line('pool = @pool')
      counting = name.start_with?('count')
      line(counting ? 'result = 0' : 'result = nil')
      line('index = 0')
      line('while index < group.length')
      @indent += 1
      line('row = group[index]')
      line('index += 1')
      if filter
        accepted = emit(filter, 1)
        line("next unless #{accepted} == true")
      end
      charge_checked
      if argument.kind == :star
        raise Unsupported if @node_count >= MAX_NODES
        @node_count += 1
        line('result += 1')
      else
        value = emit(argument, 1)
        if counting
          line("result += 1 unless #{value}.nil?")
        else
          emit_reduction(name, argument.type, value)
        end
      end
      @indent -= 1
      line('end')

      line('result')
      @indent -= 1
      line('end')
      Program.new(@lines.join, @node_count, @pool)
    end

    private

    def primitive?(argument)
      integer?(argument.type) || argument.type == 'boolean' ||
        %w[unknown null].include?(argument.type) && argument.kind == :literal && argument.value.nil?
    end

    def emit_reduction(name, type, value)
      line("next if #{value}.nil?")
      if name == 'sum'
        line("result = (result || 0) + #{value}")
        return checked_integer('result', 'i64')
      end
      reduced = case name
                when 'min', 'max'
                  if type == 'boolean' then name == 'min' ? "result && #{value}" : "result || #{value}"
                  else "#{value} #{name == 'min' ? '<' : '>'} result ? #{value} : result"
                  end
                when 'bool_and', 'every' then "result && #{value}"
                when 'bool_or' then "result || #{value}"
                when 'bit_and' then "result & #{value}"
                when 'bit_or' then "result | #{value}"
                when 'bit_xor' then "result ^ #{value}"
                end
      line("result = result.nil? ? #{value} : #{reduced}")
    end
  end
end
