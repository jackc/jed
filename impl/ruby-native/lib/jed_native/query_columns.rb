# frozen_string_literal: true

module JedNative
  # Typmods are planning facts. They follow a column through query boundaries
  # without evaluating an expression, advancing a sequence, or visiting rows.
  module QueryColumns
    # The columns of one relation in its own order. USING and NATURAL move the columns they merge.
    def self.as_declared(columns)
      columns.each_with_index.sort_by { |column, index| [column[:source_ordinal] || 0, index] }.map(&:first)
    end

    # The columns around a query, one level farther than in the query they belong to.
    def self.enclosing(outer) = outer.map { |column| column.merge(binding_scope: (column[:binding_scope] || 0) - 1) }

    # Of the columns a name matches, those of the nearest query around it, which hide the others.
    def self.nearest(columns)
      level = columns.map { |column| column[:binding_scope] || 0 }.max
      columns.select { |column| (column[:binding_scope] || 0) == level }
    end

    # The columns of `*` or `t.*`; a label is the nearest relation's.
    def self.star(expression, scope)
      columns = scope.reject { |column| column[:star_hidden] }
      return columns.reject { |column| column[:qualified_only] } unless expression[:table]

      as_declared(nearest(columns.select { |column| column[:table] == expression[:table] }))
    end

    # The columns of an item of FROM under its label and names. A parenthesized join without an alias
    # leaves its members theirs, with their own order.
    def self.labeled(source, columns)
      member = source[:kind] == :join_group && !source[:alias]
      columns.each_with_index.map do |column, index|
        column = column.merge(table: RelationFields.qualifier(source, column), name: source[:columns]&.at(index) || column[:name])
        member ? column : column.merge(source_ordinal: index)
      end
    end

    # What a column is in the query that reads its relation, and no longer in that query's output.
    READ_MARKS = %i[qualified_only source_ordinal function_label virtual row_version lateral_only lateral_refused].freeze

    # What `*` gives. The collation of an output is resolved with its expression.
    def self.output(columns) = columns.map { |column| column.except(:collation, *READ_MARKS) }

    # The columns of a parenthesized join that has an alias.
    def self.joined(columns) = columns.reject { |column| column[:qualified_only] }.map { |column| column.except(*READ_MARKS) }

    def view_query_columns(query, ctes = nil, outer = [])
      ctes ||= @ctes.transform_values(&:columns)
      ctes = ctes.dup
      cte_planning_order(query).each do |cte|
        body = cte[:query]
        if query[:recursive] && cte_reference_count(body, cte[:name]).positive? && %i[set_operation setop].include?(body[:kind])
          seed = rename_query_columns(view_query_columns(body[:left], ctes, outer), cte[:columns])
          additions = cte_search_cycle_columns(cte, seed)
          ctes[cte[:name]] = seed + additions.map { |column| column.merge(star_hidden: true) }
          recursive = view_query_columns(body[:right], ctes, outer)
          seed.zip(recursive).each_with_index do |(left, right), index|
            if right && (left[:type] != recursive_column_type(body[:left], body[:right], index, left[:type], right[:type]) || left[:type_mod] && left[:type_mod] != right[:type_mod])
              raise recursive_type_error(body, index)
            end
          rescue Error => error
            raise place_set_error(error, body, index)
          end
          ctes[cte[:name]] = seed + additions
        else
          ctes[cte[:name]] = rename_query_columns(view_query_columns(body, ctes, outer), cte[:columns])
        end
      end
      body = query.reject { |key, _| key == :with || key == :recursive }
      analyzer = ParameterBindings.new(self, body)
      analyzer.instance_variable_set(:@ctes, ctes)
      columns = analyzer.query_columns(body, outer)
      case body[:kind]
      when :set_operation, :setop
        left, right = view_query_columns(body[:left], ctes, outer), view_query_columns(body[:right], ctes, outer)
        columns.each_with_index.map do |column, index|
          inputs = [left[index], right[index]]
          # A bare literal arm facing bpchar reads as bpchar (bpchar.md §5).
          if (typed = inputs.index { |input| input&.dig(:type) == 'bpchar' }) && set_arm_bare_literal?(body[typed.zero? ? :right : :left], index)
            column = column.merge(type: 'bpchar')
          end
          column.merge(type_mod: common_query_modifier(inputs.map { |c| c&.dig(:type_mod) }),
                       domain: common_query_modifier(inputs.map { |c| c&.dig(:domain) }))
        end
      when :values
        columns.each_with_index.map do |column, index|
          mods = body[:rows].map { |row| query_output_modifier(row[index], outer, ctes, analyzer) }
          domains = body[:rows].map { |row| query_expression_domain(row[index], outer, analyzer) }
          column.merge(type_mod: common_query_modifier(mods), domain: common_query_modifier(domains))
        end
      when :select, :insert, :update, :delete
        scope = query_input_columns(body, ctes, outer, analyzer)
        projections = body[:kind] == :select ? body[:columns] : body[:returning]
        return columns unless projections
        expanded = projections.flat_map do |item|
          expr = item[:expr]
          if expr[:kind] == :star
            QueryColumns.star(expr, scope).map do |column|
              { expr: { kind: :column, name: column[:name], table: column[:table] }, modifier: column[:type_mod], domain: column[:domain] }
            end
          elsif expr[:kind] == :field_star
            type = analyzer.send(:expression, expr[:expr], scope)
            (@types[type] || []).map { |field| { expr: { kind: :field, expr: expr[:expr], name: field[:name] }, modifier: field[:type_mod], domain: field[:domain] } }
          else
            [item]
          end
        end
        columns.each_with_index.map do |column, index|
          item = expanded[index]
          modifier = item && (item.key?(:modifier) ? item[:modifier] : query_output_modifier(item[:expr], scope, ctes, analyzer))
          domain = item && (item.key?(:domain) ? item[:domain] : query_expression_domain(item[:expr], scope, analyzer))
          column.merge(type_mod: modifier, domain: domain)
        end
      else columns
      end
    end

    private

    def rename_query_columns(columns, names)
      columns.each_with_index.map { |column, index| column.merge(name: names&.[](index) || column[:name]) }
    end

    def query_input_columns(query, ctes, outer, analyzer)
      # What a parenthesized join reads around it is at its own level.
      outer = QueryColumns.enclosing(outer) unless query[:kind] == :join_group
      if %i[insert update delete].include?(query[:kind])
        target = plain_view(query[:table])
        columns = target ? view_schema(target) : table_columns(table(query[:table]))
        name = query[:alias] || query[:table]
        result = columns.map { |column| column.merge(table: name) }
        %w[old new].each do |version|
          label = query[:returning_aliases]&.[](version.to_sym) || version
          result.concat(columns.map { |column| column.merge(table: label, qualified_only: true) })
        end
        return result.map { |column| column.merge(binding_scope: 0) } + outer
      end
      scope = []
      (query[:from] || []).each_with_index do |source, index|
        component = query_source_columns(source, ctes, from_item_scope(source, scope, outer), analyzer)
        (query[:joins] || []).select { |join| (join[:from_index] || 0) == index }.each do |join|
          joined = join[:relation]
          visible = from_item_scope(joined, lateral_left(component, join[:kind]) + scope, outer)
          right = query_source_columns(joined, ctes, visible, analyzer)
          component = query_join_columns(component, right, join)
        end
        scope.concat(component)
      end
      scope.map { |column| column.merge(binding_scope: 0) } + outer
    end

    # What an item of FROM sees: the enclosing queries, and the relations before it if it is LATERAL
    # or a function. A parenthesized join sees them for such items of its own alone, so there they
    # are marked, and its other items and its conditions read a fenced scope (grammar.md).
    def from_item_scope(source, siblings, outer)
      return siblings.map { |column| column.merge(lateral_only: true) } + outer if source[:kind] == :join_group
      return fenced_scope(outer) unless source[:lateral] || source[:kind] == :function
      (siblings + outer).map { |column| column[:lateral_only] ? column.except(:lateral_only) : column }
    end

    def fenced_scope(outer) = outer.reject { |column| column[:lateral_only] }

    # The left side of a join as its right side sees it: only INNER and LEFT let a LATERAL item read it.
    def lateral_left(columns, kind)
      return columns unless %i[right full right_outer full_outer].include?(kind)
      columns.map { |column| column.merge(lateral_refused: true) }
    end

    # Match the executor's USING layout: merged names first, other visible
    # columns next, and both original key columns retained for qualification.
    def query_join_columns(left, right, join)
      names = join[:using] || (join[:natural] ? left.reject { |column| column[:qualified_only] }.map { |column| column[:name] } & right.reject { |column| column[:qualified_only] }.map { |column| column[:name] } : [])
      return left + right if names.empty?
      pairs = names.map do |name|
        a = left.each_index.select { |index| left[index][:name] == name && !left[index][:qualified_only] }
        b = right.each_index.select { |index| right[index][:name] == name && !right[index][:qualified_only] }
        raise Error.new('42702', "ambiguous USING column #{name}") if a.length > 1 || b.length > 1
        raise Error.new('42703', "unknown USING column #{name}") if a.empty? || b.empty?
        raise Error.new('0A000', "a USING or NATURAL join on virtual generated column \"#{name}\" is not supported yet") if left[a.first][:virtual] || right[b.first][:virtual]
        [a.first, b.first]
      end
      merged = pairs.map do |a, b|
        types = [left[a][:type], right[b][:type]]
        next left[a].merge(table: nil) if types.include?('record') && types.all? { |type| record_type?(type) }
        common_type(*types)
        # The merged column is the surviving side's (grammar.md §15).
        (%i[right right_outer].include?(join[:kind]) ? right[b] : left[a]).merge(table: nil)
      rescue Error => error
        raise unless error.sqlstate == '42804'
        raise Error.new('42883', 'no equality operator for USING columns', hint: ErrorPositions::OPERATOR_HINT)
      end
      left_keys, right_keys = pairs.transpose
      visible = left.each_index.reject { |index| left_keys.include?(index) }.map { |index| left[index] } +
                right.each_index.reject { |index| right_keys.include?(index) }.map { |index| right[index] }
      hidden = pairs.flat_map { |a, b| [left[a].merge(qualified_only: true), right[b].merge(qualified_only: true)] }
      merged + visible + hidden
    end

    def query_source_columns(source, ctes, outer, analyzer)
      columns = case source[:kind]
                when :table
                  if !source[:database] && ctes.key?(source[:name])
                    ctes[source[:name]]
                  elsif plain_view(source[:name])
                    view_schema(plain_view(source[:name]))
                  else
                    introspection_columns(source[:name], source[:database]) || table_columns(table(source[:name]))
                  end
                when :subquery then view_query_columns(source[:query], ctes, outer)
                when :join_group
                  joined = query_input_columns(source, ctes, outer, analyzer)
                  joined.take(joined.length - outer.length)
                else analyzer.relation_columns(source, outer)
                end
      label = source[:alias] || source[:name]
      columns = QueryColumns.joined(columns) if source[:kind] == :join_group && label
      raise Error.new('42P10', 'too many relation column aliases') if source[:columns] && source[:columns].length > columns.length
      WholeRowColumns.decorate(source, QueryColumns.labeled(source, columns), self, ctes)
    end

    def common_query_modifier(values)
      values.empty? || values.any? { |value| value != values.first } ? nil : values.first
    end

    def query_expression_domain(expression, scope, analyzer)
      return if @domains.empty? || !expression
      case expression[:kind]
      when :column
        scope.find { |column| column[:name] == expression[:name] && (expression[:table] ? column[:table] == expression[:table] : !column[:qualified_only]) }&.dig(:domain)
      when :cast then domain_erase(expression[:type])&.at(2)
      when :collate then query_expression_domain(expression[:expr], scope, analyzer)
      when :field
        type = analyzer.send(:expression, expression[:expr], scope)
        @types[type]&.find { |field| field[:name] == expression[:name] }&.dig(:domain)
      end
    end

    # An output that is a cast to a domain has its base modifier; within an expression the cast has none.
    def query_output_modifier(expression, scope, ctes, analyzer)
      expression = expression[:expr] while expression && expression[:kind] == :collate
      base = expression && expression[:kind] == :cast && domain_erase(expression[:type])
      base ? base[1] : query_expression_modifier(expression, scope, ctes, analyzer)
    end

    def query_expression_modifier(expression, scope, ctes, analyzer)
      return nil unless expression
      case expression[:kind]
      when :column
        scope.find { |column| column[:name] == expression[:name] && (expression[:table] ? column[:table] == expression[:table] : !column[:qualified_only]) }&.dig(:type_mod)
      when :cast then expression[:type_mod]
      when :collate, :subscript then query_expression_modifier(expression[:expr], scope, ctes, analyzer)
      when :array
        args = expression[:args] || []
        args.empty? ? nil : common_query_modifier(args.map { |value| query_expression_modifier(value, scope, ctes, analyzer) })
      when :subquery, :array_query then view_query_columns(expression[:query], ctes, scope).first&.dig(:type_mod)
      when :field
        type = analyzer.send(:expression, expression[:expr], scope)
        @types[type]&.find { |field| field[:name] == expression[:name] }&.dig(:type_mod)
      when :case
        return nil unless expression[:else]
        common_query_modifier((expression[:branches].map(&:last) + [expression[:else]]).map { |value| query_expression_modifier(value, scope, ctes, analyzer) })
      when :call
        args = expression[:args] || []
        if %w[coalesce greatest least].include?(expression[:name])
          common_query_modifier(args.map { |value| query_expression_modifier(value, scope, ctes, analyzer) })
        elsif expression[:name] == 'nullif'
          # Beside a float the first argument becomes one, which has no modifier.
          return nil unless [expression, args.first].map { |value| analyzer.send(:expression, value, scope) }.uniq.length == 1
          query_expression_modifier(args.first, scope, ctes, analyzer)
        end
      end
    end
  end

  Engine.prepend(QueryColumns)
end
