# frozen_string_literal: true

module JedNative
  # Statement-level bpchar rules (spec/design/bpchar.md §3, §5): assignment pads or traps, a
  # text/bpchar pair meets through an implicit conversion node.
  module BpcharEngine
    def assign(value, column, source = nil)
      return super unless column[:type] == 'bpchar'

      source_type = source&.type || Types.infer(value)
      if %w[text bpchar unknown].include?(source_type)
        value = Bpchar.new(value) if value.is_a?(String)
        source = nil
      end
      mod = column[:type_mod] || column[:typmod]
      result = super(value, column.merge(type_mod: nil, typmod: nil), source)
      return nil if result.nil?

      Types.bpchar_assign(Types.cast(result, 'bpchar'), mod.is_a?(Hash) ? mod[:precision] : Array(mod).first, column[:name])
    end

    COMPARE_OPS = (Resolution::COMPARISONS + ['is distinct from', 'is not distinct from']).freeze
    MATCH_OPS = ['like', 'ilike', 'not like', 'not ilike', 'similar to', 'not similar to', '~', '~*', '!~', '!~*'].freeze

    def compile(node, columns)
      if node[:kind] == :bpchar_in_item
        # an IN-list element read as the bpchar subject's type (bpchar.md §5)
        item = compile(node[:expr], columns)
        return item unless item.type == 'text' && !bpchar_literal?(item)

        return Expression.new(kind: :cast, type: 'bpchar', args: [item])
      end
      if node[:kind] == :cast && node[:type_mod] && Types.normalize(node[:type].to_s).delete_suffix('[]') == 'bpchar'
        validate_type('bpchar', node[:type_mod])
      end
      if node[:kind] == :in && !node[:query] && (node[:values] || node[:list])
        subject = node[:expr] || node[:left]
        if subject.is_a?(Hash) && compile(subject, columns).type == 'bpchar'
          key = node[:values] ? :values : :list
          node = node.merge(key => node[key].map { |item| { kind: :bpchar_in_item, expr: item } })
        end
      end
      expression = super
      return expression if !expression.is_a?(Expression) || node[:kind] == :resolved_expression

      case expression.kind
      when :binary then bpchar_binary(expression)
      when :in then bpchar_in(expression)
      when :quantified, :width_bucket_array
        # a bare ARRAY of string literals reads as the bpchar operand's type (array-functions.md
        # §11.5 item 15); any other text array compares with it as text (bpchar.md §5)
        left, right = expression.args
        written = node[:kind] == :quantified ? node[:right] : node[:args].last
        if left.type == 'bpchar' && written[:kind] == :array && right.kind == :array && !right.args.empty? && right.args.all? { |arg| site_bare_literal?(arg) }
          expression.args = [left, Expression.new(kind: :cast, type: 'bpchar[]', args: [right])]
        end
      when :call
        if expression.value == 'nullif'
          bpchar_nullif(expression)
        elsif %w[coalesce greatest least].include?(expression.value) && !expression.extra&.dig(:over)
          bpchar_unify(expression, expression.args) { |args| expression.args = args }
        elsif %w[timezone date_trunc].include?(expression.value)
          expression.args = expression.args.map { |arg| arg.type == 'bpchar' ? bpchar_to_text(arg) : arg }
        end
      when :case
        operand, branches, fallback = expression.args
        # CASE considers its ELSE result first (bpchar.md §5)
        inputs = [fallback] + branches.map(&:last)
        bpchar_unify(expression, inputs) do |args|
          expression.args = [operand, branches.each_with_index.map { |(condition, _), index| [condition, args[index + 1]] }, args[0]]
        end
      when :array
        bpchar_unify(expression, expression.args, array: true) { |args| expression.args = args }
      when :cast
        # A scalar reaches bpchar through its text rendering (bpchar.md §6).
        source = expression.args.first
        if expression.type == 'bpchar' && !%w[text bpchar unknown null].include?(source.type) && !source.type.end_with?('[]')
          expression.args = [Expression.new(kind: :cast, type: 'text', args: [source])]
        end
      end
      expression
    end

    # A set operation or VALUES column's common type is its first non-literal input's: a string
    # literal facing a bpchar input reads as bpchar (bpchar.md §5).
    def select_set(stmt)
      super(bpchar_set_literals(stmt))
    end

    def select_values(stmt, **options)
      super(bpchar_values_literals(stmt), **options)
    end

    private

    def bpchar_literal_node?(node)
      Types.untyped_string?(node)
    end

    def bpchar_literal_cast(node) = SourcePosition.keep(node, { kind: :cast, expr: node, type: 'bpchar', type_mod: nil })

    def bpchar_set_literals(stmt)
      left, right = stmt[:left], stmt[:right]
      return stmt unless left.is_a?(Hash) && right.is_a?(Hash)

      sides = [left, right].map { |side| side[:kind] == :select && side[:columns] ? side[:columns] : nil }
      return stmt unless sides.any? { |columns| columns&.any? { |column| bpchar_literal_node?(column[:expr]) } }

      types = [left, right].map do |side|
        view_query_columns(side).map { |column| column[:type] }
      rescue Error
        nil
      end
      return stmt if types.any?(&:nil?)

      rewritten = [left, right].each_with_index.map do |side, index|
        columns = sides[index]
        next side unless columns

        other = types[1 - index]
        changed = columns.each_with_index.map do |column, position|
          next column unless bpchar_literal_node?(column[:expr]) && other[position] == 'bpchar'

          column.merge(expr: bpchar_literal_cast(column[:expr]))
        end
        changed == columns ? side : side.merge(columns: changed)
      end
      rewritten == [left, right] ? stmt : stmt.merge(left: rewritten[0], right: rewritten[1])
    end

    def bpchar_values_literals(stmt)
      rows = stmt[:rows]
      return stmt unless rows.is_a?(Array) && rows.length > 1 && rows.all? { |row| row.is_a?(Array) }

      width = rows.first.length
      targets = (0...width).map do |index|
        next nil unless rows.any? { |row| bpchar_literal_node?(row[index]) }

        first = rows.map { |row| row[index] }.find { |cell| cell.is_a?(Hash) && !bpchar_literal_node?(cell) && !(cell[:kind] == :literal && cell[:value].nil?) }
        next nil unless first

        type = begin
          compile(first, []).type
        rescue Error
          nil
        end
        type == 'bpchar'
      end
      return stmt unless targets.any?

      stmt.merge(rows: rows.map do |row|
        row.each_with_index.map { |cell, index| targets[index] && bpchar_literal_node?(cell) ? bpchar_literal_cast(cell) : cell }
      end)
    end

    def bpchar_literal?(expression)
      expression.kind == :literal && expression.extra.is_a?(Hash) && expression.extra[:untyped] && expression.value.is_a?(String)
    end

    def bpchar_to_text(expression) = Expression.new(kind: :cast, type: 'text', args: [expression])

    def bpchar_adapt_literal(expression)
      expression.value = Bpchar.new(expression.value)
      expression.type = 'bpchar'
      expression
    end

    def bpchar_binary(expression)
      left, right = expression.args
      return unless left.is_a?(Expression) && right.is_a?(Expression)

      types = [left.type, right.type]
      return unless types.include?('bpchar')

      op = expression.value
      if COMPARE_OPS.include?(op)
        expression.args = [[left, right], [right, left]].map do |side, other|
          other.type == 'bpchar' && bpchar_literal?(side) ? bpchar_adapt_literal(side) : side
        end
        left, right = expression.args
        if [left.type, right.type].sort == %w[bpchar text]
          expression.args = expression.args.map { |side| side.type == 'bpchar' ? bpchar_to_text(side) : side }
        end
      elsif MATCH_OPS.include?(op)
        # the subject keeps its padding (bpcharlike); a bpchar pattern is stripped
        expression.args = [left.type == 'bpchar' ? Expression.new(kind: :cast, type: 'bpchar', args: [left]) : left,
                           right.type == 'bpchar' ? bpchar_to_text(right) : right]
      end
    end

    def bpchar_in(expression)
      subject, *items = expression.args
      return unless subject.is_a?(Expression) && items.all? { |item| item.is_a?(Expression) }
      return unless ([subject] + items).any? { |item| item.type == 'bpchar' }

      if subject.type == 'bpchar'
        items = items.map do |item|
          if bpchar_literal?(item) then bpchar_adapt_literal(item)
          elsif item.type == 'text' then Expression.new(kind: :cast, type: 'bpchar', args: [item])
          else item
          end
        end
      elsif subject.type == 'text'
        items = items.map { |item| item.type == 'bpchar' ? bpchar_to_text(item) : item }
      end
      expression.args = [subject] + items
    end

    # NULLIF compares as `=` does and returns its first argument unchanged.
    def bpchar_nullif(expression)
      left, right = expression.args
      return unless [left.type, right.type].include?('bpchar')

      bpchar_adapt_literal(left) if bpchar_literal?(left)
      bpchar_adapt_literal(right) if bpchar_literal?(right)
      expression.type = left.type
    end

    # The common type of bpchar and text inputs is the first non-literal input's (bpchar.md §5).
    def bpchar_unify(expression, inputs, array: false)
      return unless inputs.all? { |input| input.is_a?(Expression) }
      types = inputs.map(&:type)
      return unless types.include?('bpchar') && types.all? { |type| %w[bpchar text unknown null].include?(type) }

      first = inputs.find { |input| !bpchar_literal?(input) && %w[bpchar text].include?(input.type) }
      target = first ? first.type : 'bpchar'
      converted = inputs.map do |input|
        if bpchar_literal?(input)
          target == 'bpchar' ? bpchar_adapt_literal(input) : input
        elsif input.type == target || !%w[bpchar text].include?(input.type)
          input
        elsif target == 'bpchar' && input.kind == :literal && input.value
          bpchar_adapt_literal(input)
        else
          Expression.new(kind: :cast, type: target, args: [input])
        end
      end
      yield converted
      expression.type = array ? "#{target}[]" : target
    end
  end
  Engine.prepend(BpcharEngine)
end
