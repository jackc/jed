# frozen_string_literal: true

module JedNative
  module CompositeExpressions
    def compile(node, columns)
      if node[:kind] == :cast
        require_cast_type(node)
        target = Types.normalize(node[:type])
        child = node[:expr]
        source_type = if child[:kind] == :row
          'record'
        elsif child[:kind] == :cast
          Types.normalize(child[:type])
        elsif child[:kind] == :column
          columns.find { |column| column[:name] == child[:name] && (!child[:table] || column[:table] == child[:table]) }&.dig(:type)
        end
        # A length or padding applies to the text that a container or a user-defined value renders as.
        if (target == 'bpchar' || target == 'text' && node[:type_mod]) && !%i[literal param].include?(child[:kind])
          operand = compile(child, columns)
          child = SourcePosition.keep(child, { kind: :resolved_expression, expression: operand })
          node = node.merge(expr: child)
          if operand.type == 'record' || @types[operand.type] || @enums&.key?(operand.type) || target == 'bpchar' && operand.type.end_with?('[]')
            return compile(node.merge(expr: SourcePosition.keep(child, { kind: :cast, expr: child, type: 'text', type_mod: nil })), columns)
          end
        end
        if @types[target] && child[:kind] == :row
          fields = @types[target]
          children = child[:args] || child[:values] || child[:elements]
          raise Error.new('42846', 'record field count differs') unless fields.length == children.length
          args = fields.each_with_index.map do |field, index|
            cast = compile(SourcePosition.keep(children[index], { kind: :cast, expr: children[index], type: field[:type], type_mod: field[:type_mod] }), columns)
            # A text, array, or range field value already of the field's type takes no cast
            # (composite.md §4: the resolver elides it, so it charges nothing).
            inner = cast.kind == :cast ? cast.args&.first : nil
            elide = inner && !field[:type_mod] && inner.type == cast.type &&
                    (cast.type == 'text' || cast.type.end_with?('[]') || Types::RANGES.key?(cast.type))
            elide ? inner : cast
          end
          return Expression.new(kind: :composite_construct, type: target, args: args)
        end
        if @types[target] && (source_type == 'record' || @types[source_type] && source_type != target) || (@types[source_type] || source_type == 'record') && !(@types[target] || %w[text bpchar].include?(target) || target == source_type)
          raise Error.new('42846', 'composite cast is not supported for these types')
        end
        if @types[target] && child[:kind] == :literal && ['text', 'unknown', target].include?(child[:type]) && child[:value].is_a?(String)
          value = cast_value(child[:value], target)
          return Expression.new(kind: :composite_literal, type: target, value: value)
        end
      end
      super
    end

    def evaluate(expression, row, group = nil)
      if expression.kind == :composite_literal
        charge_checked(expression.value.constructors)
        return expression.value
      elsif expression.kind == :composite_construct
        charge_checked
        values = expression.args.map { |argument| evaluate(argument, row, group) }
        return CompositeValue.new(values, type_name: expression.type, field_names: @types[expression.type].map { |field| field[:name] })
      elsif expression.kind == :row
        charge_checked unless @native_literal_container
        return CompositeValue.new(expression.args.map { |argument| evaluate(argument, row, group) })
      elsif expression.kind == :unary && %w[is\ null is\ not\ null].include?(expression.value) && (@types[expression.args[0].type] || expression.args[0].type == 'record')
        charge_checked
        value = evaluate(expression.args[0], row, group)
        return value.nil? || value.all?(&:nil?) if expression.value == 'is null'
        return !value.nil? && value.none?(&:nil?)
      end
      super
    end

    def assign(value, column, source = nil)
      validate_composite_assignment(source, column[:type]) if source && @types[column[:type]]
      if value && (fields = @types[column[:type]]) && source&.kind == :row
        raise Error.new('42846', 'record field count differs') unless fields.length == value.length
        fields = fields.each_with_index.map { |field, index| assign(value[index], field, source.args[index]) }
        return CompositeValue.new(fields, type_name: column[:type], field_names: @types[column[:type]].map { |field| field[:name] })
      end
      super
    end

    def cast_value(value, type, source_type: nil)
      raise Error.new('42846', 'could not convert type text to record[]') if type == 'record[]' && value.is_a?(String)
      if value.is_a?(String) && (fields = @types[type])
        values = Types.split_record(value)
        values = [] if fields.empty? && values == [nil]
        raise Error.new('22P02', "malformed record literal: \"#{value}\" for type #{type}") unless values && fields.length == values.length
        values = fields.each_with_index.map do |field, index|
          if values[index] && (typmod = host_column_typmod(field)) && (host = host_type(field[:type].delete_suffix('[]')))&.typmod_input
            assign(values[index], field)
          elsif values[index] && field[:type_mod] && %w[text[] bpchar[]].include?(field[:type])
            element = field.merge(type: field[:type].delete_suffix('[]'), nullable: true)
            Types.parse_array(values[index], element[:type]) { |token| assign(cast_value(token, element[:type]), element) }
          else
            assign(cast_value(values[index], field[:type]), field)
          end
        end
        return CompositeValue.new(values, type_name: type, field_names: fields.map { |field| field[:name] })
      end
      super(value, type, source_type: source_type)
    end

    def dispatch(statement)
      if statement[:kind] == :create_type
        statement[:fields].each { |field| validate_type(Types.normalize(field[:type]), field[:type_mod]) }
        depth = statement[:fields].map { |field| composite_depth(field[:type]) }.max || 0
        raise Error.new('54001', 'composite nesting exceeds 32 levels') if depth >= 32
      end
      super
    end

    # Only a ROW constructor, whose fields convert one by one, becomes a named composite.
    def validate_explicit_cast(source, target)
      if source.type == 'record' && !%w[text bpchar record].include?(target)
        raise Error.new('42846', "cannot cast type record to #{target}")
      end
      super
    end

    def contextual_binary(operator, left, right)
      [[left, right], [right, left]].each do |record, named|
        next unless @types[named.type]
        if record.kind == :row && Resolution::COMPARISONS.include?(operator)
          validate_record_fields(record, @types[named.type].map { |field| field[:type] })
          record.type = named.type
        elsif record.kind == :literal && record.extra&.dig(:untyped) && !record.value.nil? && !record.value.is_a?(String) && !@types[record.type]
          raise Error.new('42883', "operator does not exist: #{left.type} #{operator} #{right.type}") unless Resolution::COMPARISONS.include?(operator)

          raise Error.new('42804', 'composite and scalar are not comparable')
        end
      end
      super
    end

    private

    # Record comparison keeps exact field identities. Assignment to a
    # composite and a direct pair of ROW constructors have different rules.
    def record_field_types(record)
      record.args.map do |child|
        if child.kind == :literal && child.extra&.dig(:untyped) && child.value.is_a?(String)
          'unknown'
        elsif child.kind == :row
          record_field_types(child)
        else
          child.type
        end
      end
    end

    def validate_record_fields(record, expected)
      raise Error.new('42804', 'cannot compare dissimilar column types') unless record_field_types(record) == expected
    end

    def composite_depth(type)
      type = Types.normalize(type).delete_suffix('[]')
      fields = @types[type]
      fields ? 1 + (fields.map { |field| composite_depth(field[:type]) }.max || 0) : 0
    end

    def validate_composite_assignment(source, target, field: false)
      return if %w[unknown null].include?(source.type) || source.type == target
      if (fields = @types[target]) && source.kind == :row && !source.extra&.dig(:pruned_arm)
        raise Error.new('42846', 'record field count differs') unless fields.length == source.args.length
        fields.zip(source.args).each_with_index do |(column, child), index|
          validate_composite_assignment(child, column[:type], field: true)
        rescue Error => error
          # Which field of the constructor it was, from the outermost in.
          error.subject = [index, *(error.subject if error.subject.is_a?(Array))] if error.sqlstate == '42846'
          raise
        end
        return
      end
      return if field && !@types[target] && context_assignable?(source, Types.normalize(target))
      return if source.kind == :literal && source.extra&.dig(:untyped) && source.value.is_a?(String) && (!field || @types[target])
      return if !@types[target] && target.end_with?('[]') && source.type.end_with?('[]')
      raise Error.new(field || source.type == 'record' ? '42846' : '42804', 'value is not assignable to composite field')
    end

    def validate_comparison(left, right)
      if left.kind == :row && right.kind == :row && left.args.length != right.args.length
        raise Error.new('42804', 'row comparison widths differ')
      end
      super
    end
  end
  Engine.prepend(CompositeExpressions)
end
