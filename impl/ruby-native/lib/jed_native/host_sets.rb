# frozen_string_literal: true

module JedNative
  class HostSetFunction < HostSignature
    attr_reader :cost, :rows, :columns

    def initialize(name, cost: 1, rows: 1000, columns: nil, **opts, &kernel)
      raise Error.new('22023', 'invalid row estimate') if rows < 1
      @cost, @rows, @columns = cost, rows, columns
      super(name, **opts, &kernel)
    end

    # Named columns, or a call's column definitions, stand for a result type.
    def fixed_result? = columns.nil? && result != 'record' && super

    def validate_definition(stmt)
      expected = { 'cost' => cost, 'rows' => rows, 'strict' => strict, 'volatility' => 'immutable', 'traps' => true }
      unless stmt[:returns] == (columns ? 2 : 1) && stmt[:args] == args && stmt[:result] == result && stmt[:columns] == columns
        raise Error.new('22023', 'definition does not match set kernel')
      end
      InternalFunction.check_restated_facts(stmt, expected)
    end
  end

  module SetBindings
    def relation(source, outer)
      call = source[:expr]
      return super unless source[:kind] == :function && call && (candidates = @engine.set_candidates(call))
      raise Error.new('42883', 'no matching set function') if call[:args].first&.dig(:kind) == :star
      inputs = call[:args].map { |arg| binding_operand(arg, outer) }
      binding = @engine.bind_host_routine(call, inputs, candidates)
      @engine.set_columns(source, binding.form.entry, settle_host_call(binding, call[:args]))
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
          candidates = Array(candidates) + [kernel.for_definition(d)]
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
      binding = bind_host_routine(call, inputs, candidates)
      sig, result = binding.form.entry, settle_host_binding(binding)
      [sig, set_columns(source, sig, result), convert_host_arguments(binding, inputs)]
    end

    # The rows of a call. A `limit` of zero opens it and asks for none.
    def each_set_row(sig, columns, args, limit: nil)
      values = args.map { |arg| evaluate(arg, []) }
      return if sig.strict && values.any?(&:nil?)
      prepared = sig.prepare&.call(self, values.last)
      return if limit&.zero?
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
  end
end
