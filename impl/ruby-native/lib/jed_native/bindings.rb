# frozen_string_literal: true

module JedNative
  # Host values do not participate in inference. Resolve every parameter's SQL
  # type from syntax and catalog metadata, then coerce all values before dispatch.
  # This also applies to predicates and assignments that will visit zero rows.
  class ParameterBindings
    UNKNOWN = 'unknown'
    JSON_ACCESSORS = %w[-> ->> #> #>>].freeze
    # The types of a json operator's right operand.
    JSON_KEYS = {
      **%w[-> ->>].to_h { |op| [op, %w[text bpchar i16 i32 i64]] }, **%w[#> #>> #- ?| ?&].to_h { |op| [op, %w[text[]]] },
      '?' => %w[text bpchar], '@?' => %w[jsonpath], '@@' => %w[jsonpath]
    }.freeze
    TEXT_OPERATORS = %w[like ilike not\ like not\ ilike similar\ to not\ similar\ to ~ ~* !~ !~*].freeze
    COMPARISONS = %w[= <> != < <= > >= is\ distinct\ from is\ not\ distinct\ from @> <@ && << >> &< &> -|-].freeze
    UNMETERED_SCALARS = %w[i16 i32 i64 boolean text bytea uuid decimal f32 f64].freeze
    METADATA_STACK_SLICE = 24
    attr_reader :types, :count, :correlated, :external_columns
    attr_accessor :ctes

    def initialize(engine, statement)
      @engine, @statement = engine, statement
      @cursor_metadata = engine.instance_variable_get(:@resolving_cursor_columns)
      @types = []
      @count = highest_parameter(statement)
      @ctes = engine.instance_variable_get(:@ctes).transform_values(&:columns)
      @scope_depth = 0
      @type_revision = 0
      @expression_types = {}.compare_by_identity
      @external_columns = []
      # Resolution order (functions.md §9.1 "A parameter an earlier occurrence
      # typed"): each parameter occurrence has a position, and a function
      # argument sees only a type fixed at an earlier position.
      @node_positions = {}.compare_by_identity
      @first_typed = {}
      @position_path = []
      @clause_rank = 0
      @position_seq = 0
    end

    def occurrence_position(node)
      @node_positions[node] ||= @position_path + [@clause_rank, @position_seq += 1]
    end

    def in_clause(rank)
      previous = @clause_rank
      @clause_rank = rank
      yield
    ensure
      @clause_rank = previous
    end

    # True when the known type of a parameter was fixed only by an occurrence after this one.
    def typed_later?(node)
      return false unless node[:kind] == :param
      first = @first_typed[node[:index] - 1]
      position = @node_positions[node]
      first && position && (first <=> position) == 1
    end

    def highest_parameter(node)
      highest = 0
      pending = [node]
      until pending.empty?
        current = pending.pop
        if current.is_a?(Hash)
          if current[:kind] == :param
            index = current[:index]
            highest = index if index > highest
          else
            current.each_value { |child| pending << child if child.is_a?(Hash) || child.is_a?(Array) }
          end
        elsif current.is_a?(Array)
          current.each { |child| pending << child if child.is_a?(Hash) || child.is_a?(Array) }
        end
      end
      highest
    end

    def resolve
      return self if @count.zero?
      @types = Array.new(@count, UNKNOWN)
      if @statement[:kind].to_s.start_with?('create_', 'drop_', 'alter_') && !(@statement[:kind] == :create_table && @statement[:query])
        raise Error.new('42601', 'DDL does not accept parameters')
      end
      begin
        # A later occurrence can constrain an earlier function or expression.
        (@count + 1).times do
          previous = @types.dup
          resolve_types
          break if @types == previous
        end
        @final = true
        resolve_types
      rescue Error => error
        # This pass reads the clauses in its own order, and only the planner knows which error is the first.
        raise statement_error(@final ? error : final_error || error) || error
      end
      if @types.include?(UNKNOWN)
        error = Error.new('42P18', 'could not determine parameter type')
        raise statement_error || error
      end
      self
    end

    def resolve_types
      @expression_types = {}.compare_by_identity
      statement(@statement)
    end
    private :resolve_types

    # The first error once no later occurrence can give a parameter its type.
    def final_error
      @final = true
      resolve_types
      nil
    rescue Error => error
      error
    end
    private :final_error

    # The values of one execution. A statement that does not resolve reports
    # that before anything about its values.
    def admit(values)
      raise Error.new('42601', 'bind parameter count mismatch') unless values.length == @count
      @count.zero? ? values : bind(values)
    rescue Error => error
      raise statement_error || error
    end

    def validate_schema_parameters
      return if @count.zero?
      kind = @statement[:kind].to_s
      return unless kind.start_with?('create_', 'drop_', 'alter_')
      return if @statement[:kind] == :create_table && @statement[:query]
      # Bound parameters on CREATE MATERIALIZED VIEW are refused as DDL
      # parameters; an unbound $N in its body is 42P02 (materialized-views.md §2).
      if @statement[:kind] == :create_matview && !@engine.instance_variable_get(:@params).empty?
        raise Error.new('42601', 'DDL does not accept parameters')
      end
      raise Error.new('42P02', 'schema expressions cannot contain parameters')
    end

    # The caller supplies only the enclosing scope's metadata. Marking these
    # columns lets a scalar-subquery planner distinguish genuine outer reads
    # from references to the subquery's own relations and nested subqueries. Their levels, which may be
    # known already, tell the enclosing scopes apart.
    def query_columns(node = @statement, outer = [], parameter_types: nil)
      settle(parameter_types)
      @types = Array.new(@count, UNKNOWN) if @types.empty? && @count.positive?
      @correlated = false
      @validate_names = true
      @expression_types = {}.compare_by_identity
      statement(node, QueryColumns.enclosing(outer).map { |column| column.merge(binding_external: true) })
    end

    # Once the types of a statement's parameters are found, one without a type is an error.
    def settle(types)
      @types, @final, @settled = types.dup, true, true if types
    end
    private :settle

    # The scope of a query's expressions, the type of one in a scope, and a query's output.
    def scope_columns(node, outer) = input_columns(node, outer).map { |column| column.merge(binding_scope: @scope_depth) } + outer
    def expression_type(node, scope) = expression(node, scope)
    def statement_columns(node) = statement(node)

    def relation_columns(node, outer = [])
      settle(@engine.instance_variable_get(:@native_binding_types))
      relation(node, outer)
    end

    def bind(values)
      Array.new(values.length) do |index|
        value = values[index]
        validate_host_text(value, @types[index])
        coerce(value, @types[index])
      end
    end

    # The error of a statement that names, types or literals do not let resolve. A parameter
    # left without a type by `untyped` has that error.
    def statement_error(untyped = nil)
      return unless Engine::PLANNED_KINDS.include?(@statement[:kind])
      state = %i[@params @native_binding_types @native_binding_active @native_binding_error @cost].to_h { |name| [name, @engine.instance_variable_get(name)] }
      @engine.instance_variable_set(:@native_binding_types, @types)
      @engine.instance_variable_set(:@native_binding_active, true)
      @engine.instance_variable_set(:@native_binding_error, untyped)
      # The values are unknown here: only what the statement says counts.
      @engine.instance_variable_set(:@params, Array.new(@count))
      @engine.send(:matview_populated_gate, @statement)
      QueryPlanner.new(@engine, @engine.instance_variable_get(:@params), checks_inserts: true).plan(@statement)
      nil
    rescue Error => error
      error
    ensure
      state&.each { |name, value| @engine.instance_variable_set(name, value) }
    end
    private :statement_error

    # Cursor construction validates bindings immediately. Primitive host coercions, arrays of them and
    # temporal values that do not read the session's zone can be retained for its later pull. Other
    # temporal and container conversions keep the ordinary execution-time path because they can charge
    # work, consult the statement clock, or recursively perform either action.
    def reusable_bound_values?(values)
      return true if @types.all? { |type| UNMETERED_SCALARS.include?(type) }
      @types.each_with_index.all? do |type, index|
        value = values[index]
        next true if value.nil? || UNMETERED_SCALARS.include?(type)
        case type
        when 'date' then value.is_a?(DateValue) || value.instance_of?(String)
        when 'time' then value.is_a?(TimeValue) || value.instance_of?(String)
        when 'timestamp' then value.is_a?(TimestampValue) ? !value.zoned : value.instance_of?(String)
        when 'timestamptz' then value.is_a?(TimestampValue) ? value.zoned : value.instance_of?(String) && ZONED_TEXT.match?(value)
        else value.is_a?(Array) && UNMETERED_SCALARS.include?(type.delete_suffix('[]'))
        end
      end
    end
    # A time of day and its offset end the text.
    ZONED_TEXT = /\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d(?::\d\d)?)\z/i

    def validate_host_text(value, type)
      case value
      when Bytea then nil
      when String
        return if type == 'bytea' && value.encoding == Encoding::BINARY
        text = value.dup.force_encoding(Encoding::UTF_8)
        raise Error.new('22021', 'text must be valid UTF-8 without NUL') unless text.valid_encoding? && !text.include?("\0")
      when JsonValue
        validate_host_text(value.value, nil) if value.binary
      when Array
        fields = @engine.instance_variable_get(:@types)[type]
        value.each_with_index do |element, index|
          target = fields ? fields[index]&.dig(:type) : type&.delete_suffix('[]')
          validate_host_text(element, target)
        end
      when Hash
        value.each { |key, element| validate_host_text(key, nil); validate_host_text(element, nil) }
      end
    end

    def coerce(value, type)
      return nil if value.nil?
      if type.end_with?('[]')
        return @engine.cast_value(value, type) if value.is_a?(String)
        raise Error.new('42804', 'array parameter requires an array value') unless value.is_a?(Array) && !value.is_a?(CompositeValue)
        array = value.is_a?(ArrayValue) ? value : ArrayValue.new(value, element_type: type[0...-2])
        elements = array.map { |element| coerce(element, type[0...-2]) }
        return ArrayValue.new(elements, element_type: type[0...-2], dimensions: array.dimensions, lower_bounds: array.lower_bounds)
      end
      fields = @engine.instance_variable_get(:@types)[type]
      if fields
        return @engine.cast_value(value, type) if value.is_a?(String)
        unless value.is_a?(Array) && value.length == fields.length
          raise Error.new('42804', 'composite parameter has wrong field count')
        end
        return CompositeValue.of(type, fields, fields.each_with_index.map { |field, i| coerce(value[i], field[:type]) })
      end
      if @engine.enum_type(type)
        # An enum parameter takes a text argument, parsed by enum_in (enum.md §2).
        raise Error.new('42804', "parameter value is incompatible with #{type}") unless value.is_a?(String) && !value.is_a?(Bytea)
        return @engine.cast_value(value, type)
      end
      valid = case type
      when 'i16', 'i32', 'i64'
        # Host integers already have their resolved SQL type. The remaining
        # conversion is its exact range check; temporal/container cast layers
        # neither transform nor meter this case.
        return Types.check_integer(value, type) if value.is_a?(Integer)
        false
      when 'decimal' then value.is_a?(Integer) || value.is_a?(Decimal)
      when 'f32', 'f64' then value.is_a?(Integer) || value.is_a?(Decimal) || value.is_a?(Float) || value.instance_of?(String)
      when 'boolean' then value == true || value == false
      when 'text' then value.instance_of?(String)
      when 'bytea', 'uuid' then value.is_a?(String)
      when 'date' then value.is_a?(DateValue) || value.is_a?(String)
      when 'timestamp', 'timestamptz' then value.is_a?(TimestampValue) || value.is_a?(String)
      when 'time' then value.is_a?(TimeValue) || value.is_a?(String)
      when 'bpchar' then value.is_a?(Bpchar) || value.is_a?(String) && !value.is_a?(Bytea) && !value.is_a?(UUID)
      when 'interval' then value.is_a?(IntervalValue) || value.is_a?(String)
      when 'json', 'jsonb' then value.is_a?(JsonValue) || value.is_a?(String)
      when 'jsonpath' then value.is_a?(JsonPathValue) || value.is_a?(String) && !value.is_a?(Bytea)
      else Types::RANGES.key?(type) && (value.is_a?(RangeValue) || value.is_a?(String))
      end
      raise Error.new('42804', "parameter value is incompatible with #{type}") unless valid
      @engine.cast_value(value, type)
    end

    private

    def constrain(node, type)
      return unless node && node[:kind] == :param
      type = Types.normalize(type || UNKNOWN)
      return if [UNKNOWN, 'record', 'unknown[]'].include?(type)
      index = node[:index] - 1
      old = @types[index] || UNKNOWN
      if Types::INTEGER_BITS.key?(old) && Types::INTEGER_BITS.key?(type)
        type = old if Types::INTEGER_BITS[old] > Types::INTEGER_BITS[type]
      elsif old != UNKNOWN && old != type
        raise Error.new('42804', 'conflicting parameter types')
      end
      @type_revision += 1 if old != type
      @types[index] = type
      position = occurrence_position(node)
      @first_typed[index] = position if @first_typed[index].nil? || (position <=> @first_typed[index]) == -1
    end

    # Once the scalar inputs have a single known scope, use the executor's
    # overload resolver for cursor columns and predicates. FROM functions,
    # grouping aliases and correlated queries need the binder's scope rules.
    def select_expression(node, scope, wanted = nil)
      if @cursor_metadata && @scope_depth == 1 && @count.zero? && @validate_names &&
          %i[call unary binary between in].include?(node[:kind]) &&
          scope.none? { |column| column[:binding_external] } &&
          @engine.send(:metadata_expression?, node)
        if wanted == 'boolean'
          # Predicates contribute no result type. Preserve the binder's
          # column derivations until the collations of FROM inputs are known.
          begin
            return expression(node, scope, wanted)
          rescue Error => error
            raise unless %w[42703 42804 42883 42725].include?(error.sqlstate)
            # Re-resolve an uncertain signature using the scalar overload
            # rules before reporting a type error.
          end
        end
        @engine.send(:compile, node, scope).type
      else
        expression(node, scope, wanted)
      end
    end

    def statement(node, outer = [], targets = nil)
      stack_depth = @metadata_depth || 0
      return [] unless node
      # Metadata is resolved before a cursor can yield. Bound each VM stack
      # independently of the SQL nesting limit while preserving scope order.
      if stack_depth >= METADATA_STACK_SLICE
        @metadata_depth = 0
        return HostRegistry.on_new_stack { statement(node, outer, targets) }
      end
      @metadata_depth = stack_depth + 1
      previous_depth = @scope_depth
      @scope_depth += 1
      @position_seq += 1
      previous_position = [@position_path, @clause_rank, @position_seq]
      @position_path += [@clause_rank, @position_seq]
      @clause_rank, @position_seq = 0, 0
      previous_ctes = @ctes.dup
      @engine.cte_planning_order(node).each do |cte|
        additions = []
        if node[:recursive] && %i[set_operation setop].include?(cte[:query][:kind])
          seed = statement(cte[:query][:left], outer)
          seed = seed.each_with_index.map { |column, i| column.merge(name: cte[:columns]&.[](i) || column[:name]) }
          additions = @engine.cte_search_cycle_columns(cte, seed) if @engine.respond_to?(:cte_search_cycle_columns)
          @ctes[cte[:name]] = seed + additions.map { |column| column.merge(star_hidden: true) }
        end
        columns = statement(cte[:query], outer)
        columns = columns.each_with_index.map { |column, i| column.merge(name: cte[:columns]&.[](i) || column[:name]) }
        @ctes[cte[:name]] = columns + additions
      end
      case node[:kind]
      when :select
        scope = input_columns(node, outer)
        no_relation = scope.empty?
        scope = scope.map { |column| column.merge(binding_scope: @scope_depth) } + outer
        @clause_rank = 2
        output = (node[:columns] || []).each_with_index.flat_map do |projection, output_index|
          expr = star_expression(projection, scope)
          # INSERT … SELECT types a bare item where it would adapt a string literal (grammar.md §24).
          constrain(expr, targets[output_index][:type]) if targets&.[](output_index) && @engine.untyped_item?(node, projection, output_index)
          if expr[:kind] == :star
            raise Error.new('42601', 'SELECT * requires a FROM relation') if no_relation && !expr[:table]
            QueryColumns.output(star_columns(expr, scope))
          elsif expr[:kind] == :field_star
            type = expression(expr[:expr], scope)
            @engine.instance_variable_get(:@types)[type] || record_fields(expr[:expr], scope) || raise(Error.new('42809', 'star requires a composite value'))
          else
            [{ name: projection[:alias] || @engine.expression_name(expr), type: select_expression(expr, scope), record_fields: record_fields(expr, scope) }]
          end
        rescue Error
          @engine.send(:refuse_items, node[:columns].take(output_index + 1), scope) if %i[star field_star].include?(projection[:expr][:kind])
          raise
        end
        group_output = output.map { |column| column.merge(binding_scope: @scope_depth - 0.5) }
        order_output = output.map { |column| column.merge(binding_scope: @scope_depth + 0.5, output: true) }
        in_clause(1) { (node[:group_by] || []).each { |expr| expression(expr, scope + group_output) } }
        in_clause(3) { expression(node[:having], scope + group_output, 'boolean') } if node[:having]
        in_clause(4) { select_expression(node[:where], scope, 'boolean') } if node[:where]
        @clause_rank = 5
        order_keys((node[:distinct_on] || []) + (node[:order_by] || []).map { |order| order[:expr] }, order_output, scope)
        row_counts(node, scope)
        (node[:windows] || {}).each_value { |window| window_expressions(window, scope) }
        output
      when :values
        rows = node[:rows] || []
        width = rows.first&.length || 0
        raise Error.new('42601', 'VALUES lists must all be the same length') if rows.any? { |row| row.length != width }
        output = Array.new(width) do |i|
          nodes = rows.map { |row| row[i] }
          { name: "column#{i + 1}", type: values_type(nodes, outer), record_fields: unified_record_fields(nodes, outer) }
        end
        @clause_rank = 5
        order_keys((node[:order_by] || []).map { |order| order[:expr] }, [], output.map { |column| column.merge(table: '*VALUES*', binding_scope: @scope_depth) } + outer)
        row_counts(node, outer)
        output
      when :set_operation, :setop
        row_counts(node, outer)
        left, right = statement(node[:left], outer), statement(node[:right], outer)
        raise Error.new('42601', 'set-operation width mismatch') unless left.length == right.length
        output = left.each_with_index.map do |column, i|
          type = @engine.set_literal_column(node[:left], node[:right], i, column[:type], right[i][:type])&.first
          column.merge(type: type || common(column[:type], right[i][:type]), record_fields: common_record_fields([column[:record_fields], right[i][:record_fields]]))
        rescue Error => error
          raise @engine.place_set_error(error, node, i)
        end
        (node[:order_by] || []).each { |order| @engine.require_output_key(order[:expr]) unless order[:expr][:kind] == :literal }
        output
      when :insert, :update, :delete
        view = @engine.send(:plain_view, node[:table])
        table = view ? { name: node[:table], columns: @engine.send(:view_schema, view) } : @engine.table(node[:table])
        scope = @engine.table_columns(table, node[:alias] || node[:table]).map { |column| column.merge(binding_scope: @scope_depth) } + outer
        if node[:kind] == :insert
          columns = table[:columns]
          columns = columns.values_at(*@engine.send(:mutation_target_indices, table, node[:columns], SourcePosition.part(node[:columns], :names))) if node[:columns]
          # A VALUES row sees no column, not even those of the table it goes to.
          named, @validate_names = @validate_names, true
          (node[:rows] || []).each do |row|
            raise Error.new('42601', 'INSERT column count mismatch') unless row.length == columns.length || node[:default_values]
            row.each_with_index { |value, i| assignment(value, columns[i], outer) }
          end
          @validate_names = named
          statement(node[:query], outer, columns) if node[:query]
          if (conflict = node[:on_conflict])
            @engine.send(:check_conflict_target, table, conflict) unless view
            conflict_scope = scope + @engine.table_columns(table, 'excluded')
            (conflict[:assignments] || []).each do |item|
              assignment(item[:expr], table[:columns].find { |column| column[:name] == item[:column] }, conflict_scope)
            end
            expression(conflict[:where], conflict_scope, 'boolean') if conflict[:where]
          end
        elsif node[:kind] == :update
          (node[:assignments] || []).each do |item|
            assignment(item[:expr], table[:columns].find { |column| column[:name] == item[:column] }, scope)
          end
        end
        expression(node[:where], scope, 'boolean') if node[:where]
        aliases = node[:returning_aliases] || {}
        returning_scope = scope + %w[old new].flat_map do |name|
          @engine.table_columns(table, aliases[name.to_sym] || name).map { |column| column.merge(binding_scope: @scope_depth, qualified_only: true) }
        end
        (node[:returning] || []).flat_map do |item|
          expr = star_expression(item, returning_scope)
          if expr[:kind] == :star
            QueryColumns.output(returning_scope.select { |column| expr[:table] ? column[:table] == expr[:table] : !column[:qualified_only] })
          else
            [{ name: item[:alias] || @engine.expression_name(expr), type: expression(expr, returning_scope) }]
          end
        end
      when :create_table then statement(node[:query], outer)
      when :explain then statement(node[:statement], outer)
      else
        []
      end
    ensure
      @ctes = previous_ctes if previous_ctes
      @scope_depth = previous_depth if previous_depth
      @position_path, @clause_rank, @position_seq = previous_position if previous_position
      @metadata_depth = stack_depth
    end

    # Only a bare name reads the output columns (grammar.md §10).
    def order_keys(keys, output, scope)
      keys.each do |key|
        named = key[:kind] == :collate ? key[:expr] : key
        expression(key, named[:kind] == :column && !named[:table] ? output + scope : scope)
      end
    end

    def row_counts(node, scope)
      %i[limit offset].each { |clause| expression(node[clause], scope, 'i64') if node[clause].is_a?(Hash) }
    end

    # A column types the parameter assigned to it, bare, signed, in arithmetic or as an array element.
    # Any other expression has the type it chooses itself (api.md §5).
    def assignment(node, column, scope)
      return unless column
      row_fields(node, column[:type], scope)
      @assigned = node
      expression(node, scope, %i[param binary array collate].include?(node[:kind]) || signed_param(node) ? column[:type] : nil)
    end

    # A row converted to a composite type gives each bare parameter in it the type of its field.
    def row_fields(node, type, scope)
      return unless node[:kind] == :row && @count.positive? && (fields = @engine.instance_variable_get(:@types)[type])
      (node[:args] || node[:elements] || node[:values] || []).zip(fields) do |item, field|
        next unless field
        type = @engine.domain_param_type(Types.normalize(field[:type]))
        if item[:kind] == :row then row_fields(item, type, scope)
        elsif %i[param array].include?(item[:kind]) then expression(item, scope, type)
        end
      end
    end

    def input_columns(node, outer)
      stack_depth = @metadata_depth || 0
      if stack_depth >= METADATA_STACK_SLICE
        @metadata_depth = 0
        return HostRegistry.on_new_stack { input_columns(node, outer) }
      end
      @metadata_depth = stack_depth + 1
      scope, labels = [], []
      # A LATERAL body sees its FROM siblings at this level's depth, so its own columns shadow them. The
      # columns of a derived table come with the depth of its body.
      sibling = ->(columns) { columns.map { |column| column.merge(binding_scope: @scope_depth) } }
      (node[:from] || []).each_with_index do |source, index|
        component = relation(source, @engine.send(:from_item_scope, source, sibling.call(scope), outer))
        add_relation_labels(source, labels)
        (node[:joins] || []).select { |join| (join[:from_index] || 0) == index }.each do |join|
          joined = join[:relation]
          siblings = sibling.call(@engine.send(:lateral_left, component, join[:kind]) + scope)
          right = relation(joined, @engine.send(:from_item_scope, joined, siblings, outer))
          add_relation_labels(joined, labels)
          if join[:on]
            columns = sibling.call(component + right) + @engine.send(:fenced_scope, outer)
            type = expression(join[:on], columns, 'boolean')
            if known?(type) && !%w[boolean null].include?(type)
              # An operator inside that takes no such operands is reported first.
              @engine.compile(join[:on], columns)
              raise @engine.boolean_argument_error(join[:on], columns, 'argument of JOIN/ON must be type boolean')
            end
          end
          component = @engine.send(:query_join_columns, component, right, join)
        end
        scope.concat(component)
      end
      scope
    ensure
      @metadata_depth = stack_depth
    end

    # A LATERAL item to the right of a RIGHT or FULL JOIN cannot name the join's left side.
    def refuse_left_side(columns)
      raise @engine.send(:lateral_join_error) if columns.any? { |column| column[:lateral_refused] }
    end

    # A repeated name is refused before a join condition reads through it.
    def add_relation_labels(source, labels)
      if source[:kind] == :join_group && !source[:alias]
        return [*source[:from], *(source[:joins] || []).map { |join| join[:relation] }].each { |member| add_relation_labels(member, labels) }
      end
      return unless (label = source[:alias] || source[:name])
      raise Error.new('42712', "table name #{label} specified more than once") if labels.include?(label)
      labels << label
    end

    def relation(node, outer)
      return [] unless node
      name = node[:alias] || node[:name]
      columns = case node[:kind]
      when :table
        if !node[:database] && @ctes.key?(node[:name])
          @ctes[node[:name]]
        elsif (view = @engine.send(:plain_view, node[:name]))
          @engine.send(:view_schema, view)
        elsif @engine.respond_to?(:introspection_columns) && (catalog_columns = @engine.introspection_columns(node[:name], node[:database], name))
          catalog_columns
        else
          @engine.table_columns(@engine.table(node[:name]), name)
        end
      when :subquery then statement(node[:query], outer)
      when :values then statement(node, outer)
      when :join_group then input_columns(node, outer)
      when :function, :call, :srf
        call = node[:expr] || node[:call] || node
        if call[:kind] == :json_table
          context = expression(call[:context], outer, 'jsonb')
          path = expression(call[:path], outer, 'jsonpath')
          @engine.check_json_table(call, context, path)
          json_variables(call, outer)
          @engine.check_json_table_names(call)
          @engine.compile_json_table_columns(call[:columns])
          @engine.json_table_columns(call[:columns])
        elsif defined?(JsonRelations) && JsonRelations::JSON_RELATIONS.include?(call[:name])
          slots = DEDICATED_ARGUMENTS.fetch(call[:name], [])
          arguments = (call[:args] || []).each_with_index.map { |arg, i| Expression.new(kind: :metadata, type: expression(arg, outer, arg[:kind] == :param ? slots[i] : nil)) }
          @engine.json_relation_columns(node, arguments)
        else
          type = expression(call, outer)
          [{ name: node[:alias] || call[:name] || 'value', type: call[:name] == 'unnest' ? type.sub(/\[\]\z/, '') : type }]
        end
      else []
      end
      columns = QueryColumns.joined(columns) if node[:kind] == :join_group && name
      raise Error.new('42P10', 'too many relation column aliases') if node[:columns] && node[:columns].length > columns.length
      QueryColumns.labeled(node, columns)
    end

    def expression(node, scope, wanted = nil)
      depth = @expression_depth || 0
      if depth >= 12
        @expression_depth = 0
        return HostRegistry.on_new_stack { expression(node, scope, wanted) }
      end
      @expression_depth = depth + 1
      return resolve_expression(node, scope, wanted) unless @expression_types && node.is_a?(Hash)
      scopes = (@expression_types[scope] ||= {}.compare_by_identity)
      types = (scopes[node] ||= {})
      key = [wanted, @type_revision]
      return types[key] if types.key?(key)
      result = resolve_expression(node, scope, wanted)
      types[[wanted, @type_revision]] = result
    ensure
      @expression_depth = depth
    end

    def resolve_expression(node, scope, wanted = nil)
      return UNKNOWN unless node.is_a?(Hash)
      case node[:kind]
      when :param
        occurrence_position(node)
        constrain(node, wanted)
        # Bind once at the widest inferred integer width, while each use keeps
        # its own context (for example i16 arithmetic beside an i64 cast).
        inferred = @types[node[:index] - 1] || UNKNOWN
        local = Types.normalize(wanted || UNKNOWN)
        Types::INTEGER_BITS.key?(local) && Types::INTEGER_BITS.key?(inferred) ? local : inferred
      when :literal then Types.normalize(node[:type] || Types.infer(node[:value]))
      when :column
        matches = scope.select { |column| column[:name] == node[:name] && (node[:table] ? column[:table] == node[:table] : !column[:qualified_only]) }
        if matches.length > 1
          depth = matches.map { |column| column[:binding_scope] || @scope_depth }.max
          matches = matches.select { |column| (column[:binding_scope] || @scope_depth) == depth }
        end
        # Of two matches the relation written first decides: the scope lists it last.
        refuse_left_side(matches.last(1))
        # The planner decides whether two output columns of one name differ.
        if @validate_names && matches.length > 1 && !matches.all? { |column| column[:output] } && matches.map { |column| [column[:name], column[:table]] }.uniq.length > 1
          raise Error.new('42702', "ambiguous column #{node[:name]}")
        end
        # A relation hides one of the same name outside, with the columns only that one has.
        if node[:table] && matches.first&.dig(:binding_external)
          depth = scope.filter_map { |column| column[:binding_scope] || @scope_depth if column[:table] == node[:table] }.max
          matches = [] if (matches.first[:binding_scope] || @scope_depth) < depth
        end
        if matches.empty? && @validate_names
          named = node[:table] ? scope.select { |column| column[:table] == node[:table] } : []
          refuse_left_side(named)
          outside = node[:table] if !named.empty? && named.all? { |column| column[:binding_external] }
          raise Error.new(node[:table] && named.empty? ? '42P01' : '42703', "unknown column #{node[:name]}", subject: outside)
        end
        @correlated = true if matches.first&.dig(:binding_external)
        @external_columns << matches.first if matches.first&.dig(:binding_external)
        matches.first&.dig(:type) || UNKNOWN
      when :cast
        @engine.require_cast_type(node)
        type = @engine.domain_param_type(Types.normalize(node[:type]))
        row_fields(node[:expr], type, scope)
        source = expression(node[:expr], scope, type)
        # A cast that does not exist comes before what is wrong around it.
        @engine.validate_cast_types(source, type) if known?(source) && node[:expr][:kind] != :literal && !@engine.empty_array_constructor?(node[:expr])
        type
      when :binary then binary(node, scope, wanted)
      when :unary
        op = node[:op].to_s
        # A sign chooses its operator by its operand alone, so only a column it is assigned to gives a parameter its type.
        if (signed = signed_param(node))
          assigned = node.equal?(@assigned) && op == '-'
          @assigned = node[:expr] || node[:operand] if assigned
          wanted = nil unless assigned
        end
        arg = expression(node[:expr] || node[:operand], scope, op == 'not' || Engine::BOOLEAN_TESTS.include?(op) ? 'boolean' : op.start_with?('is ') ? nil : wanted)
        raise Error.new('42725', "operator is not unique: #{op} unknown") if @final && %w[- ~].include?(op) && (!known?(arg) || signed && typed_later?(signed))
        op == 'not' || op.start_with?('is ') ? 'boolean' : arg
      when :call, :function, :srf
        type_element_parameters(node, scope)
        function(node, scope, wanted)
      when :json_value, :json_query, :json_exists
        expression(node[:context], scope, 'jsonb')
        expression(node[:path], scope, 'jsonpath')
        json_variables(node, scope)
        Types.normalize(node[:returning] || (node[:kind] == :json_exists ? 'boolean' : node[:kind] == :json_query ? 'jsonb' : 'text'))
      when :json_constructor
        expression(node[:expr], scope, 'text')
        'json'
      when :is_json
        expression(node[:expr], scope, 'text')
        'boolean'
      when :case
        operand = expression(node[:operand], scope) if node[:operand]
        values = node[:branches].map do |condition, value|
          if node[:operand] && @count.positive?
            binary({ kind: :binary, op: '=', left: node[:operand], right: condition }, scope, nil)
          else
            expression(condition, scope, operand || 'boolean')
          end
          value
        end
        values.unshift(node[:else]) if node[:else] # CASE considers ELSE first (bpchar.md §5)
        null_text(unify(values, scope, untyped: 'text'), values)
      when :in
        # A list is one comparison for each element (grammar.md §20), so an element says nothing about the type of another.
        operand = node[:expr] || node[:left]
        if node[:query]
          expression(operand, scope)
          statement(node[:query], scope)
        else
          compare_each(operand, '=', node[:values] || node[:list], scope)
        end
        'boolean'
      when :between
        # Two comparisons: one bound says nothing about the type of the other.
        compare_each(node[:expr], '>=', [node[:low] || node[:lower], node[:high] || node[:upper]], scope)
        'boolean'
      when :quantified
        left = expression(node[:left], scope)
        right = expression(node[:right], scope, known?(left) && left != 'record' && !(node[:right][:kind] == :array && @engine.user_value_type?(left)) ? left + '[]' : nil)
        if right.end_with?('[]')
          expression(node[:left], scope, right[0...-2])
        elsif known?(right) && right != 'null' && !Types.untyped_string?(node[:right]) && !%i[param subquery].include?(node[:right][:kind])
          raise Error.new('42809', 'op ANY/ALL (array) requires array on right side')
        end
        'boolean'
      when :array
        args = node[:args] || node[:elements] || node[:values] || []
        # A constructor has the type of its elements, which a cast around it
        # may convert. Only an element without a type takes one from outside. A
        # multidimensional constructor keeps the element type.
        element = wanted[0...-2] if wanted&.end_with?('[]') && @count.positive? && args.any? { |arg| !known?(expression(arg, scope)) && !null_literal?(arg) }
        text_elements(unify(args, scope, element).sub(/\[\]\z/, '') + '[]')
      when :row
        (node[:args] || node[:elements] || node[:values] || []).each { |arg| expression(arg, scope) }
        'record'
      when :subquery, :exists, :array_query
        columns = statement(node[:query], scope)
        (@subquery_outputs ||= {}.compare_by_identity)[node[:query]] = columns
        return 'boolean' if node[:kind] == :exists
        type = columns.first&.dig(:type) || UNKNOWN
        node[:kind] == :array_query && !type.end_with?('[]') ? text_elements(type + '[]') : type
      when :rollup, :cube, :grouping_sets
        node[:sets].flatten(1).each { |item| expression(item, scope) }
        UNKNOWN
      # A parameter takes no type from beyond its COLLATE that has no collation.
      when :collate then expression(node[:expr], scope, (wanted if @engine.send(:collatable_type?, wanted)))
      when :field
        type = expression(node[:expr], scope)
        fields = @engine.instance_variable_get(:@types)[type] || record_fields(node[:expr], scope)
        return UNKNOWN if !fields && [UNKNOWN, 'null', 'record'].include?(type)

        @engine.composite_field(fields, node[:name], type)[:type] || UNKNOWN
      when :subscript
        type = expression(node[:expr], scope)
        (node[:specs] || []).each { |spec| spec.each_value { |v| expression(v, scope, 'i32') if v.is_a?(Hash) } }
        (node[:specs] || []).any? { |spec| spec[:slice] } ? type : type.sub(/\[\]\z/, '')
      else
        node.each_value { |value| expression(value, scope) if value.is_a?(Hash) && value[:kind] }
        UNKNOWN
      end
    end

    def compare_each(operand, op, elements, scope)
      return [operand, *elements].each { |part| expression(part, scope) } if @count.zero?
      elements.each { |element| binary({ kind: :binary, op: op, left: operand, right: element }, scope, nil) }
    end

    # The operand types of a json operator differ, so neither side types a parameter on the other. An
    # accessor reads json and jsonb alike, and types neither side.
    def json_operator(op, left, right, lt, rt, scope)
      keys = JSON_KEYS[op]
      if known?(rt) && rt != 'null' && !keys.include?(rt) && !Types.untyped_string?(right)
        raise Error.new('42883', "operator does not exist: #{lt} #{op} #{rt}")
      end
      return op.end_with?('>>') ? 'text' : lt if JSON_ACCESSORS.include?(op)

      lt = expression(left, scope, 'jsonb') if left[:kind] == :param
      expression(right, scope, keys.first) if right[:kind] == :param && %w[? @? @@].include?(op) && (lt == 'jsonb' || !known?(lt) || lt == 'null' || Types.untyped_string?(left))
      op == '#-' ? 'jsonb' : 'boolean'
    end

    def binary(node, scope, wanted)
      op = node[:op].to_s.downcase
      left, right = node.values_at(:left, :right)
      if TEXT_OPERATORS.include?(op) || %w[and or].include?(op)
        target = TEXT_OPERATORS.include?(op) ? 'text' : 'boolean'
        types = [expression(left, scope, target), expression(right, scope, target)]
        if node[:escape]
          escape = expression(node[:escape], scope, 'text')
          raise Error.new('42883', 'LIKE ESCAPE requires text') if known?(escape) && escape != 'text'
        end
        raise Error.new(target == 'text' ? '42883' : '42804', "#{op} requires #{target}") if types.any? { |type| known?(type) && type != target && !(target == 'text' && type == 'bpchar') }
        return 'boolean'
      end
      # A parameter resolves after the operand beside it (functions.md §9.1).
      if left[:kind] == :param && !%i[param literal].include?(right[:kind])
        rt, lt = expression(right, scope), expression(left, scope)
      else
        lt, rt = expression(left, scope), expression(right, scope)
      end
      if %w[+ - * / %].include?(op) && [left, right].all? { |operand| Types.untyped_string?(operand) }
        raise Error.new('42725', "operator is not unique: unknown #{op} unknown")
      end
      if Types.untyped_string?(left)
        lt = rt if rt.end_with?('[]') || Types::RANGES.key?(rt)
        lt = op == '+' ? 'interval' : rt if %w[+ -].include?(op) && %w[timestamp timestamptz].include?(rt)
        lt = op == '+' ? 'interval' : 'time' if %w[+ -].include?(op) && rt == 'time'
      end
      if %w[+ -].include?(op)
        lt = UNKNOWN if Types.untyped_string?(left) && %w[date interval].include?(rt)
        rt = UNKNOWN if Types.untyped_string?(right) && %w[date interval].include?(lt)
      end
      if Types.untyped_string?(right)
        rt = lt if lt.end_with?('[]') || Types::RANGES.key?(lt)
        rt = op == '+' ? 'interval' : lt if %w[+ -].include?(op) && %w[timestamp timestamptz].include?(lt)
        rt = op == '+' ? 'interval' : 'time' if %w[+ -].include?(op) && lt == 'time'
      end
      return json_operator(op, left, right, lt, rt, scope) if JSON_KEYS.key?(op) && [left, right].any? { |arg| arg[:kind] == :param }

      # JSON deletion has heterogeneous operands; it does not use arithmetic's
      # common-type rule. Resolution still validates the operand in compile.
      if op == '-' && lt == 'jsonb'
        expression(right, scope, 'text') if right[:kind] == :param && !known?(rt)
        return 'jsonb'
      end
      return 'boolean' if %w[@? @@].include?(op) && lt == 'jsonb'
      if op == '||'
        # Two arrays, or an array and an element, meet at the common element type.
        if [lt, rt].any? { |type| type.end_with?('[]') } && lt != rt && [[left, lt], [right, rt]].all? { |arg, type| known?(type) && type != 'null' && !Types.untyped_string?(arg) && arg[:kind] != :param }
          return @engine.binary_type(op, lt, rt)
        end
        anchor = [lt, rt].find { |type| type.end_with?('[]') }
        # As in PostgreSQL, a constructor that only parameters fill is a text[] beside an element.
        anchor = 'text[]' if anchor == 'unknown[]' && [lt, rt].any? { |type| !type.end_with?('[]') }
        # Beside an array of other elements than numbers and booleans, PostgreSQL's text[] has no operator.
        if anchor && !(AggregateExecution::NUMERIC + %w[boolean text]).include?(anchor.delete_suffix('[]')) && [lt, rt].include?('unknown[]')
          return anchor unless @final
          raise Error.new('42883', "operator does not exist: #{lt} || #{rt}")
        end
        anchor ||= %w[jsonb bytea].find do |wanted_type|
          [lt, rt].include?(wanted_type) && [[left, lt], [right, rt]].all? { |arg, type| [wanted_type, UNKNOWN].include?(type) || arg[:kind] == :literal && arg[:untyped] }
        end
        anchor ||= 'text'
        [[left, lt], [right, rt]].each { |arg, type| expression(arg, scope, anchor) if arg[:kind] == :param || %i[array collate].include?(arg[:kind]) && !known?(type) }
        return anchor
      end
      # A bare parameter next to NULL has no numeric anchor. Wait for the
      # other occurrences to constrain it before reporting ambiguity.
      if %w[+ - * / %].include?(op) && [[left, lt], [right, rt]].all? { |arg, type| !known?(type) || typed_later?(arg) } &&
         [left, right].any? { |arg| arg[:kind] == :param } && [left, right].any? { |arg| arg[:kind] == :literal }
        raise Error.new('42725', 'operator is not unique') if @final
        return UNKNOWN
      end
      if left[:kind] == :param && right[:kind] == :param && [lt, rt].all? { |type| !known?(type) || Types::INTEGER_BITS.key?(type) }
        # Two bare integer parameters provide no local column context. A
        # narrower constraint at another occurrence does not replace i64 here.
        lt = expression(left, scope, 'i64')
        rt = expression(right, scope, 'i64')
      end
      if %w[= <> != < <= > >= is\ distinct\ from is\ not\ distinct\ from].include?(op)
        # Without an operand to type it, a parameter is an i64 (api.md §5).
        lt = rt = expression(left, scope, 'i64') if left[:kind] == :param && !known?(lt) && Types.untyped_string?(right)
        lt = rt = expression(right, scope, 'i64') if right[:kind] == :param && !known?(rt) && Types.untyped_string?(left)
      end
      # The type of NULL says nothing about a parameter, and a literal adapts to it or has no operator.
      lt = expression(left, scope, rt) if left[:kind] == :param && known?(rt) && !%w[record null].include?(rt) && !Types.untyped_string?(right)
      rt = expression(right, scope, lt) if right[:kind] == :param && known?(lt) && !%w[record null].include?(lt) && !Types.untyped_string?(left)
      # PostgreSQL reads a constructor that only parameters fill as text[], so its elements take a type beside a text[] alone.
      expression(left, scope, rt) if left[:kind] == :array && rt == 'text[]'
      expression(right, scope, lt) if right[:kind] == :array && lt == 'text[]'
      return 'boolean' if COMPARISONS.include?(op) && [left, right].any? { |arg| null_literal?(arg) }
      # A column without a type is one that does not exist, which a later pass reports.
      unless known?(lt) || known?(rt) || [left, right].any? { |arg| arg[:kind] == :column }
        lt = expression(left, scope, wanted || 'i64')
        rt = expression(right, scope, wanted || 'i64')
      end
      return 'boolean' if COMPARISONS.include?(op) || %w[? ?| ?&].include?(op)
      if %w[-> ->> #> #>>].include?(op) && known?(lt) && lt != 'null' && !%w[json jsonb].include?(lt) && !Types.untyped_string?(left)
        raise Error.new('42883', "operator does not exist: #{lt} #{op} #{rt}")
      end
      return 'text' if %w[->> #>>].include?(op)
      return lt if %w[-> #> #-].include?(op)
      begin
        @engine.binary_type(op, lt, rt)
      rescue Error => error
        raise unless error.sqlstate == '42804'
        raise Error.new('42883', "operator does not exist: #{lt} #{op} #{rt}")
      end
    end

    def null_literal?(node) = node[:kind] == :literal && node[:value].nil?

    # Values that are all NULL are text, as PostgreSQL's select_common_type decides.
    def null_text(type, nodes)
      !known?(type) && (@count.zero? || nodes.all? { |node| node[:kind] == :literal }) ? 'text' : type
    end

    def values_type(nodes, scope)
      # While the error of a statement is looked for, a parameter without a type is text as well.
      null_text(unify(nodes, scope, untyped: @settled ? 'text' : nil), nodes)
    rescue Error => error
      raise @engine.place_column_error(error, nodes, scope)
    end

    # Inputs that are compared, not unified, have no operator when their types do not match.
    # Parameters that nothing beside them types take the `untyped` type.
    def unify(nodes, scope, wanted = nil, comparison: false, untyped: nil)
      # Only parameters can absorb a new type hint in this metadata pass. A
      # parameterized subtree may still be revisited by several enclosing
      # constructors, so reuse its type for the same scope/hint/binding revision.
      @expression_types ||= {}.compare_by_identity if @count.positive?
      types = nodes.map { |node| expression(node, scope) }
      # A record does not take the composite type it is cast to.
      wanted = nil if types.include?('record') && @engine.record_type?(wanted)
      # Categories first: an array beside a non-array is 42804, before two arrays' 42846 (types.md §4).
      typed = types.select { |type| known?(type) && type != 'null' }
      if typed.any? { |type| type.end_with?('[]') } && (scalar = typed.find { |type| !type.end_with?('[]') })
        raise Error.new(comparison ? '42883' : '42804', "array and #{scalar} cannot be matched")
      end
      # A bare string literal takes the type the other inputs choose when that
      # type reads it (types.md §5 "At a common-type site").
      bare = nodes.each_index.select { |i| Types.untyped_string?(nodes[i]) }
      unless bare.empty? || bare.length == nodes.length
        chosen = types.each_index.reject { |i| bare.include?(i) }.map { |i| types[i] }.reduce(wanted || UNKNOWN) { |a, b| common(a, b, comparison: comparison) }
        bare.each { |i| types[i] = chosen } if known?(chosen) && @engine.site_literal_target?(chosen)
      end
      type = types.reduce(wanted || UNKNOWN) { |a, b| common(a, b, comparison: comparison) }
      # bpchar and text inputs take the first non-literal input's type (bpchar.md §5)
      if types.include?('bpchar') && types.all? { |t| %w[bpchar text].include?(t) || !known?(t) }
        first = nodes.each_index.find { |i| %w[bpchar text].include?(types[i]) && !(nodes[i][:kind] == :literal && nodes[i][:untyped]) }
        type = first ? types[first] : 'bpchar'
      end
      type = untyped if untyped && !known?(type) && nodes.any? { |node| node[:kind] == :param }
      # A result that is a container does not type a bare parameter (api.md §5).
      nodes = nodes.reject { |node| node[:kind] == :param } if untyped == 'text' && container?(type)
      nodes.each { |node| expression(node, scope, type) } if @count.positive? && known?(type)
      type
    end

    # The parameter below the signs of `node`, if that is all there is.
    def signed_param(node)
      operand = node
      operand = operand[:expr] || operand[:operand] while operand[:kind] == :unary && %w[- ~].include?(operand[:op].to_s)
      operand if !operand.equal?(node) && operand[:kind] == :param
    end

    def container?(type)
      type.end_with?('[]') || Types::RANGES.key?(type) || !@engine.instance_variable_get(:@types)[type].nil?
    end

    def common(left, right, comparison: false)
      left, right = left || UNKNOWN, right || UNKNOWN
      return right unless known?(left)
      return left unless known?(right)
      return left if left == right
      return left == 'record' ? right : left if comparison && [left, right].all? { |type| @engine.record_type?(type) && !type.end_with?('[]') }
      @engine.common_type(left, right)
    rescue Error => error
      raise unless comparison && %w[42804 42846].include?(error.sqlstate)
      raise Error.new('42883', "operator does not exist: #{left} = #{right}")
    end

    def known?(type) = type && ![UNKNOWN, 'unknown[]'].include?(type)

    def function(node, scope, wanted)
      name, args = node[:name].downcase, node[:args] || []
      if node[:within_group] && %w[mode percentile_disc percentile_cont].include?(name)
        args.each { |arg| expression(arg, scope, { param: 'f64', array: 'f64[]' }[arg[:kind]]) }
        type = expression(node[:within_group].first[:expr], scope)
        type = UNKNOWN if type == 'null'
        type = 'f64' if name == 'percentile_cont' && type != 'interval'
        type += '[]' if args.first && expression(args.first, scope).end_with?('[]')
        expression(node[:filter], scope, 'boolean') if node[:filter]
        return type
      end
      if %w[coalesce greatest least].include?(name)
        return unify(args, scope, untyped: 'text')
      end
      if %w[gcd lcm].include?(name) && args.length == 2 && args.any? { |arg| arg[:kind] == :param }
        types = args.map { |arg| expression(arg, scope) }
        2.times { |i| types[i] = expression(args[i], scope, known?(types[1 - i]) ? types[1 - i] : 'i64') if args[i][:kind] == :param && !known?(types[i]) }
        return Functions.return_type(name, types)
      end
      return ScalarEdges.modulo(node) { |operation| expression(operation, scope, wanted) } if name == 'mod' && args.length == 2 && !node[:arg_names]
      return json_function(node, name, args, scope) if node[:arg_names]&.any? && (JsonPathFunctions.function?(name) || JsonOperations::JSON_MUTATORS.include?(name))
      window_parameters(name, args, scope) if node[:over] && Functions::WINDOWS.include?(name)
      # Each argument of a hypothetical-set aggregate is compared with its sort key.
      if node[:within_group] && !node[:over]
        node[:within_group].zip(args) { |order, arg| expression(arg, scope, expression(order[:expr], scope)) if arg && arg[:kind] == :param }
      end
      types = args.map { |arg| expression(arg, scope) }
      args.each_with_index { |arg, index| types[index] = UNKNOWN if typed_later?(arg) }
      if @final && args.length == 1 && args.first[:kind] == :param && !known?(types.first) &&
         AggregateExecution::OVERLOADED_UNARY.include?(name)
        raise Error.new('42725', "function #{name}(unknown) is not unique")
      end
      dedicated = name == 'string_agg' ? [types.include?('bytea') ? 'bytea' : 'text'] : DEDICATED_ARGUMENTS[name]
      if dedicated
        if name.start_with?('json')
          fits = args.length <= dedicated.length && args.each_index.all? { |i| dedicated[i].nil? || !known?(types[i]) || types[i] == 'null' || Types.untyped_string?(args[i]) || types[i] == dedicated[i] }
          raise Error.new('42883', "function #{name} has no matching overload") unless fits
        end
        args.each_with_index do |arg, index|
          next unless (slot = dedicated[[index, dedicated.length - 1].min])
          types[index] = expression(arg, scope, slot) if arg[:kind] == :param && !known?(types[index])
          if Types.untyped_string?(arg)
            types[index] = slot
          end
        end
      end
      # These JSON image functions contextually type an untyped pretty flag.
      # Keep the actual cast in compile so invalid text retains its 22P02 error.
      if %w[array_to_json row_to_json].include?(name) && args.length == 2 &&
          (args[1][:kind] == :param && !known?(types[1]) || args[1][:kind] == :literal && (args[1][:value].nil? || Types.untyped_string?(args[1])))
        types[1] = expression(args[1], scope, 'boolean')
      end
      signatures = FunctionCatalog::SIGNATURES[name]
      if signatures
        candidates = signatures.select do |families, _result, promote, variadic, defaults|
          next false unless variadic ? args.length >= families.length - 1 : args.length.between?(families.length - defaults, families.length)
          types.each_with_index.all? do |type, i|
            family = families[[i, families.length - 1].min]
            !known?(type) || family_match?(family, type, promote, types) || name == 'div' && Functions.family(type) == 'integer'
          end
        end
        if candidates.empty? && (coerced = coerced_types(node, name, args, types, scope))
          return Functions.return_type(name, coerced)
        elsif candidates.empty?
          conflict = args.each_with_index.any? do |arg, index|
            arg[:kind] == :param && known?(types[index]) && signatures.none? do |signature|
              family = signature[0][[index, signature[0].length - 1].min]
              family_match?(family, types[index], signature[2], types)
            end
          end
          # A parameter an earlier occurrence typed selects overloads as a typed
          # argument does; only a parameter-only conflict is 42804.
          conflict &&= args.none? { |arg| arg[:kind] == :param && @first_typed[arg[:index] - 1] && @node_positions[arg] && (@first_typed[arg[:index] - 1] <=> @node_positions[arg]) == -1 }
          raise Error.new(conflict ? '42804' : '42883', "function #{name} has no matching overload")
        end
        args.each_with_index do |arg, index|
          next unless arg[:kind] == :param && !known?(types[index])
          choices = candidates.map { |signature| signature[0][[index, signature[0].length - 1].min] }.uniq
          if choices.include?('text')
            candidates.select! { |signature| signature[0][[index, signature[0].length - 1].min] == 'text' }
            choices = ['text']
          end
          if choices.length > 1
            raise Error.new('42725', "function #{name} is ambiguous") if @final
            next
          end
          family = choices.first
          next if family.start_with?('any')
          target = { 'integer' => 'i64', 'float' => 'f64' }.fetch(family, family)
          types[index] = expression(arg, scope, target)
        end
        polymorphic_parameters(name, args, types, candidates.first, scope) if candidates.length == 1
      end
      expression(node[:filter], scope, 'boolean') if node[:filter]
      window_expressions(node[:over], scope) if node[:over].is_a?(Hash)
      (node[:order_by] || []).each { |order| expression(order[:expr], scope) }
      types[0] = 'bytea' if name == 'string_agg' && types[1] == 'bytea' && (!known?(types[0]) || Types.untyped_string?(args[0]))
      type = text_elements(Functions.return_type(name, types))
      type == 'null' ? UNKNOWN : type
    end

    # The argument types of a call that matches no row as written but does with converted arguments (arg-coercion.md §4).
    def coerced_types(node, name, args, types, scope)
      return unless ArgCoercion.eligible?(node)
      sources = args.each_with_index.map { |arg, index| known?(types[index]) ? ArgCoercion.source(arg[:kind], arg[:untyped], types[index], arg[:value]) : [:unknown] }
      return unless (candidate = ArgCoercion.select(name, sources, types))
      types.each_with_index.map do |type, index|
        target = candidate.targets[index]&.first
        expression(args[index], scope, target) if target && args[index][:kind] == :param && !known?(type)
        target || type
      end
    rescue Error => error
      raise if @final || error.sqlstate != '42725'
    end

    # The JSON path functions and those that change a document take named arguments, in any order.
    def json_function(node, name, args, scope)
      slots = DEDICATED_ARGUMENTS.fetch(name)
      names = JsonPathFunctions.function?(name) ? %w[target path vars silent] : FunctionCatalog::ARGUMENTS.fetch(name).first.first
      args.each_with_index do |arg, index|
        given = node[:arg_names][index]
        expression(arg, scope, slots[given ? names.index(given) || 0 : index])
      end
      JsonPathFunctions.function?(name) ? JsonPathFunctions.result_type(name) : 'jsonb'
    end

    # A parameter bound to a variable of a path is text, whatever another occurrence says of it.
    def json_variables(node, scope)
      (node[:passing] || []).each do |binding|
        type = expression(binding[:expr], scope, binding[:expr][:kind] == :param ? 'text' : nil)
        @engine.send(:check_passing_type, binding, type)
      end
    end

    # Elements that nothing types are text, once no parameter can still type them.
    def text_elements(type) = type == 'unknown[]' && (@final || @count.zero?) ? 'text[]' : type

    # An ARRAY whose elements nothing types is an array of texts to a built-in function.
    def type_element_parameters(node, scope)
      name = node[:name]
      return unless node[:args]&.any? { |arg| arg[:kind] == :array }
      return unless FunctionCatalog::SIGNATURES.key?(name) || DEDICATED_ARGUMENTS.key?(name) || name == 'width_bucket'

      node[:args].each { |arg| expression(arg, scope, 'text[]') if arg[:kind] == :array && !known?(expression(arg, scope)) }
    end

    # A bare $N is an i32 as a bucket count, a position or an offset, and takes
    # the value's type as the default of lag and lead (window.md §4).
    def window_parameters(name, args, scope)
      integer = { 'ntile' => 0, 'nth_value' => 1, 'lag' => 1, 'lead' => 1 }[name]
      return unless integer
      expression(args[integer], scope, 'i32') if args[integer] && args[integer][:kind] == :param
      return unless %w[lag lead].include?(name) && args[2] && args[2][:kind] == :param
      value = expression(args[0], scope)
      expression(args[2], scope, value) if known?(value) && value != 'null'
    end

    # Dedicated resolvers' concrete slots (functions.md §9.1).
    DEDICATED_ARGUMENTS = {
      'date_trunc' => ['text', nil, 'text'],
      'timezone' => ['text', nil],
      'regexp_matches' => %w[text],
      'regexp_split_to_table' => %w[text],
      'jsonb_set' => %w[jsonb text[] jsonb boolean],
      'jsonb_insert' => %w[jsonb text[] jsonb boolean],
      'jsonb_set_lax' => %w[jsonb text[] jsonb boolean text],
      'json_object' => %w[text[] text[]],
      'jsonb_object' => %w[text[] text[]]
    }.merge(%w[jsonb_path_exists jsonb_path_match jsonb_path_query jsonb_path_query_array jsonb_path_query_first]
      .flat_map { |name| [name, "#{name}_tz"] }.to_h { |name| [name, %w[jsonb jsonpath jsonb boolean]] })
      .merge(%w[json jsonb].flat_map do |type|
        %w[each each_text array_elements array_elements_text object_keys to_record to_recordset].map { |name| ["#{type}_#{name}", [type]] } +
          %w[populate_record populate_recordset].map { |name| ["#{type}_#{name}", [nil, type]] }
      end.to_h)
      .merge(%w[bool_and bool_or every].to_h { |name| [name, %w[boolean]] })
      .merge(AggregateExecution::PAIRS.to_h { |name| [name, %w[f64 f64]] }).freeze

    # A polymorphic slot takes the type the other arguments fix; with nothing
    # to fix it an anycompatible family is text and a strict one 42804.
    def polymorphic_parameters(name, args, types, signature, scope)
      families = signature[0]
      slot = ->(index) { families[[index, families.length - 1].min] }
      element = range = nil
      types.each_with_index do |type, index|
        next unless known?(type)
        case slot.call(index)
        when 'anyarray', 'anycompatiblearray' then element ||= type.delete_suffix('[]') if type.end_with?('[]')
        when 'anyelement', 'anycompatible' then element ||= type
        when 'anyrange' then range ||= type
        end
      end
      compatible = families.any? { |family| family.start_with?('anycompatible') }
      element ||= 'text' if compatible
      args.each_with_index do |arg, index|
        next unless arg[:kind] == :param && !known?(types[index])
        family = slot.call(index)
        target = case family
                 when 'anyarray', 'anycompatiblearray' then element && element + '[]'
                 when 'anyelement', 'anycompatible' then element
                 when 'anyrange' then range
                 else next
                 end
        if target
          types[index] = expression(arg, scope, target)
        elsif @final
          raise Error.new('42804', "could not determine polymorphic type for #{name}")
        end
      end
    end

    def family_match?(family, type, promote, types)
      return true if %w[any anycompatible].include?(family)
      return type.end_with?('[]') if %w[anyarray anycompatiblearray].include?(family)
      return Types::RANGES.key?(type) if family == 'anyrange'
      actual = Functions.family(type)
      actual == family || actual == 'bpchar' && family == 'text' || promote && family == 'decimal' && actual == 'integer' && types.include?('decimal')
    end

    def window_expressions(window, scope)
      (window[:partition_by] || []).each { |expr| expression(expr, scope) }
      (window[:order_by] || []).each { |order| expression(order[:expr], scope) }
      @engine.check_frame(window[:frame], window[:base] ? nil : window[:order_by] || []) if window[:frame]
    end
  end

  module Bindings
    def parameter_binding_schema
      [@tables.map { |name, table| [name, table[:columns].object_id] },
       @types.map { |name, fields| [name, fields.object_id] },
       @views.map { |name, view| [name, view.object_id] }, @stored_definitions, @enums, @domains]
    end

    # A cache hit needs only to validate the saved catalog identities. Building
    # another inventory would allocate one pair for every visible object even
    # when a prepared statement's binding types are unchanged.
    def parameter_binding_schema_current?(schema)
      tables, types, views, definitions, enums, domains = schema
      return false unless definitions.equal?(@stored_definitions) && enums.equal?(@enums) && domains.equal?(@domains)
      return false unless tables.length == @tables.length && types.length == @types.length && views.length == @views.length
      tables.all? { |name, identity| (table = @tables[name]) && table[:columns].object_id == identity } &&
        types.all? { |name, identity| (fields = @types[name]) && fields.object_id == identity } &&
        views.all? { |name, identity| (view = @views[name]) && view.object_id == identity }
    end

    def query_metadata(statement, outer = [], planned: false)
      binding = ParameterBindings.new(self, statement)
      columns = binding.query_columns(statement, outer, parameter_types: @native_binding_types)
      { columns: columns, correlated: binding.correlated, external_columns: binding.external_columns }
    rescue Error => error
      raise part_error(statement, outer, planned: planned) || error
    end

    # What is wrong within a part of a query comes before how its parts fit together. `outer` has the
    # columns around the query with their levels. A query is planned for this once, however many of the
    # queries around it ask, or the work would double with each level of nesting. What its own plan
    # refuses is the error, in whatever form the planner has put the query.
    def part_error(query, outer, planned: false)
      known = @underway.part_errors
      return known[query] if known && (planned || known.key?(query))
      # A plan does not know the columns that a LATERAL item may not name.
      return if outer.any? { |column| column[:lateral_refused] }

      @underway.part_errors ||= {}.compare_by_identity
      @underway.part_errors[query] = nil
      scopes = outer.group_by { |column| column[:binding_scope] }.sort.map { |_, columns| [columns, []] }
      uncharged { planning_scope(outer: scopes) { QueryPlanner.new(self, @params).plan(query) } }
      nil
    rescue Error => error
      # Planning that ran out of a limit found nothing wrong.
      @underway.part_errors[query] = error unless %w[54P01 54P05].include?(error.sqlstate)
    ensure
      @underway.part_errors = known
    end

    # The first error within a subquery of a value, which is written outside of any row.
    def subquery_error(node)
      children = node.is_a?(Hash) ? node.except(:query).values : node
      return unless children.is_a?(Array)

      children.each do |child|
        error = subquery_error(child)
        return error if error
      end
      part_error(node[:query], []) if node.is_a?(Hash) && node[:query]
    end

    def dispatch(statement)
      return super if @native_binding_active
      owns_binding = true
      @native_binding_plans ||= {}.compare_by_identity
      entry = @native_binding_plans[statement]
      if entry && entry[1].instance_variable_get(:@engine).equal?(self) &&
         (entry[1].count.zero? || parameter_binding_schema_current?(entry[0]))
        binding = entry[1]
      else
        binding = ParameterBindings.new(self, statement)
        binding.validate_schema_parameters
        binding.resolve
        StatementMemory.make_room(@native_binding_plans, statement)
        schema = parameter_binding_schema unless binding.count.zero?
        @native_binding_plans[statement] = [schema, binding]
      end
      @params = binding.admit(@params)
      @native_binding_types = binding.types
      @native_binding_active = true
      super
    ensure
      if owns_binding
        @native_binding_active = false
        @native_binding_types = nil
      end
    end

    # The parameters keep the types that the statement gave them, which their values do not tell.
    def resolution_error(statement, error)
      bound = @native_binding_types
      @native_binding_types ||= @native_binding_plans&.[](statement)&.last&.types
      super
    ensure
      @native_binding_types = bound
    end

    def compile(node, columns)
      if node[:kind] == :param && @native_binding_types
        index = node[:index] - 1
        raise @native_binding_error if @native_binding_error&.sqlstate == '42725' && @native_binding_types[index] == ParameterBindings::UNKNOWN

        return Expression.new(kind: :param, type: @native_binding_types[index], value: index)
      end
      super
    end
  end
  Engine.prepend(Bindings)
end
