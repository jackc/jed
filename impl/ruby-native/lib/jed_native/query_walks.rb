# frozen_string_literal: true

module JedNative
  # These walks stay fresh even for mutable public ASTs. Scalar children cannot
  # contain syntax; avoiding their recursive calls also avoids transient arrays.
  module QueryWalks
    def local_aggregate?(value)
      return super if @native_query_walks_disabled
      # An expression nests as deep as the parser allows, so the walk keeps its own stack.
      pending = [value]
      while (node = pending.pop)
        if node.is_a?(Array)
          node.each { |child| pending << child if child.is_a?(Hash) || child.is_a?(Array) }
        elsif node.is_a?(Hash)
          kind = node[:kind]
          next if kind == :literal || kind == :subquery || kind == :exists || kind == :array_query
          return true if kind == :call && Functions.aggregate_call?(node) && !node[:over]
          node.each { |key, child| pending << child if key != :query && (child.is_a?(Hash) || child.is_a?(Array)) }
        end
      end
      false
    end

    def contains_aggregate?(node)
      return super if @native_query_walks_disabled
      pending = [node]
      while (current = pending.pop)
        if current.is_a?(Array)
          current.each { |child| pending << child if child.is_a?(Hash) || child.is_a?(Array) }
        elsif current.is_a?(Hash)
          return true if current[:kind] == :call && Functions.aggregate_call?(current) && !current[:over]
          current.each_value { |child| pending << child if child.is_a?(Hash) || child.is_a?(Array) }
        end
      end
      false
    end

    private

    def window_nodes(value, result = [])
      return super if @native_query_walks_disabled
      # In the order they are written.
      pending = [value]
      while (node = pending.pop)
        if node.is_a?(Array)
          node.reverse_each { |child| pending << child if child.is_a?(Hash) || child.is_a?(Array) }
        elsif node.is_a?(Hash)
          kind = node[:kind]
          next if kind == :literal || kind == :subquery || kind == :exists || kind == :array_query
          result << node if kind == :call && node[:over]
          start = pending.length
          node.each { |key, child| pending.insert(start, child) if key != :query && key != :with && (child.is_a?(Hash) || child.is_a?(Array)) }
        end
      end
      result
    end

    def validate_opaque_query_tree(node, ctes = {})
      return super if @native_query_walks_disabled
      case node
      when Array
        node.each do |child|
          validate_opaque_query_tree(child, ctes) if child.is_a?(Hash) || child.is_a?(Array)
        end
      when Hash
        return if node[:kind] == :literal
        definitions = node[:with]
        # Recursive validation only reads the scope. Copy it when this node
        # introduces bindings, preserving shadowing without a hash per AST node.
        local = if (!definitions || definitions.empty?) && ctes.instance_of?(Hash) && !ctes.default_proc
                  ctes
                else
                  ctes.merge((definitions || []).to_h { |entry| [entry[:name], true] })
                end
        kind = node[:kind]
        if kind == :table && !local[node[:name]]
          require_parsed_view(plain_view(node[:name])) if plain_view(node[:name])
          @views.each_value { |view| require_parsed_view(view) } if node[:name] == 'jed_columns'
        elsif kind == :insert || kind == :update || kind == :delete
          if (view = plain_view(node[:table]))
            require_parsed_view(view)
          elsif (table = @tables[node[:table]])
            require_parsed_write(table, node)
          end
        end
        node.each_value do |child|
          validate_opaque_query_tree(child, local) if child.is_a?(Hash) || child.is_a?(Array)
        end
      end
    end
  end
  Engine.prepend(QueryWalks)
end
