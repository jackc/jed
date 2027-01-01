# frozen_string_literal: true

module JedNative
  # Persisted expressions use the built-ins and the signatures recorded for
  # their own roles. A named call does not grant an operator or cast binding
  # to the same function (extensibility.md §8.1).
  module StoredBindings
    def with_stored_bindings(deps)
      previous = @underway.stored_binding_scope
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
        prefixes: registry.prefixes.to_h { |symbol, list| [symbol, list.select { |entry| allow.call(entry.function, symbol) }] },
        casts: registry.casts.select { |_, cast| allow.call(cast.function, '::') }
      )
      @underway.stored_binding_scope = [restricted, allow]
      HostRegistry.with_current(restricted, self) { yield }
    ensure
      @underway.stored_binding_scope = previous
    end

    # Read for every name and value, so the usual case answers without the definitions' own readers.
    def host_registry
      return @underway.stored_binding_scope.first if @underway.stored_binding_scope
      return super if @stored_definitions && !@stored_definitions.empty?
      @environment ? @environment.host : HostRegistry::EMPTY
    end

    def host_functions_named(name)
      functions = super
      return functions unless @underway.stored_binding_scope
      functions.select { |fn| @underway.stored_binding_scope.last.call(fn, '') }
    end

    def gist_bindings(index, types)
      return index[:opclass_deps] if index[:opclass_deps]
      types.each_with_index.filter_map do |type, i|
        host = host_type(type)
        next unless host&.gist
        opclass = host_registry.gist_class(type, index[:elements]&.dig(i, :opclass))
        raise Error.new('42704', 'unknown GiST operator class') unless opclass
        { type: type, name: opclass.name, component: host.component_id, version: host.version }
      end
    end

    # An expression over a retyped column resolves its functions again. Every other keeps the
    # overloads it was stored with, though its values are checked or its tree is built again.
    def rebind_retyped_expressions(original, table, retyped)
      table[:constraints].each do |constraint|
        next unless constraint[:kind] == :check
        constraint.delete(:host_deps) if retyped.any? { |name| schema_uses_column?(constraint[:expr], name) }
      end
      old_scope = table_columns(original)
      scope = table_columns(table)
      keys = table[:indexes] + table[:constraints].select { |c| c[:kind] == :exclude }
      keys.each do |index|
        next if retyped.none? { |name| Array(index[:columns]).include?(name) || schema_uses_column?([index[:elements], index[:where]], name) }
        if index[:method] == 'gist'
          deps = Array(index[:opclass_deps]).dup
          elements = index[:elements].map do |element|
            node = element[:expr]
            type = compile(node, scope).type
            next element unless node[:kind] == :column && old_scope.any? { |c| c[:name] == node[:name] }
            source = compile(node, old_scope).type
            default = host_registry.gist_class(source)
            name = (deps.shift[:name] if default && !deps.empty?) || element[:opclass]
            name = nil if default && name == default.name
            op = host_registry.gist_class(type, name)
            raise Error.new('42704', 'unknown GiST operator class') if name && !op
            if op && element[:op] && !op.operators.include?([element[:op], type])
              raise Error.new('42809', 'unsupported GiST exclusion operator')
            end
            element.merge(opclass: name)
          end
          index[:elements] = elements
          index.delete(:opclass_deps)
        end
        index[:host_deps] = index_host_dependencies(index, scope)
      end
    end

    def secondary_metadata(table, index)
      with_storage_collations { with_stored_bindings(index[:host_deps]) { super } }
    end

    def export_index(table, index)
      result = with_storage_collations { with_stored_bindings(index[:host_deps]) { super } }
      if index[:method] == 'gist' && !result[:opclass_deps]
        types = result[:cols].map { |col| col.is_a?(Hash) ? col[:type] : table[:columns][col][:type] }
        result[:opclass_deps] = gist_bindings(index, types)
      elsif index[:method] == 'gin' && !result[:opclass_deps]
        result[:opclass_deps] = result[:cols].filter_map do |col|
          type = table[:columns][col][:type]
          host_registry.gin[type]&.binding(host_type(type))
        end
      end
      result
    end

    def compile_bound(node, columns, deps)
      with_stored_bindings(deps) { compile(node, columns) }
    end

    def compile_index_key(node, columns, deps = nil)
      with_storage_collations { compile_bound(node, columns, deps) }
    end

    def compile_index_predicate(index, columns)
      with_storage_collations { with_stored_bindings(index[:host_deps]) { compile_source_order_filter(index[:where], columns) } }
    end
  end
end
