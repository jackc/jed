# frozen_string_literal: true

module JedNative
  # Persisted expressions use the built-ins and the signatures recorded for
  # their own roles. A named call does not grant an operator or cast binding
  # to the same function (extensibility.md §8.1).
  module StoredBindings
    def with_stored_bindings(deps)
      previous = @stored_binding_scope
      return yield if deps.nil?
      registry = host_registry
      return yield if registry.empty? && (!@stored_definitions || @stored_definitions.empty?)
      roles = Hash.new { |h, role| h[role] = {} }
      deps.each do |dep|
        dep.fetch(:roles, ['']).each do |role|
          roles[role][[dep[:name], dep[:arg_types], dep.fetch(:origin, 0)]] = true
        end
      end
      allow = lambda do |fn, role|
        d = fn.dependency
        roles[role].key?([d[:name], d[:arg_types], d.fetch(:origin, 0)])
      end
      restricted = registry.with(
        operators: registry.operators.to_h { |symbol, list| [symbol, list.select { |op| allow.call(op.function, symbol) }] },
        prefixes: registry.prefixes.to_h { |symbol, list| [symbol, list.select { |fn| allow.call(fn, symbol) }] },
        casts: registry.casts.select { |_, cast| allow.call(cast.function, '::') },
        signatures: registry.signatures.filter_map do |name, list|
          kept = list.select { |sig| allow.call(sig, '') }
          [name, kept] unless kept.empty?
        end.to_h
      )
      @stored_binding_scope = [restricted, allow]
      HostRegistry.with_current(restricted, self) { yield }
    ensure
      @stored_binding_scope = previous
    end

    def host_registry = @stored_binding_scope ? @stored_binding_scope.first : super

    def host_functions_named(name)
      functions = super
      return functions unless @stored_binding_scope
      functions.select { |fn| @stored_binding_scope.last.call(fn, '') }
    end

    def secondary_metadata(table, index)
      with_stored_bindings(index[:host_deps]) { super }
    end

    def export_index(table, index)
      with_stored_bindings(index[:host_deps]) { super }
    end

    def compile_bound(node, columns, deps)
      with_stored_bindings(deps) { compile(node, columns) }
    end

    def compile_bound_predicate(index, columns)
      with_stored_bindings(index[:host_deps]) { compile_source_order_filter(index[:where], columns) }
    end
  end
end
