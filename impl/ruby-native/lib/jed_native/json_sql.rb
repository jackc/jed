# frozen_string_literal: true

module JedNative
  # The SQL/JSON constructs reuse the path interpreter. Their error boundaries
  # are deliberately outside context/PASSING conversion and DEFAULT evaluation.
  module JsonSql
    CONTEXT_TYPES = %w[text json jsonb null unknown].freeze

    def compile(node, columns)
      return super unless %i[json_value json_query json_exists].include?(node[:kind])
      context = compile(node[:context], columns)
      json_format_validate(context.type, node[:format_json])
      unless CONTEXT_TYPES.include?(context.type)
        raise Error.new('42804', 'JSON context requires JSON or text')
      end
      # A bare literal is jsonb input, refused where it is written rather than on a row that reads it.
      check_json_literal(node[:context])
      path = compile(node[:path], columns)
      unless path.type == 'jsonpath' || json_literal_argument?(path, 'jsonpath')
        raise Error.new('42804', 'JSON path requires a jsonpath value')
      end
      if path.kind == :literal && !path.value.nil?
        path = Expression.new(kind: :literal, type: 'jsonpath', value: JsonPathValue.parse(path.value))
      end
      spec = compile_json_spec(node, columns).merge(context: context, path: path)
      spec[:passing] = compile_json_passing(node[:passing], columns)
      Expression.new(kind: :json_sql, type: spec[:type], args: [spec[:context], spec[:path]] + spec[:passing].map { |binding| binding[:expression] }, extra: spec)
    end

    def compile_json_spec(node, columns, table_column: false)
      kind = node[:kind]
      type = Types.normalize(node[:returning] || (kind == :json_exists ? 'boolean' : kind == :json_query ? 'jsonb' : 'text'))
      wrapper = node[:wrapper] || :without
      require_type(type)
      # RETURNING takes a built-in or a host type.
      raise Error.new('42704', "type #{type} does not exist") if !table_column && user_type_name?(type) || Types::RANGES.key?(type) && !node[:domain]
      # A text column of JSON_TABLE holds the JSON that FORMAT JSON asks for.
      if kind == :json_query && (!%w[json jsonb].include?(type) && !(table_column && type == 'text') || node[:keep_quotes] == false)
        raise Error.new('0A000', 'JSON_QUERY scalar RETURNING and OMIT QUOTES are not supported')
      end
      if table_column && (type.end_with?('[]') || Types::RANGES.key?(type) || @types.key?(type) || @enums.key?(type))
        raise Error.new('0A000', 'JSON_TABLE enum and container column types are not supported')
      end
      spec = node.merge(type: type, wrapper: wrapper)
      %i[on_empty on_error].each do |clause|
        behavior = node[clause] || { kind: kind == :json_exists ? :false : :null }
        accepted = if kind == :json_exists
          %i[error true false unknown]
        elsif kind == :json_query
          %i[error null empty_array empty_object default]
        else
          %i[error null default]
        end
        if kind == :json_exists && clause == :on_empty && node[clause] || !accepted.include?(behavior[:kind])
          raise Error.new('42601', 'invalid SQL/JSON behavior')
        end
        spec[clause] = behavior[:kind] == :default ? compile_json_default(behavior, type, columns) : behavior
      end
      spec
    end

    def compile_json_default(behavior, type, columns)
      node = behavior[:default]
      shape = node
      shape = shape[:expr] while %i[cast collate].include?(shape[:kind])
      unless %i[literal call binary unary].include?(shape[:kind]) && !(%i[binary unary].include?(shape[:kind]) && %w[and or not].include?(shape[:op]))
        raise Error.new('42804', 'DEFAULT requires a constant, function, or operator expression')
      end
      json_validate_default_nodes(node)
      value = compile(node, columns)
      if value.kind == :literal && value.type == 'text' && node[:kind] == :literal
        begin
          value = Expression.new(kind: :literal, type: type, value: cast_value(value.value, type))
        rescue Error => error
          raise place_value_error(error, node, columns)
        end
      elsif value.type != type && !%w[null unknown jsonb boolean].include?(value.type)
        if %w[json jsonb].include?(type) && !%w[json jsonb text bpchar].include?(value.type) || value.type == 'json' && !%w[json jsonb text].include?(type)
          raise Error.new('42846', 'cannot cast DEFAULT to the RETURNING type')
        end
        validate_explicit_cast(value, type)
        raise Error.new('42846', "cannot cast type #{value.type} to #{type}") if Types::RANGES.key?(value.type)
        # A number written as such takes a wider type while the query resolves.
        adapts = value.kind == :literal && node[:kind] != :cast &&
                 (type == 'i64' && Types::INTEGER_BITS.key?(value.type) || %w[f32 f64].include?(type) && (value.type == 'decimal' || Types::INTEGER_BITS.key?(value.type)))
        value = adapts ? Expression.new(kind: :literal, type: type, value: cast_value(value.value, type)) : Expression.new(kind: :cast, type: type, args: [value])
      elsif value.type == 'boolean' && type != 'boolean'
        value = type == 'i32' ? Expression.new(kind: :cast, type: type, args: [value]) : json_converted(value)
      end
      behavior.merge(expression: value)
    end

    def json_validate_default_nodes(node)
      case node
      when Hash
        case node[:kind]
        when :column then raise Error.new('42804', 'DEFAULT cannot contain column references')
        when :subquery, :exists, :array_query then raise Error.new('0A000', 'DEFAULT cannot contain subqueries')
        when :param then raise Error.new('42P02', 'DEFAULT cannot contain parameters')
        when :call
          raise Error.new('42803', 'DEFAULT cannot contain aggregate calls') if aggregate_or_grouping?(node)
          raise Error.new('42804', 'DEFAULT cannot contain window calls') if node[:over]
        end
        node.each_value { |child| json_validate_default_nodes(child) }
      when Array then node.each { |child| json_validate_default_nodes(child) }
      end
    end

    def json_format_validate(type, format)
      return unless format.is_a?(String)
      encoding = format.upcase
      raise Error.new('42804', 'JSON ENCODING requires bytea input') unless type == 'bytea'
      raise Error.new('22023', 'invalid source encoding name') unless encoding == 'UTF8'
    end

    def compile_json_passing(passing, columns)
      (passing || []).map do |binding|
        expr = compile(binding[:expr], columns)
        json_format_validate(expr.type, binding[:format_json])
        if !binding[:format_json] && %w[date time timestamp timestamptz].include?(expr.type)
          raise Error.new('0A000', 'a date/time PASSING value is not supported yet')
        end
        if expr.type == 'json' || binding[:format_json] && expr.type == 'text'
          expr = Expression.new(kind: :cast, type: 'jsonb', args: [expr])
        elsif !PATH_VALUES.include?(expr.type) && !(binding[:format_json] && expr.type == 'bytea') || binding[:format_json] && !%w[unknown null text jsonb bytea].include?(expr.type)
          expr = json_converted(expr)
        end
        binding.merge(expression: expr)
      end
    end

    # Types a path variable holds as they are; any other passes through to_jsonb.
    PATH_VALUES = %w[unknown null boolean i16 i32 i64 decimal f32 f64 text jsonb].freeze

    def json_converted(expression)
      Expression.new(kind: :json_image, value: 'to_jsonb', args: [expression], type: 'jsonb', extra: { kind: :call, name: 'to_jsonb' })
    end

    def json_document(value)
      return nil if value.nil?
      if value.is_a?(Bytea)
        text = value.dup.force_encoding(Encoding::UTF_8)
        raise Error.new('22021', 'invalid byte sequence for encoding UTF8') unless text.valid_encoding? && !text.include?("\0")
        value = text
      end
      return JsonValue.parse(value, binary: true).value if value.is_a?(JsonValue) || value.is_a?(String)
      raise Error.new('42804', 'JSON context requires JSON or text')
    end

    def evaluate_json_passing(bindings, row, group = nil)
      result = {}
      bindings.each do |binding|
        value = evaluate(binding[:expression], row, group)
        format = binding[:format_json]
        type = binding[:expression].type
        item = if format && (value.is_a?(String) || value.is_a?(JsonValue))
          charge_checked if value.is_a?(String) && !value.is_a?(UUID)
          json_document(value)
        elsif !format && value.is_a?(Float)
          raise Error.new('0A000', 'nonfinite JSON path numbers are not supported') unless value.finite?
          Decimal.parse(Kernel.format(type == 'f32' ? '%.6g' : '%.15g', value))
        else
          json_image_value(value, type, binding[:expression]).value
        end
        result[binding[:name]] = item unless result.key?(binding[:name])
      end
      result
    end

    def evaluate_json_sql(expression, row, group = nil)
      spec = expression.extra
      charge_checked
      document = evaluate(spec[:context], row, group)
      path = evaluate(spec[:path], row, group)
      return nil if document.nil? || path.nil?
      document = json_document(document)
      path = JsonPathValue.parse(path)
      # The path compiles before the PASSING values are read.
      JsonPathEvaluator.new(path, document, context: self).charge_compile
      vars = evaluate_json_passing(spec[:passing], row, group)
      json_path_result(spec, document, path, vars, row, group, compiled: true, constant: respond_to?(:growth_constant?) && growth_constant?(expression))
    end

    def json_path_result(spec, document, path, vars, row, group = nil, source_text: nil, constant: false, compiled: false)
      empty = false
      begin
        evaluator = JsonPathEvaluator.new(path, document, vars: vars, context: self, passing: true,
                                          variable_bases: vars.length, source_text: source_text)
        items = evaluator.run(exists: spec[:kind] == :json_exists, compiled: compiled)[:items]
        charge_checked(items.length) unless source_text
        if spec[:kind] == :json_exists
          return json_column_value(spec, json_existence(!items.empty?, spec[:type]))
        end
        if spec[:kind] == :json_query && (spec[:wrapper] == :unconditional || spec[:wrapper] == :conditional && items.length != 1)
          result = json_result_value(items, spec[:type])
          charge_checked(result.is_a?(JsonValue) && result.binary ? JsonValue.payload(items) : result.to_s.bytesize) unless constant
          return json_column_value(spec, result)
        end
        empty = items.empty?
        unless empty
          raise Error.new('22034', 'JSON path returned more than one item') if items.length > 1
          if spec[:kind] == :json_query
            return json_column_value(spec, json_result_value(items[0], spec[:type]))
          end
          return json_column_value(spec, json_scalar_value(items[0], spec[:type], spec[:type_mod]))
        end
      rescue Error => error
        raise unless error.sqlstate.start_with?('22') || spec[:domain] && %w[23514 23502].include?(error.sqlstate)
        return json_behavior(spec[:on_error], spec, row, group, error)
      end
      json_behavior(spec[:on_empty], spec, row, group, Error.new('22035', 'JSON path returned no items')) if empty
    end

    def json_existence(value, type)
      return value if type == 'boolean'
      raise Error.new('0A000', "an EXISTS column of type #{type} is not supported") unless %w[text i16 i32 i64].include?(type)
      cast_value(value, type)
    end

    def json_result_value(value, type)
      result = JsonValue.new(value)
      return result.to_s if type == 'text'
      type == 'json' ? JsonValue.new(value, binary: false, source: result.to_s) : result
    end

    def json_scalar_value(value, type, modifier = nil)
      return nil if value.nil?
      raise Error.new('2203F', 'JSON_VALUE requires a scalar') if value.is_a?(Array) || value.is_a?(Hash)
      return json_result_value(value, type) if %w[json jsonb].include?(type)
      if value.is_a?(String)
        result = cast_value(value, type)
      elsif type == 'decimal' && (value.is_a?(Decimal) || value.is_a?(Integer))
        result = Decimal.parse(value)
      else
        result = cast_value(Types.format(value), type)
      end
      if modifier && type == 'decimal'
        result = Types.cast(result, "decimal(#{modifier[:precision]},#{modifier[:scale] || 0})")
      end
      result
    rescue Error => error
      raise if error.sqlstate == '2203F' || %w[date timestamp timestamptz interval].include?(type)
      raise Error.new('2203A', error.message)
    end

    def json_column_value(spec, value)
      # A value takes its column's modifier as a stored one does (json-table.md §2).
      value = assign(value, { type: spec[:type], type_mod: spec[:type_mod], nullable: true }) if spec[:type_mod] && !value.nil? && spec[:type] != 'decimal'
      domain_check(value, spec[:domain]) if spec[:domain]
      value
    end

    def json_behavior(behavior, spec, row, group, error)
      raise error if behavior[:kind] == :error
      value = json_behavior_value(behavior, spec, row, group)
      json_column_value(spec, value)
    rescue Error => failure
      raise if behavior[:kind] == :error || !spec[:domain] || !%w[22001 23502 23514].include?(failure.sqlstate)
      raise behavior_type_error(failure)
    end

    def behavior_type_error(failure)
      Error.new('42804', 'could not coerce ON EMPTY or ON ERROR expression to the RETURNING type',
                detail: failure.message.delete_prefix("#{failure.sqlstate}: "))
    end

    def json_behavior_value(behavior, spec, row, group)
      case behavior[:kind]
      when :null, :unknown then nil
      when :true, :false
        json_existence(behavior[:kind] == :true, spec[:type])
      when :empty_array then json_result_value([], spec[:type])
      when :empty_object then json_result_value({}, spec[:type])
      when :default
        expr = behavior[:expression]
        value = evaluate(expr, row, group)
        return value if value.nil? || expr.type == spec[:type]
        if expr.type == 'jsonb' || expr.type == 'boolean' && spec[:type] != 'i32'
          begin
            item = value.is_a?(JsonValue) ? value.value : value
            %w[json jsonb].include?(spec[:type]) ? json_result_value(item, spec[:type]) : json_scalar_value(item, spec[:type], spec[:type_mod])
          rescue Error => failure
            raise behavior_type_error(failure)
          end
        else
          cast_value(value, spec[:type])
        end
      end
    end

    # What JSON_TABLE takes, settled before its columns: a document, and a path
    # that is a constant.
    def check_json_table(node, context, path)
      raise Error.new('42804', 'JSON_TABLE context requires JSON or text') unless CONTEXT_TYPES.include?(context)
      check_json_literal(node[:context])
      written = node[:path]
      if written[:kind] == :literal && written[:value].is_a?(String)
        JsonPathValue.parse(written[:value])
      elsif path != 'jsonpath'
        raise Error.new('42804', 'JSON_TABLE path must be a constant jsonpath')
      elsif !constant_json_path?(written)
        raise Error.new('0A000', 'a non-constant JSON_TABLE path is not supported')
      end
    end

    def check_json_table_names(node)
      names = json_table_columns(node[:columns]).map { |column| column[:name] }
      raise Error.new('42712', 'duplicate JSON_TABLE column') unless names.uniq.length == names.length
    end

    def check_json_literal(node)
      return unless node[:kind] == :literal && node[:type] == 'text' && node[:value].is_a?(String)
      JsonValue.parse(node[:value], binary: true)
    rescue Error => error
      error.position ||= SourcePosition.of(node)
      raise
    end

    def constant_json_path?(node)
      node = node[:expr] if node[:kind] == :cast
      node[:kind] == :literal && !node[:value].nil?
    end

    def json_table_columns(nodes)
      nodes.flat_map do |node|
        if node[:kind] == :nested
          json_table_columns(node[:columns])
        else
          type = node[:kind] == :ordinality ? 'i32' : Types.normalize(node[:type])
          [erase_domain_member(node.slice(:name, :type_mod, :domain).merge(type: type))]
        end
      end
    end

    def compile_json_table_columns(nodes)
      raise Error.new('42601', 'only one ordinality column is allowed per level') if nodes.count { |n| n[:kind] == :ordinality } > 1
      nodes.map do |node|
        case node[:kind]
        when :nested
          program = JsonPathValue.parse(node[:path])
          node.merge(program: program, path: program.to_s, columns: compile_json_table_columns(node[:columns]))
        when :ordinality then node
        else
          node = erase_domain_member(node)
          type = Types.normalize(node[:type])
          query = %w[json jsonb].include?(type) || node[:format_json]
          if !query && (node[:wrapper] != :without || node[:keep_quotes] == false)
            raise Error.new('0A000', 'JSON_TABLE scalar columns cannot use wrappers')
          end
          kind = node[:kind] == :exists ? :json_exists : query ? :json_query : :json_value
          spec = compile_json_spec(node.merge(kind: kind, returning: type), [], table_column: true)
          program = JsonPathValue.parse(node[:path] || '$.' + JsonValue.escape(node[:name]))
          node.merge(spec: spec, program: program, path: program.to_s)
        end
      end
    end

    def json_table_expand(nodes, items, vars)
      rows = []
      width = json_table_columns(nodes).length
      items.each_with_index do |item, index|
        base = Array.new(width)
        nested = []
        offset = 0
        nodes.each do |node|
          if node[:kind] == :nested
            child_width = json_table_columns(node[:columns]).length
            nested << [node, offset, child_width]
            offset += child_width
          else
            base[offset] = if node[:kind] == :ordinality
              index + 1
            else
              json_path_result(node[:spec], item, node[:program], vars, [], nil, source_text: node[:path])
            end
            offset += 1
          end
        end
        if nested.empty?
          rows << base
        else
          nested.each do |node, position, child_width|
            evaluation = JsonPathEvaluator.new(node[:program], item, vars: vars, context: self,
              passing: true, variable_bases: vars.length, source_text: node[:path]).run(silent: true)
            children = evaluation[:error] ? [] : evaluation[:items]
            child_rows = json_table_expand(node[:columns], children, vars)
            child_rows = [Array.new(child_width)] if child_rows.empty?
            child_rows.each do |child|
              result = base.dup
              result[position, child_width] = child
              rows << result
            end
          end
        end
      end
      rows
    end

    def source_relation(source)
      node = source[:expr] || source
      return super unless node[:kind] == :json_table
      columns = json_table_columns(node[:columns])
      raise Error.new('42712', 'duplicate JSON_TABLE column') unless columns.map { |column| column[:name] }.uniq.length == columns.length
      tree = compile_json_table_columns(node[:columns])
      passing = compile_json_passing(node[:passing], [])
      context = source_expression(node[:context])
      path = source_expression(node[:path])
      json_format_validate(context.type, node[:format_json])
      vars = evaluate_json_passing(passing, [])
      document = evaluate(context, [])
      path_text = evaluate(path, [])
      rows = []
      unless document.nil? || path_text.nil?
        document = json_document(document)
        program = JsonPathValue.parse(path_text)
        evaluation = JsonPathEvaluator.new(program, document, vars: vars, context: self, passing: true,
          variable_bases: vars.length, source_text: program.to_s).run(silent: true)
        items = evaluation[:error] ? [] : evaluation[:items]
        rows = json_table_expand(tree, items, vars)
      end
      charge_each(rows.length)
      columns = columns.each_with_index.map { |column, i| column.merge(table: source[:alias] || 'json_table', name: source[:columns]&.[](i) || column[:name]) }
      Relation.new(columns: columns, rows: rows)
    end
  end
  Engine.prepend(JsonSql)
end
