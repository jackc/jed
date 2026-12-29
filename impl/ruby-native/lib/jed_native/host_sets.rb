# frozen_string_literal: true

module JedNative
  class HostSetFunction < HostSignature
    attr_reader :cost, :rows, :columns

    def initialize(name, cost: 1, rows: 1000, columns: nil, **opts, &kernel)
      raise Error.new('22023', 'invalid row estimate') if rows < 1
      @cost, @rows, @columns = cost, rows, columns
      super(name, **opts, &kernel)
    end

    def validate_definition(stmt)
      expected = { 'cost' => cost, 'rows' => rows, 'strict' => strict, 'volatility' => 'immutable', 'traps' => true }
      return if stmt[:returns] == (columns ? 2 : 1) && stmt[:args] == args && stmt[:result] == result &&
                stmt[:columns] == columns && stmt[:options].all? { |key, value| expected[key] == value }
      raise Error.new('22023', 'definition does not match set kernel')
    end
  end

  module SetBindings
    def relation(source, outer)
      call = source[:expr]
      return super unless source[:kind] == :function && call && (candidates = @engine.set_candidates(call))
      raise Error.new('42883', 'no matching set function') if call[:args].first&.dig(:kind) == :star
      inputs = call[:args].map { |arg| binding_operand(arg, outer) }
      sig, _, targets, result, = @engine.bind_host_signature(call, inputs, candidates)
      call[:args].each_with_index { |arg, i| constrain(arg, targets[i]) if arg[:kind] == :param }
      @engine.set_columns(source, sig, result)
    end
  end

  module HostSets
    def set_candidates(call)
      name = call[:name]
      candidates = host_registry.sets[name]
      if @stored_definitions && !@stored_definitions.empty?
        @stored_definitions.each do |d|
          next unless d[:name] == name && [1, 2].include?(d[:returns])
          kernel = host_registry.kernels.fetch(d[:kernel]) { raise Error.new('XX002', 'missing set kernel') }
          candidates = Array(candidates) + [kernel]
        end
      end
      candidates
    end

    def set_columns(source, sig, result)
      name = source[:expr][:name]
      label = source[:alias] || name
      if source[:definitions] && result != 'record'
        raise Error.new('42601', 'column definition list on non-record function')
      end
      columns = if sig.columns
                  sig.columns.map { |field, type| { name: field, type: type } }
                elsif result == 'record'
                  source[:definitions] || raise(Error.new('42601', 'record function requires columns'))
                else
                  [{ name: label, type: result, function_label: label }]
                end
      columns = columns.map { |col| erase_domain_member(col) }
      raise Error.new('42P10', 'too many function aliases') if Array(source[:columns]).length > columns.length
      columns.each_with_index.map { |col, i| col.merge(name: source[:columns]&.[](i) || col[:name], table: label) }
    end

    def bind_set(source, candidates)
      call = source[:expr]
      raise Error.new('42883', 'no matching set function') if call[:args].first&.dig(:kind) == :star
      inputs = call[:args].map { |arg| compile(arg, []) }
      sig, ordered, targets, result, spread = bind_host_signature(call, inputs, candidates)
      [sig, set_columns(source, sig, result), convert_signature_arguments(sig, ordered, targets, spread)]
    end

    def each_set_row(sig, columns, args)
      values = args.map { |arg| evaluate(arg, []) }
      return if sig.strict && values.any?(&:nil?)
      prepared = sig.prepare&.call(self, values.last)
      sig.kernel.call(values, columns, prepared) do |row|
        charge
        charge_checked(sig.cost)
        raise Error.new('22000', 'incorrect set row width') unless row.size == columns.size
        row.each_with_index do |value, i|
          domain_check(value, columns[i][:domain]) if columns[i][:domain]
          next if value.nil?
          type = columns[i][:type]
          if Types::INTEGER_BITS.key?(type)
            raise Error.new('22000', 'invalid set result') unless value.is_a?(Integer)
            Types.check_integer(value, type)
          elsif Types.infer(value) != type
            raise Error.new('22000', 'invalid set result')
          end
        end
        yield row
      end
    end

    def source_relation(source)
      return super unless source[:kind] == :function && (candidates = set_candidates(source[:expr]))
      sig, columns, args = bind_set(source, candidates)
      owner = query_memory_owner if @query_memory
      rows = []
      each_set_row(sig, columns, args) do |row|
        query_memory_add_row(owner, row, columns) if owner
        rows << row
      end
      rel = Relation.new(columns: columns, rows: rows)
      query_memory_attach(rel, owner) if owner
      rel
    end

    def stream_set?(stmt)
      stmt[:kind] == :select && stmt[:from]&.length == 1 && stmt[:from].first[:kind] == :function &&
        !stmt[:with] && !stmt[:distinct] && !stmt[:having] && Array(stmt[:joins]).empty? &&
        Array(stmt[:group_by]).empty? && Array(stmt[:order_by]).empty? &&
        !contains_aggregate?(stmt[:columns]) && !contains_window?(stmt[:columns])
    end

    def select(stmt)
      return super unless stream_set?(stmt)
      source = stmt[:from].first
      return super unless (candidates = set_candidates(source[:expr]))
      sig, scope, args = bind_set(source, candidates)
      predicate = compile_filter(stmt[:where], scope)
      projections = expand_stars(stmt[:columns], scope)
      expressions = projections.map { |p| fold_constants(compile(p[:expr], scope)) }
      columns = projections.zip(expressions).map { |p, e| { name: p[:alias] || expression_name(p[:expr]), type: e.type } }
      limit = evaluate(compile(stmt[:limit], []), []) if stmt[:limit]
      offset = stmt[:offset] ? evaluate(compile(stmt[:offset], []), []).to_i : 0
      raise Error.new('2201X', 'negative OFFSET') if offset.negative?
      raise Error.new('2201W', 'negative LIMIT') if limit && limit.negative?
      output = cursor_output(columns)
      owner = query_memory_owner if @query_memory && query_memory_collect_result?
      unless limit == 0
        each_set_row(sig, scope, args) do |row|
          next if predicate && evaluate(predicate, row) != true
          if offset.positive?
            offset -= 1
            next
          end
          result = expressions.map { |expr| evaluate(expr, row) }
          query_memory_add_row(owner, result, columns) if owner
          charge_checked
          output << result
          break if limit && output.length >= limit
        end
      end
      rel = Relation.new(columns: columns, rows: output)
      query_memory_attach(rel, owner) if owner
      rel
    end
  end
end
