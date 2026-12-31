# frozen_string_literal: true

module JedNative
  class HostSetFunction < HostSignature
    attr_reader :cost, :rows, :columns

    # A set function is immutable, as its definition says.
    def volatility = :immutable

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
      if source[:definitions] && sig.result != 'record'
        raise Error.new('42601', 'column definition list on non-record function')
      end
      columns = if sig.columns
                  sig.columns.map { |field, type| { name: field, type: type } }
                elsif sig.result == 'record'
                  raise Error.new('42601', 'record function requires columns') unless source[:definitions]
                  declared_record_columns(source[:definitions])
                else
                  [{ name: label, type: result, function_label: label }]
                end
      raise Error.new('42701', 'duplicate column definition') if source[:definitions] && columns.map { |col| col[:name] }.uniq.length < columns.length
      columns = columns.map { |col| erase_domain_member(col) } unless source[:definitions]
      raise Error.new('42P10', 'too many function aliases') if Array(source[:columns]).length > columns.length
      columns.each_with_index.map { |col, i| col.merge(name: source[:columns]&.[](i) || col[:name], table: label) }
    end

    def bind_set(source, candidates)
      call = source[:expr]
      raise Error.new('42883', 'no matching set function') if call[:args].first&.dig(:kind) == :star
      sig, result, args = resolve_set_call(call, call[:args].map { |arg| source_expression(arg) }, candidates)
      [sig, set_columns(source, sig, result), args]
    end

    def resolve_set_call(call, inputs, candidates)
      binding = bind_host_routine(call, inputs, candidates)
      [binding.form.entry, settle_host_binding(binding), convert_host_arguments(binding, inputs)]
    end

    # The rows of a call, whose node keeps the state of its prepare hook while a correlated source
    # opens it again. A `limit` of zero opens it and asks for none.
    def each_set_row(sig, columns, args, node, limit: nil)
      values = args.map { |arg| evaluate(arg, []) }
      return if sig.strict && values.any?(&:nil?)
      if sig.prepare
        constants = args.map { |arg| arg.kind == :literal ? [arg.value, true] : nil }
        prepared = prepared_host_call(node, sig, HostCall.new(args.map(&:type), sig.result, constants: constants))
      end
      return if limit&.zero?
      sig.kernel.call(values, columns, prepared) do |row|
        charge
        charge_checked(sig.cost)
        raise Error.new('22000', 'incorrect set row width') unless row.size == columns.size
        row = row.each_with_index.map do |value, i|
          domain_check(value, columns[i][:domain]) if columns[i][:domain]
          checked_host_value(value, columns[i][:type], "set function #{sig.name}")
        end
        yield row
      end
    end

    def source_relation(source)
      return super unless source[:kind] == :function && (candidates = set_candidates(source[:expr]))
      sig, columns, args = bind_set(source, candidates)
      owner = query_memory_owner if @query_memory
      mask, @underway.relation_mask = @underway.relation_mask, nil
      rows = []
      each_set_row(sig, columns, args, source[:expr]) do |row|
        query_memory_add_row(owner, row, columns, mask) if owner
        rows << row
      end
      rel = Relation.new(columns: columns, rows: rows)
      query_memory_attach(rel, owner) if owner
      rel
    end
  end
end
