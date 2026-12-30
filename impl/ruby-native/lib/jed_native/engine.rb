# frozen_string_literal: true

module JedNative
  # A resolved expression contains Ruby values and column offsets. Runtime
  # compilation uses trusted templates; SQL text/values never become Ruby source
  # and names never become method dispatch on a host object.
  Expression = Struct.new(:kind, :type, :value, :args, :extra, keyword_init: true)
  Relation = Struct.new(:columns, :rows, keyword_init: true)

  class Engine
    include Meter

    attr_reader :tables, :cost, :max_scalar_bytes
    attr_accessor :max_cost
    attr_accessor :lifetime_max_cost
    def max_scalar_bytes=(amount)
      @max_scalar_bytes = amount.positive? ? amount : 64 * 1024 * 1024
    end

    def initialize(environment: nil, max_cost: 0, lifetime_max_cost: 0, max_scalar_bytes: 64 * 1024 * 1024, **options)
      raise Error.new('0A000', "unsupported settings: #{options.keys.join(', ')}") unless options.empty?
      @environment = environment
      @tables, @views, @types, @sequences = {}, {}, {}, {}
      @cost, @max_cost, @max_scalar_bytes = 0, max_cost, max_scalar_bytes
      self.max_scalar_bytes = max_scalar_bytes
      @session_cost, @lifetime_max_cost = Meter::SessionCost.new(0), lifetime_max_cost
      @params, @ctes, @outer = [], {}, []
      @transaction, @failed, @dirty = nil, false, false
      @savepoints = []
      @changed_domains, @redefined_domains = [], []
      @closed = false
    end

    def refuse_in_aborted_transaction(statement)
      return unless @failed && !%i[rollback rollback_to commit].include?(statement[:kind])
      raise Error.new('25P02', 'transaction is aborted')
    end

    def run(statement, params = [])
      raise Error.new('55000', 'database is closed') if @closed
      cost_exhausted if @lifetime_max_cost.positive? && @session_cost.total >= @lifetime_max_cost
      session_start = @session_cost.total
      @cost, @scalar_bytes, @params = 0, 0, params
      @statement_clock, @uuid_counter = nil, 0
      @running_statement = statement
      @queued_references = []
      refuse_in_aborted_transaction(statement)
      raise Error.new('25001', 'already in transaction') if statement[:kind] == :begin && @transaction
      before = snapshot
      previous_dirty = @dirty
      begin
        executed = statement[:kind] == :explain && statement[:analyze] ? statement[:statement] : statement
        if @read_only && !temporary_statement?(statement) && !%i[explain select values set_operation setop with commit rollback rollback_to savepoint release].include?(executed[:kind])
          raise StatementTags.read_only_error(statement)
        end
        result = dispatch(statement)
        settle_queued_references
        check_statement_memory(statement)
        apply_temp_commit_actions if !@transaction && !@read_only
        # A frozen reader already captured prepared catalog/index metadata.
        # Eager reads can also reuse a completed refresh, within the same
        # catalog and immutable host-function environment. Changed catalogs,
        # transactions and statements that dirty them retain the write path.
        skip_refresh = @native_cursor && !@dirty
        if !skip_refresh && !@dirty && !@transaction && @native_refreshed_tables.equal?(@tables) &&
           @native_refreshed_types.equal?(@types) && @native_refreshed_environment.equal?(@environment)
          skip_refresh = case statement[:kind]
                         when :select, :values, :set_operation, :setop, :with then true
                         else false
                         end
        end
        refresh_primary_indexes unless skip_refresh
        persist if @dirty && !@transaction
        unless skip_refresh
          @native_refreshed_tables, @native_refreshed_types, @native_refreshed_environment = @tables, @types, @environment
        end
        Result.new(columns: result.columns, column_types: result.column_types.map { |type| Types.result_name(type) },
                   rows: result.rows, rows_affected: result.rows_affected, cost: @cost)
      rescue StandardError => error
        restore(before)
        @dirty = previous_dirty
        @failed = true if @transaction
        unresolved = resolution_error(statement, error)
        raise unless unresolved
        @cost, @session_cost.total = 0, session_start
        raise unresolved
      end
    end

    # A statement resolves whole before it runs, but this executor resolves each
    # clause as it reaches it. After an error, planning the statement tells
    # whether it resolves at all: if not, that error is the statement's, ahead of
    # one an earlier clause raised, and none of the work before it is owed.
    def resolution_error(statement, error)
      return nil unless error.is_a?(Error) && @cost.positive? && PLANNED_KINDS.include?(statement[:kind])
      return nil if error.sqlstate.start_with?('23', '54P', '57')
      QueryPlanner.new(self, @params).plan(statement)
      nil
    rescue Error => found
      return error if error.sqlstate.start_with?('42') || found.sqlstate == error.sqlstate
      # The planner does not model every statement that runs, and a constraint is
      # checked on a value, never while resolving.
      found unless found.sqlstate.start_with?('0A', '23')
    end
    PLANNED_KINDS = %i[select values set_operation setop with insert update delete merge].freeze

    def consume_scalar_bytes(amount)
      @scalar_bytes += amount
      if @max_scalar_bytes.positive? && @scalar_bytes > @max_scalar_bytes
        raise Error.new('54P04', 'scalar allocation limit exceeded')
      end
    end

    # A write whose WITH runs first.
    def with_mutation(stmt)
      previous_ctes = @ctes
      @ctes = @ctes.dup
      materialize_ctes(stmt)
      result = nested_execution { dispatch(stmt.reject { |key, _| key == :with }) }
      guard_statement_total
      result
    ensure
      @ctes = previous_ctes
    end

    def dispatch(stmt)
      return with_mutation(stmt) if stmt[:with] && %i[insert update delete merge].include?(stmt[:kind])
      case stmt[:kind]
      when :select, :values, :set_operation, :setop, :with
        rel = select(stmt)
        Result.new(columns: rel.columns.map { |c| c[:name] }, column_types: rel.columns.map { |c| c[:type] }, rows: rel.rows)
      when :create_table
        # The name and ON COMMIT come before anything the definition says of its columns.
        unless stmt[:query]
          taken = relation_exists?(stmt[:name])
          return Result.new if taken && stmt[:if_not_exists]
          raise Error.new('42P16', 'ON COMMIT requires a temporary table') if stmt[:on_commit] && !stmt[:temporary]
          raise Error.new('42P07', "relation #{stmt[:name]} already exists") if taken
        end
        create_table(stmt)
      when :drop_table then drop_table(stmt)
      when :insert then insert(stmt)
      when :update then update(stmt)
      when :delete then delete(stmt)
      when :merge then merge(stmt)
      when :truncate then truncate(stmt)
      when :create_aggregate, :drop_aggregate then change_aggregate(stmt)
      when :create_cast, :drop_cast then change_cast(stmt)
      when :create_operator, :drop_operator then change_operator(stmt)
      when :create_function, :alter_function, :drop_function then change_function(stmt)
      when :create_index then create_index(stmt)
      when :drop_index then drop_index(stmt)
      when :create_view then create_view(stmt)
      when :drop_view then drop_view(stmt)
      when :create_matview then create_matview(stmt)
      when :refresh_matview then refresh_matview(stmt)
      when :drop_matview then drop_matview(stmt)
      when :alter_matview then alter_matview(stmt)
      when :begin
        raise Error.new('25001', 'already in transaction') if @transaction
        @transaction = snapshot
        @dirty = false
        Result.new
      when :commit
        if @failed
          restore(@transaction) if @transaction
          @dirty = false
        else
          persist if @dirty
        end
        @transaction, @failed, @savepoints = nil, false, []
        Result.new
      when :rollback
        restore(@transaction) if @transaction
        @transaction, @failed, @dirty, @savepoints = nil, false, false, []
        Result.new
      when :savepoint
        raise Error.new('25P01', 'SAVEPOINT outside transaction') unless @transaction
        @savepoints << [stmt[:name], snapshot, @dirty]
        Result.new
      when :rollback_to, :release
        raise Error.new('25P01', 'savepoint outside transaction') unless @transaction
        index = @savepoints.rindex { |entry| entry[0] == stmt[:name] }
        raise Error.new('3B001', 'unknown savepoint') unless index
        if stmt[:kind] == :rollback_to
          restore(@savepoints[index][1])
          @dirty, @failed = @savepoints[index][2], false
          @savepoints = @savepoints.take(index + 1)
        else
          @savepoints = @savepoints.take(index)
        end
        Result.new
      when :create_type
        name = stmt[:name]
        raise Error.new('42710', "type #{name} exists") if @types.key?(name)
        @types = @types.merge(name => stmt[:fields] || stmt[:columns])
        catalog_changed
        Result.new
      when :drop_type
        raise Error.new('42704', 'type does not exist') unless @types.key?(stmt[:name]) || stmt[:if_exists]
        @types = @types.reject { |name, _| name == stmt[:name] }
        catalog_changed
        Result.new
      when :create_sequence then create_sequence(stmt)
      when :drop_sequence
        raise Error.new('42P01', 'sequence does not exist') unless @sequences.key?(stmt[:name]) || stmt[:if_exists]
        @sequences = @sequences.reject { |name, _| name == stmt[:name] }
        catalog_changed
        Result.new
      else raise Error.new('0A000', "statement #{stmt[:kind]} is not implemented")
      end
    end

    def snapshot = [@tables.dup, @views.dup, @types.dup, @sequences.transform_values(&:dup)]
    def transaction_open? = !@transaction.nil?
    def restore(state)
      @tables, @views, @types = state.take(3).map(&:dup)
      @sequences = state[3].transform_values(&:dup)
    end
    def persist
      @dirty = false
      @changed_domains, @redefined_domains = [], []
    end

    # A catalog, sequence or statistics mutation of `relation`, or of an object of main when nil. It
    # commits even when it leaves every value as it was (transactions.md §2.1). Statistics and a
    # sequence's counter are no part of the schema a commit event reports (change-notifications.md §2.1).
    def catalog_changed(relation = nil, schema: true)
      @dirty = true
      return if relation && relation[:temporary]

      @changed_domains |= [relation && relation[:database]]
      @redefined_domains |= [relation && relation[:database]] if schema
    end

    # A statement changed at least one row of `relation`. The commit happens also when later statements
    # undo it and leave the row store as it was, as an emptied table does (transactions.md §2.1).
    def rows_changed(relation) = catalog_changed(relation, schema: false)
    def close = (@closed = true)

    def table(name)
      stored = @tables[name] || @tables[name.to_s.sub(/\Amain\./, '')]
      return stored if stored
      raise Error.new('42809', "relation #{name} is not a table") if @views.key?(name)
      raise Error.new('42P01', "relation #{name} does not exist", subject: name)
    end

    def table_columns(table, name = table[:name])
      primary = table[:constraints]&.find { |constraint| constraint[:kind] == :primary_key }&.dig(:columns) || []
      table[:columns].each_with_index.map do |column, i|
        { name: column[:name], table: name, type: column[:type], source_ordinal: i,
          whole_name: column[:name], whole_not_null: column[:nullable] == false || primary.include?(column[:name]) }
      end
    end

    def create_table(stmt)
      name = stmt[:name]
      if relation_exists?(name)
        return Result.new if stmt[:if_not_exists]
        raise Error.new('42P07', "relation #{name} already exists")
      end
      if stmt[:query]
        rel = select(stmt[:query])
        raise Error.new('42P16', 'anonymous record columns cannot be stored') if rel.columns.any? { |c| c[:type] == 'record' || c[:type] == 'record[]' }
        cols = rel.columns.map { |c| { name: c[:name], type: c[:type], nullable: true } }
        rows = stmt[:with_no_data] ? [] : rel.rows
      else
        cols = stmt.fetch(:columns).map do |column|
          c = column.dup
          c[:type] = Types.normalize(c[:type])
          validate_column_type(c)
          raise Error.new('0A000', 'identity columns are not implemented') if c[:identity]
          c[:nullable] = false if c[:primary_key]
          c
        end
        rows = []
      end
      raise Error.new('42701', 'duplicate column') unless cols.map { |c| c[:name] }.uniq.length == cols.length
      constraints = (stmt[:constraints] || []).dup
      cols.each do |c|
        constraints << { kind: :primary_key, columns: [c[:name]] } if c[:primary_key]
        constraints << { kind: :unique, columns: [c[:name]], name: c[:unique_name] } if c[:unique]
        (c[:checks] || []).each { |expr| constraints << (expr[:kind] == :check ? expr : { kind: :check, expr: expr }) }
        constraints << c[:references].merge(kind: :foreign_key, columns: [c[:name]]) if c[:references]
      end
      constraints = Marshal.load(Marshal.dump(constraints))
      raise Error.new('42P16', 'multiple primary keys') if constraints.count { |c| c[:kind] == :primary_key } > 1
      constraints.each do |constraint|
        (constraint[:columns] || []).each do |column|
          c = cols.find { |candidate| candidate[:name] == column }
          raise Error.new('42703', "unknown column #{column}") unless c
          c[:nullable] = false if constraint[:kind] == :primary_key
        end
      end
      cols.each do |column|
        record_default(column, column[:default]) if column[:default] && !column[:identity]
      end
      t = { name: name, columns: cols, rows: rows, rowids: (0...rows.length).to_a, next_rowid: rows.length,
            constraints: constraints, indexes: [], temporary: stmt[:temporary] }
      validate_definition(t)
      @tables[name] = t
      catalog_changed(t.merge(database: stmt[:native_database]))
      Result.new
    end

    def drop_table(stmt)
      names = stmt[:names] || [stmt[:name]]
      names.each do |name|
        raise Error.new('42P01', "relation #{name} does not exist") unless @tables.key?(name) || stmt[:if_exists]
        @tables.each do |child_name, child|
          next if names.include?(child_name)
          dependencies = child[:constraints].select { |c| c[:kind] == :foreign_key && c[:table] == name }
          next if dependencies.empty?
          raise Error.new('2BP01', 'foreign key depends on table') unless stmt[:cascade]
          @tables[child_name] = child.merge(constraints: child[:constraints] - dependencies)
        end
        dropped = @tables.delete(name)
        catalog_changed(dropped) if dropped
      end
      Result.new
    end

    def create_view(stmt)
      raise Error.new('42P07', 'relation already exists') if @tables.key?(stmt[:name]) || (@views.key?(stmt[:name]) && !stmt[:replace])
      select(stmt[:query])
      @views[stmt[:name]] = stmt
      catalog_changed
      Result.new
    end

    def drop_view(stmt)
      raise Error.new('42P01', 'view does not exist') unless @views.key?(stmt[:name]) || stmt[:if_exists]
      @views.delete(stmt[:name])
      catalog_changed
      Result.new
    end

    def create_index(stmt)
      t = table(stmt[:table])
      unless stmt[:name]
        base = "#{t[:name]}_#{(stmt[:elements] || []).map { |e| e.dig(:expr, :name) || 'expr' }.join('_')}_idx"
        name, suffix = base, 0
        while relation_exists?(name)
          suffix += 1
          name = "#{base}#{suffix}"
        end
        stmt = stmt.merge(name: name)
      end
      if relation_exists?(stmt[:name])
        return Result.new if stmt[:if_not_exists]
        raise Error.new('42P07', 'index exists')
      end
      raise Error.new('0A000', 'only btree indexes are implemented') if stmt[:method] && stmt[:method] != 'btree'
      scope = table_columns(t)
      (stmt[:elements] || []).each { |element| validate_index_expression(element[:expr], scope) }
      if stmt[:where]
        validate_index_predicate(stmt[:where], scope)
        compile_filter(stmt[:where], scope)
      end
      scan_index_build(t, stmt)
      @tables[t[:name]] = t.merge(indexes: t[:indexes] + [stmt])
      catalog_changed(t)
      Result.new
    end

    def assign(value, column, source = nil)
      target = column[:type]
      source_type = source&.type || Types.infer(value)
      literal = source && %i[literal param].include?(source.kind)
      numeric = %w[i16 i32 i64 decimal f32 f64]
      unless source_type == target || literal || source_type == 'record' || (source_type.end_with?('[]') && target.end_with?('[]')) || (numeric.include?(source_type) && numeric.include?(target)) || %w[null unknown].include?(source_type) || source_type == 'jsonb' && target == 'json' ||
             source_type == 'bpchar' && target == 'text'
        raise Error.new('42804', "cannot assign #{source_type} to #{target}")
      end
      if value.nil?
        raise Error.new('23502', "null value in column #{column[:name]} violates not-null constraint", column_name: column[:name]) if column[:nullable] == false
        return nil
      end
      result = cast_value(value, target, source_type: source_type)
      mod = column[:type_mod] || column[:typmod]
      if mod && target == 'decimal' && result.respond_to?(:round)
        precision, scale = mod.is_a?(Hash) ? [mod[:precision], mod[:scale]] : Array(mod)
        result = Types.coerce_decimal(result, precision, scale)
      elsif mod && target == 'text'
        max = mod.is_a?(Hash) ? mod[:precision] : Array(mod).first
        if result.sub(/ +\z/, '').length > max
          raise Error.new('22001', "value too long for type varchar(#{max}) in column #{column[:name]}", data_type_name: "varchar(#{max})", column_name: column[:name])
        end
        result = result[0, max]
      end
      result
    end

    def validate_column_type(column)
      validate_type(column[:type], column[:type_mod])
    rescue Error => error
      error.position ||= SourcePosition.of(column) if error.sqlstate == '42704'
      raise
    end

    # The type a statement writes, a domain included.
    def require_type(type, modifier = nil)
      validate_type(type, modifier) unless domain_type(type.delete_suffix('[]'))
    end

    # A cast's type is looked up before its operand resolves. Its modifier is read with the cast.
    def require_cast_type(node)
      type = Types.normalize(node[:type])
      require_type(type) unless type.delete_suffix('[]') == 'record'
    end

    def validate_type(type, modifier = nil)
      scalar = %w[i16 i32 i64 f32 f64 decimal boolean text bpchar bytea uuid date time timestamp timestamptz interval json jsonb jsonpath]
      if type.end_with?('[]')
        reject_range_array(type)
        validate_type(type[0...-2])
      elsif !scalar.include?(type) && !Types::RANGES.key?(type) && !@types.key?(type)
        raise Error.new('42704', "type #{type} does not exist")
      end
      return unless modifier
      precision = modifier.is_a?(Hash) ? modifier[:precision] : modifier[0]
      scale = modifier.is_a?(Hash) ? modifier[:scale] : modifier[1]
      case type
      when 'decimal'
        Types.check_decimal_typmod(precision, scale)
      when 'text'
        raise Error.new('22023', 'invalid text length') unless precision && precision.between?(1, 10_485_760)
      when 'bpchar'
        raise Error.new('22023', 'length for type char must be at least 1', placed: true) if precision < 1
        raise Error.new('22023', 'length for type char cannot exceed 10485760', placed: true) if precision > 10_485_760
      when 'timestamp', 'timestamptz', 'time', 'interval'
        raise Error.new('22023', 'invalid temporal precision') if precision && !precision.between?(0, 6)
      else raise Error.new('0A000', "a type modifier is not supported for type #{type}") # layout-classes.md §13.1
      end
    end

    def create_sequence(stmt)
      raise Error.new('42P07', 'sequence exists') if @sequences.key?(stmt[:name])
      options = stmt[:options] || stmt
      @sequences[stmt[:name]] = { value: options[:start] || 1, increment: options[:increment] || 1, called: false }
      catalog_changed
      Result.new
    end

    def sequence_value(name, operation, value = nil, called = true)
      sequence = @sequences[name] || raise(Error.new('42P01', "sequence #{name} does not exist"))
      case operation.to_s
      when 'nextval'
        charge_checked
        sequence[:value] += sequence[:increment] if sequence[:called]
        sequence[:called] = true
        @last_sequence = name
        @dirty = true
      when 'currval'
        raise Error.new('55000', 'sequence has not been used') unless sequence[:called]
      when 'setval'
        sequence[:value], sequence[:called] = value, called
        @dirty = true
      end
      sequence[:value]
    end

    def materialize_ctes(stmt)
      (stmt[:with] || stmt[:ctes] || []).each do |cte|
        raise Error.new('0A000', 'recursive SEARCH/CYCLE is not implemented') if cte[:search] || cte[:cycle]
        body = cte[:query]
        if stmt[:recursive] && %i[set_operation setop].include?(body[:kind]) && body[:op] == 'union'
          rel = select(body[:left])
          rel.columns = rel.columns.zip(cte[:columns]).map { |c, n| c.merge(name: n || c[:name]) } if cte[:columns]
          all_rows = rel.rows.dup
          seen = all_rows.to_h { |r| [r, true] }
          until rel.rows.empty?
            @ctes[cte[:name]] = rel
            next_rel = select(body[:right])
            next_rows = next_rel.rows
            next_rows = next_rows.reject { |r| seen[r] }.uniq unless body[:all]
            next_rows.each { |r| seen[r] = true } unless body[:all]
            all_rows.concat(next_rows)
            rel = Relation.new(columns: rel.columns, rows: next_rows)
          end
          rel = Relation.new(columns: rel.columns, rows: all_rows)
        elsif %i[insert update delete merge].include?(body[:kind])
          result = dispatch(body)
          rel = Relation.new(columns: result.columns.zip(result.column_types).map { |n, t| { name: n, type: t } }, rows: result.rows)
        else
          rel = select(body)
        end
        if cte[:columns]
          rel.columns = rel.columns.zip(cte[:columns]).map { |c, name| c.merge(name: name || c[:name]) }
        end
        @ctes[cte[:name]] = rel
      end
    end

    # The query a WITH applies to, or nil for a statement without one. One object
    # per statement, since the read plans are cached by identity.
    def with_body(stmt)
      return stmt[:query] if stmt[:kind] == :with
      return nil if (stmt[:with] || stmt[:ctes] || []).empty?
      @native_with_bodies ||= {}.compare_by_identity
      @native_with_bodies.shift if @native_with_bodies.length >= 64 && !@native_with_bodies.key?(stmt)
      @native_with_bodies[stmt] ||= stmt.reject { |key, _| %i[with ctes recursive].include?(key) }
    end

    def select_window_bounds(stmt)
      offset = stmt[:offset] ? evaluate(compile(stmt[:offset], []), []) || 0 : 0
      limit = stmt[:limit] ? evaluate(compile(stmt[:limit], []), []) : nil
      raise Error.new('2201X', 'negative OFFSET') if offset.negative?
      raise Error.new('2201W', 'negative LIMIT') if limit && limit.negative?
      [offset, limit]
    end

    # The rows of a FROM item that is neither a table nor a query.
    def source_relation(source)
      case source[:kind]
      when :function, :call, :srf
        call = source[:expr] || source[:call] || source
        name = call[:name]
        args = (call[:args] || []).map { |a| evaluate(source_expression(a), []) } if name == 'unnest'
        case name
        when 'generate_series'
          rel = generate_series(call)
        when 'unnest'
          raise Error.new('42883', 'unnest requires an array') if args.empty?
          values = args.first
          items = values.respond_to?(:elements) ? values.elements : Array(values)
          memory_owner = query_memory_owner if @query_memory
          rows = items.map do |value|
            charge
            row = [value]
            query_memory_add_row(memory_owner, row) if @query_memory
            row
          end
          rel = Relation.new(columns: [{ name: name, type: Types.infer(items.find { |v| !v.nil? }) }], rows: rows)
          query_memory_attach(rel, memory_owner) if @query_memory
        else
          raise Error.new('42809', 'window function in FROM') if WindowExecution::WINDOW_ARITIES.key?(name)
          raise misplaced_aggregate(call, 'aggregate in FROM') if Functions.aggregate_call?(call)
          expression = source_expression(call)
          raise Error.new('42P10', 'too many column aliases') if (source[:columns] || source[:column_aliases] || []).length > 1
          value = evaluate(expression, [])
          charge
          rel = Relation.new(columns: [{ name: name, type: expression.type }], rows: [[value]])
          if @query_memory
            memory_owner = query_memory_owner
            query_memory_add_row(memory_owner, [value])
            query_memory_attach(rel, memory_owner)
          end
        end
      else raise Error.new('0A000', "FROM #{source[:kind]} is not implemented")
      end
      alias_name = source[:alias] || source[:name]
      column_names = source[:columns] || source[:column_aliases]
      columns = rel.columns.each_with_index.map do |c, i|
        name = column_names&.dig(i) || (source[:kind] == :function && rel.columns.length == 1 ? source[:alias] : nil) || c[:name]
        type = %w[unknown null].include?(c[:type]) ? 'text' : c[:type]
        c.merge(table: RelationFields.qualifier(source, c), name: name, type: type, source_ordinal: i)
      end
      result = Relation.new(columns: columns, rows: rel.rows)
      query_memory_transfer(rel, result) if @query_memory
      result
    end

    def lateral_source_dependency?(source, columns)
      if source[:kind] == :join_group
        (source[:from] + source[:joins].map { |item| item[:relation] }).any? { |item| lateral_source_dependency?(item, columns) }
      elsif source[:lateral] && source[:query]
        begin
          source_uses_columns?(source[:query], columns)
        rescue Error => error
          # Several outer columns can share the name of a local slot.
          # Only the scoped binder can decide that ambiguity.
          raise unless error.sqlstate == '42702'
          prefix = (@join_group_outer || []).flat_map(&:first)
          query_metadata(source[:query], @outer.flat_map(&:first) + prefix + columns)[:correlated]
        end
      elsif source[:lateral] || %i[function call srf json_table].include?(source[:kind])
        source_uses_columns?(source[:query] || source[:expr] || source.reject { |key, _| key.to_s.start_with?('native_') }, columns)
      else
        false
      end
    end

    def source_uses_columns?(node, columns)
      case node
      when Array then node.any? { |item| source_uses_columns?(item, columns) }
      when Hash
        if node[:kind] == :column
          unless node[:table]
            prefix = (@join_group_outer || []).flat_map(&:first)
            matches = (prefix + columns).select { |column| column[:name] == node[:name] && !column[:qualified_only] }
            raise Error.new('42702', "ambiguous column #{node[:name]}") if matches.length > 1
          end
          columns.any? { |column| column[:name] == node[:name] && (!node[:table] || column[:table] == node[:table]) }
        else
          node.values.any? { |value| source_uses_columns?(value, columns) }
        end
      else false
      end
    end

    def expand_stars(projections, columns)
      if columns.empty? && projections.any? { |projection| projection.dig(:expr, :kind) == :star }
        raise Error.new('42601', 'SELECT * with no tables specified is not valid')
      end
      projections.flat_map do |projection|
        expr = projection[:expr]
        if expr[:kind] == :star
          selected = columns.each_index.select { |i| !columns[i][:star_hidden] && (expr[:table] ? columns[i][:table] == expr[:table] : !columns[i][:qualified_only]) }
          selected = selected.sort_by { |i| columns[i][:source_ordinal] || 0 } if expr[:table]
          next outer_star(expr) if expr[:table] && selected.empty?
          selected.map do |i|
            c = columns[i]
            { expr: { kind: :column, table: c[:table], name: c[:name], native_ordinal: i }, alias: c[:name] }
          end
        else
          [projection]
        end
      end
    end

    # The star of a relation an enclosing query reads.
    def outer_star(star)
      @outer.reverse_each do |scope, _|
        found = scope.select { |column| column[:table] == star[:table] && !column[:star_hidden] }
        next if found.empty?

        return found.sort_by { |column| column[:source_ordinal] || 0 }.map do |column|
          { expr: { kind: :column, table: column[:table], name: column[:name] }, alias: column[:name] }
        end
      end
      raise Error.new('42P01', 'unknown relation in qualified star')
    end

    BARE_IDENTITY_TYPES = %w[text bpchar bytea uuid date time timestamp timestamptz interval].freeze

    # A cast of a value to its own type is the value itself for these types; the
    # others keep the node, and its cost (builtin-registration.md §7).
    def bare_identity_cast?(operand)
      return %w[time timestamptz].include?(operand.type) || user_value_type?(operand.type) if operand.kind == :literal
      return false if operand.kind == :param
      bare_identity_type?(operand.type)
    end

    def bare_identity_type?(type) = BARE_IDENTITY_TYPES.include?(type) || user_value_type?(type)
    def user_value_type?(type) = @types.key?(type) || !!@enums&.key?(type)

    def expression_name(node)
      case node[:kind]
      when :column then node[:name]
      # EXTRACT is syntax, not a call by name (grammar.md §8).
      when :call then node[:name] == 'extract' ? '?column?' : node[:name]
      when :cast then expression_name(node[:expr])
      else '?column?'
      end
    end

    def order_compare(a, b, order)
      direction = order[:direction]
      desc = order[:desc] || direction == :desc || direction == 'desc'
      unless desc || direction == :asc || direction == 'asc' || direction.nil?
        desc = direction.to_s.downcase == 'desc'
      end
      return 0 if a.nil? && b.nil?
      if a.nil? || b.nil?
        nulls = order[:nulls] || (desc ? :first : :last)
        first = nulls == :first || nulls == 'first'
        first ||= nulls.to_s == 'first' unless nulls == :last || nulls == 'last'
        return first ? -1 : 1 if a.nil?
        return first ? 1 : -1
      end
      n = Types.compare(a, b)
      desc ? -n : n
    end

    # At a common-type site (CASE, COALESCE, GREATEST/LEAST, ARRAY[...]) a bare
    # string literal takes no part in choosing the type; when the other inputs
    # choose a string-native type, an array or a range, it is read as that type
    # (types.md §5). Otherwise the site unifies every input as before.
    SITE_LITERAL_SCALARS = %w[bytea uuid date time timestamp timestamptz interval json jsonb jsonpath].freeze

    def site_common_type(expressions)
      adapt_site_literals(expressions)
      # Categories are checked before any conversion: an array beside a
      # non-array is 42804 at the scalar, before two arrays' 42846 (types.md §4).
      typed = expressions.map { |e| Types.normalize(e.type) }.reject { |t| %w[unknown null].include?(t) }
      if typed.any? { |t| t.end_with?('[]') } && (scalar = typed.find { |t| !t.end_with?('[]') })
        raise Error.new('42804', "array and #{scalar} cannot be matched")
      end
      expressions.map(&:type).reduce('unknown') { |a, b| common_type(a, b) }
    end

    def adapt_site_literals(expressions)
      bare = expressions.select { |e| site_bare_literal?(e) }
      return if bare.empty? || bare.length == expressions.length
      chosen = expressions.reject { |e| bare.include?(e) }.map(&:type).reduce('unknown') { |a, b| common_type(a, b) }
      bare.each { |literal| adapt_site_literal(literal, chosen) } if site_literal_target?(chosen)
    end

    # A set-operation column whose arm is a bare string literal takes the other
    # arm's type when that type reads it (types.md §5). Answers the column type
    # and which side (:left, :right) converts, or nil to unify as before.
    def set_literal_column(left_stmt, right_stmt, index, left_type, right_type)
      left_bare, right_bare = set_arm_bare_literal?(left_stmt, index), set_arm_bare_literal?(right_stmt, index)
      return nil if left_bare == right_bare
      other = Types.normalize(left_bare ? right_type : left_type)
      return nil unless site_literal_target?(other)
      # The literal is read when the statement is resolved, even over no rows.
      text = (left_bare ? left_stmt : right_stmt)[:columns][index][:expr][:value]
      unless other == 'date' && respond_to?(:date_clock_offset) && date_clock_offset(text) || SITE_CLOCK_WORDS.include?(text.strip.downcase)
        cast_value(text, other)
      end
      [other, left_bare ? :left : :right]
    end
    SITE_CLOCK_WORDS = %w[now today tomorrow yesterday].freeze

    # A recursive term unifies with the anchor as a UNION of the two does.
    def recursive_column_type(left_stmt, right_stmt, index, anchor_type, recursive_type)
      set_literal_column(left_stmt, right_stmt, index, anchor_type, recursive_type)&.first || common_type(anchor_type, recursive_type)
    end

    def set_arm_bare_literal?(stmt, index)
      return false unless stmt.is_a?(Hash) && stmt[:kind] == :select && !stmt[:group_by]&.any? && !stmt[:distinct]
      item = stmt[:columns]&.[](index)
      expr = item && item[:expr]
      Types.untyped_string?(expr) &&
        stmt[:columns].none? { |column| column[:expr].is_a?(Hash) && column[:expr][:kind] == :star }
    end

    # Whether a constructor is the grammar's literal_value: ROW or ARRAY over literals, parameters
    # and more of the same. A typed literal or a parenthesized row is an expression. A node whose
    # elements are resolved already names the one that was written.
    def constructor_facts(node, args)
      node = node[:written] || node
      return { parenthesized: true } if SourcePosition.bare_row?(node)
      return {} if SourcePosition.expression?(node)
      literal = constructor_elements(node).zip(args).all? do |element, arg|
        next false if SourcePosition.expression?(element)
        case element[:kind]
        when :literal, :param then true
        when :array, :row then arg.extra.is_a?(Hash) && arg.extra[:literal_value]
        end
      end
      literal ? { literal_value: true } : {}
    end

    def constructor_elements(node) = node[:elements] || node[:args] || node[:values]

    def site_bare_literal?(expression)
      expression.kind == :literal && expression.extra&.dig(:untyped) && expression.value.is_a?(String) &&
        %w[text unknown].include?(Types.normalize(expression.type))
    end

    def site_literal_target?(type)
      type = Types.normalize(type)
      SITE_LITERAL_SCALARS.include?(type) || Types::RANGES.key?(type) || type.end_with?('[]') && !type.start_with?('record')
    end

    def adapt_site_literal(literal, type)
      type = Types.normalize(type)
      if type == 'date' && respond_to?(:date_clock_offset) && (offset = date_clock_offset(literal.value))
        literal.kind, literal.type, literal.value = :date_clock, 'date', offset
      else
        literal.value = cast_value(literal.value, type)
        literal.type = type
      end
    end

    def common_type(a, b)
      return b if a == 'unknown'
      return a if b == 'unknown' || a == b
      Types.promote(a, b)
    end

    def cast_value(value, type, source_type: nil)
      return nil if value.nil?
      if @types.key?(type)
        fields = @types[type]
        raise Error.new('42846', "cannot cast to #{type}") unless value.is_a?(Array) && value.length == fields.length
        values = fields.zip(value).map { |field, item| assign(item, field) }
        CompositeValue.of(type, fields, values)
      elsif type.end_with?('[]') && @types.key?(type[0...-2])
        ArrayValue.new(value.map { |v| cast_value(v, type[0...-2]) }, element_type: type[0...-2])
      else
        Types.cast(value, type, source_type: source_type)
      end
    end

    def compile_filter(node, columns)
      return nil unless node
      expression = compile(node, columns)
      raise boolean_argument_error(node, columns, 'predicate must be boolean') unless %w[boolean unknown null].include?(expression.type)
      fold_constants(expression)
    end

    BOOLEAN_TESTS = ['is true', 'is not true', 'is false', 'is not false', 'is unknown', 'is not unknown'].freeze

    # A bare string is text here: it never becomes boolean (types.md §5).
    def boolean_operand?(expression) = %w[boolean unknown null].include?(Types.normalize(expression.type))

    def compile(node, columns)
      raise Error.new('42601', 'missing expression') unless node
      kind = node[:kind]
      case kind
      when :literal
        type = node[:type] || Types.infer(node[:value])
        value = type == 'decimal' ? cast_value(node[:value], type) : node[:value]
        Expression.new(kind: kind, type: type, value: value, extra: node)
      when :param
        i = node[:index] - 1
        raise Error.new('42601', 'bind parameter count mismatch') if i.negative? || i >= @params.length
        Expression.new(kind: kind, type: Types.infer(@params[i]), value: i)
      when :column
        if node.key?(:native_ordinal)
          index = node[:native_ordinal]
          return Expression.new(kind: :column, type: columns.fetch(index)[:type], value: index)
        end
        matches = columns.each_index.select { |i| columns[i][:name] == node[:name] && (node[:table] ? columns[i][:table] == node[:table] : !columns[i][:qualified_only]) }
        raise Error.new(node[:table] == 'excluded' ? '42P09' : '42702', "ambiguous column #{node[:name]}") if matches.length > 1
        if matches.empty?
          @outer.reverse_each.with_index do |outer, depth|
            positions = outer[0].each_index.select { |index| outer[0][index][:name] == node[:name] && (node[:table] ? outer[0][index][:table] == node[:table] : !outer[0][index][:qualified_only]) }
            raise Error.new('42702', "ambiguous column #{node[:name]}") if positions.length > 1
            i = positions.first
            return Expression.new(kind: :outer, type: outer[0][i][:type], value: [depth, i]) if i
          end
          code = node[:table] && !columns.any? { |c| c[:table] == node[:table] } ? '42P01' : '42703'
          raise Error.new(code, "unknown column #{node[:name]}")
        end
        i = matches.first
        Expression.new(kind: :column, type: columns[i][:type], value: i)
      when :cast
        type = Types.normalize(node[:type])
        # ARRAY[]::T[] is the empty array: the cast supplies the element type (array.md §1).
        node = node.merge(expr: { kind: :literal, type: 'text', value: '{}', untyped: true }) if type.end_with?('[]') && empty_array_constructor?(node[:expr])
        validate_type(type, node[:type_mod]) unless type.delete_suffix('[]') == 'record' && node[:expr][:kind] != :row
        operand = compile(node[:expr], columns)
        return operand if operand.type == type && !node[:type_mod] && bare_identity_cast?(operand)
        # json '…' is a constant, where '…'::json converts at run time (types.md §5).
        return Expression.new(kind: :literal, type: type, value: cast_value(operand.value, type)) if node[:typed_literal] && %w[json jsonb].include?(type)
        Expression.new(kind: kind, type: type, args: [operand], extra: node)
      when :unary
        arg = compile(node[:expr] || node[:operand], columns)
        op = node[:op].to_s.downcase
        return compile_bitwise_not(arg) if op == '~'
        unless op.start_with?('is ') || %w[not -].include?(op)
          raise Error.new('42883', "operator does not exist: #{op} #{arg.type}")
        end
        if op == '-' && (%w[unknown null].include?(arg.type) || arg.type == 'text' && arg.extra&.dig(:untyped))
          raise Error.new('42725', 'operator is not unique: - unknown')
        end
        type = op.start_with?('is ') || op == 'not' ? 'boolean' : arg.type
        if op == '-' && !%w[i16 i32 i64 f32 f64 decimal interval].include?(Types.normalize(type))
          raise Error.new('42883', "operator does not exist: - #{type}")
        end
        if BOOLEAN_TESTS.include?(op) && !boolean_operand?(arg)
          raise Error.new('42804', "argument of #{op.upcase} must be type boolean, not type #{arg.type}")
        end
        # A bare string never becomes boolean (types.md §5).
        raise Error.new('42804', 'argument of NOT must be type boolean') if op == 'not' && !%w[boolean unknown null].include?(Types.normalize(arg.type))
        Expression.new(kind: kind, type: type, value: op, args: [arg])
      when :binary
        left, right = compile(node[:left], columns), compile(node[:right], columns)
        op = node[:op].to_s.downcase
        if Bitwise::OPERATORS.include?(op) && (bitwise = compile_bitwise(op, left, right))
          return bitwise
        end
        unless Parser::PRECEDENCE.key?(op) && op != '^' || %w[like ilike not\ like not\ ilike is\ distinct\ from is\ not\ distinct\ from].include?(op)
          raise Error.new('42883', "operator does not exist: #{left.type} #{op} #{right.type}")
        end
        if %w[and or].include?(op) && [left.type, right.type].any? { |t| !%w[boolean unknown null].include?(t) }
          raise Error.new('42804', 'boolean operands required')
        end
        contextual_binary(op, left, right) if respond_to?(:contextual_binary)
        comparison = %w[= <> != < <= > >= and or like ilike not\ like not\ ilike ~ ~* !~ !~* is\ distinct\ from is\ not\ distinct\ from @> <@ && ? ?| ?&].include?(op)
        type = respond_to?(:binary_type) ? binary_type(op, left.type, right.type) : (comparison ? 'boolean' : common_type(left.type, right.type))
        Expression.new(kind: kind, type: type, value: op, args: [left, right])
      when :call
        name = node[:name].downcase
        args = (node[:args] || []).map { |a| a[:kind] == :star ? Expression.new(kind: :star, type: 'unknown') : compile(a, columns) }
        type = case name
        when 'count' then 'i64'
        when 'sum' then %w[i16 i32].include?(args[0]&.type) ? 'i64' : (args[0]&.type == 'i64' ? 'decimal' : args[0]&.type)
        when 'avg' then %w[f32 f64].include?(args[0]&.type) ? args[0].type : 'decimal'
        when 'min', 'max' then args[0]&.type
        when 'nextval', 'currval', 'setval', 'lastval'
          Functions.resolve_signature(name, args.map(&:type))
          'i64'
        when 'coalesce', 'greatest', 'least', 'nullif'
          # Categories are checked before any conversion: an array beside a
          # non-array is 42804 even when two arrays could not convert.
          known = args.reject { |a| a.kind == :literal && a.extra&.dig(:untyped) }.map(&:type).reject { |t| %w[unknown null].include?(t) }
          begin
            if known.any? { |t| t.end_with?('[]') } && (other = known.find { |t| !t.end_with?('[]') })
              raise Error.new('42804', "types #{known.find { |t| t.end_with?('[]') }} and #{other} cannot be matched")
            end
            compared = name == 'nullif' && args.map(&:type).include?('record') && args.all? { |arg| record_type?(arg.type) }
            compared ? args.first.type : site_common_type(args)
          rescue Error => error
            # NULLIF compares its arguments, so a mismatch is a missing operator.
            raise unless name == 'nullif' && %w[42804 42846].include?(error.sqlstate)
            raise Error.new('42883', "operator does not exist: #{args.map(&:type).join(' = ')}")
          end
        else Functions.return_type(name, args.map(&:type))
        end
        extra = node.merge(filter_expr: compile_boolean_value(node[:filter], columns))
        validate_extract_field(args) if name == 'extract'
        Expression.new(kind: kind, type: type || 'unknown', value: name, args: args, extra: extra)
      when :case
        operand = node[:operand] ? compile(node[:operand], columns) : nil
        branches = node[:branches].map do |branch|
          condition, value = branch.is_a?(Array) ? branch : [branch[:when], branch[:then]]
          [compile(condition, columns), compile(value, columns)]
        end
        fallback = node[:else] ? compile(node[:else], columns) : Expression.new(kind: :literal, type: 'unknown', value: nil)
        # CASE considers its ELSE result first (bpchar.md §5).
        type = site_common_type([fallback] + branches.map(&:last))
        # Results that are all untyped are text, as PostgreSQL's select_common_type decides.
        type = 'text' if type == 'unknown'
        Expression.new(kind: kind, type: type, args: [operand, branches, fallback])
      when :in
        args = [compile(node[:expr] || node[:left], columns)]
        args.concat((node[:values] || node[:list] || []).map { |e| compile(e, columns) })
        Expression.new(kind: kind, type: 'boolean', args: args, extra: node.merge(scope: columns))
      when :between
        Expression.new(kind: kind, type: 'boolean', args: [compile(node[:expr], columns), compile(node[:low] || node[:lower], columns), compile(node[:high] || node[:upper], columns)], extra: node)
      when :array, :row
        raise Error.new('42804', "cannot determine the element type of an empty ARRAY[]; write '{}'::T[]") if empty_array_constructor?(node)
        args = constructor_elements(node).map { |e| compile(e, columns) }
        element = site_common_type(args) if kind == :array
        element = 'text' if %w[unknown null].include?(element)
        type = kind == :row ? 'record' : "#{element}[]"
        Expression.new(kind: kind, type: type, args: args, extra: constructor_facts(node, args))
      when :subquery, :exists
        Expression.new(kind: kind, type: kind == :exists ? 'boolean' : 'unknown', value: node[:query], extra: { scope: columns, negated: node[:negated] })
      else raise Error.new('0A000', "expression #{kind} is not implemented")
      end
    end

    def empty_array_constructor?(node) = node[:kind] == :array && (node[:elements] || node[:args] || node[:values]).empty?

    def aggregate_expr?(e)
      return true if e.kind == :call && Functions.aggregate?(e.value) && !e.extra[:over]
      (e.args || []).any? { |a| a.is_a?(Expression) && aggregate_expr?(a) }
    end

    def contains_aggregate?(node)
      return node.any? { |child| contains_aggregate?(child) } if node.is_a?(Array)
      return false unless node.is_a?(Hash)
      return true if node[:kind] == :call && Functions.aggregate_call?(node) && !node[:over]
      node.each_value.any? { |child| contains_aggregate?(child) }
    end

    def evaluate(expr, row, group = nil)
      case expr.kind
      when :literal then expr.value
      when :column then row[expr.value]
      when :outer then @outer[-1 - expr.value[0]][1][expr.value[1]]
      when :param then expr.extra&.dig(:context_type) ? cast_value(@params[expr.value], expr.type) : @params[expr.value]
      when :cast
        charge_checked
        runtime_cast(evaluate(expr.args[0], row, group), expr.type, expr.args[0].type)
      when :unary
        charge_checked
        value = evaluate(expr.args[0], row, group)
        case expr.value
        when 'is null' then value.nil?
        when 'is not null' then !value.nil?
        when 'is true' then value == true
        when 'is false' then value == false
        when 'is not true' then value != true
        when 'is not false' then value != false
        when 'is unknown' then value.nil?
        when 'is not unknown' then !value.nil?
        else Types.unary(expr.value, value, type: expr.type)
        end
      when :binary
        charge_checked
        a = evaluate(expr.args[0], row, group)
        return false if expr.value == 'and' && a == false
        return true if expr.value == 'or' && a == true
        b = evaluate(expr.args[1], row, group)
        return integer_binary(expr, a, b) if expr.extra&.dig(:integer_kernel)
        case expr.value
        when 'and' then a == false || b == false ? false : (a.nil? || b.nil? ? nil : true)
        when 'or' then a == true || b == true ? true : (a.nil? || b.nil? ? nil : false)
        when 'is distinct from' then a.nil? || b.nil? ? a != b : Types.compare(a, b) != 0
        when 'is not distinct from' then a.nil? || b.nil? ? a == b : Types.compare(a, b) == 0
        else
          array_traversal_work(a, b) if ScalarWork::ARRAY_MATCHES.include?(expr.value) && a.is_a?(ArrayValue) && b.is_a?(ArrayValue)
          Types.binary(expr.value, a, b, type: expr.type)
        end
      when :call
        return aggregate(expr, group) if Functions.aggregate?(expr.value) && group
        raise Error.new('0A000', 'window execution is not implemented') if expr.extra[:over]
        charge_checked
        if expr.value == 'coalesce'
          expr.args.each do |arg|
            value = evaluate(arg, row, group)
            return cast_value(value, expr.type) unless value.nil?
          end
          return nil
        end
        args = expr.args.map { |arg| evaluate(arg, row, group) }
        case expr.value
        when 'nextval', 'currval' then sequence_value(args[0], expr.value)
        when 'setval' then sequence_value(args[0], expr.value, args[1], args.length < 3 || args[2])
        when 'lastval'
          raise Error.new('55000', 'no previous nextval') if @sequence_last.nil?
          @sequence_session.fetch(@sequence_last)
        else
          result = Functions.call(expr.value, args, context: self, arg_types: expr.args.map(&:type))
          character_work(args[0], result) if result && ScalarWork::CHARACTER_COUNTS.include?(expr.value)
          result
        end
      when :case
        charge_checked
        operand, branches, fallback = expr.args
        value = evaluate(operand, row, group) if operand
        branches.each do |condition, result|
          test = evaluate(condition, row, group)
          matches = operand ? Types.sql_equal?(value, test) : test == true
          return cast_value(evaluate(result, row, group), expr.type) if matches
        end
        cast_value(evaluate(fallback, row, group), expr.type)
      when :in
        charge_checked
        value = evaluate(expr.args.first, row, group)
        choices = if expr.extra[:query]
          correlated(expr.extra[:scope], row) { select(expr.extra[:query]).rows.map(&:first) }
        else
          expr.args.drop(1).map { |a| evaluate(a, row, group) }
        end
        answer = false
        choices.each do |item|
          equal = Types.sql_equal?(value, item)
          answer = nil if equal.nil?
          if equal
            answer = true
            break
          end
        end
        expr.extra[:negated] && !answer.nil? ? !answer : answer
      when :between
        charge_checked
        value, low, high = expr.args.map { |e| evaluate(e, row, group) }
        answer = value.nil? || low.nil? || high.nil? ? nil : Types.compare(value, low) >= 0 && Types.compare(value, high) <= 0
        expr.extra[:negated] && !answer.nil? ? !answer : answer
      when :array
        values = expr.args.map { |a| evaluate(a, row, group) }
        # Sub-arrays that are all NULL are known only by their type (array.md §11).
        if values.any?(&:nil?) && expr.args.any? { |arg| arg.type.to_s.end_with?('[]') }
          raise Error.new('2202E', 'multidimensional arrays must have matching dimensions')
        end
        cast_value(values, expr.type)
      when :row then expr.args.map { |a| evaluate(a, row, group) }
      when :subquery, :exists
        rel = correlated(expr.extra[:scope], row) { select(expr.value) }
        if expr.kind == :exists
          expr.extra[:negated] ? rel.rows.empty? : !rel.rows.empty?
        else
          raise Error.new('21000', 'scalar subquery returned multiple rows') if rel.rows.length > 1
          raise Error.new('42601', 'scalar subquery must have one column') unless rel.columns.length == 1
          rel.rows.first&.first
        end
      else raise Error.new('0A000', "evaluation of #{expr.kind} is not implemented")
      end
    end

    def correlated(columns, row)
      @outer << [columns, row]
      yield
    ensure
      @outer.pop
    end

    def integer_binary(expression, a, b)
      return nil if a.nil? || b.nil?
      value = case expression.value
      when '=' then return a == b
      when '<>', '!=' then return a != b
      when '<' then return a < b
      when '<=' then return a <= b
      when '>' then return a > b
      when '>=' then return a >= b
      when '+' then a + b
      when '-' then a - b
      when '*' then a * b
      when '/', '%'
        raise Error.new('22012', 'division by zero') if b.zero?
        expression.value == '%' ? a.remainder(b) : (a.abs / b.abs) * (a.negative? != b.negative? ? -1 : 1)
      end
      bounds = expression.extra
      Types.out_of_range(expression.type) unless value.between?(bounds[:minimum], bounds[:maximum])
      value
    end

  end
end
