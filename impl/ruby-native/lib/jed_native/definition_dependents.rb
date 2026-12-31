# frozen_string_literal: true

module JedNative
  # What uses a function, operator, aggregate or cast of the file (builtin-registration.md D12): the
  # stored expressions and views bound to it, and the other definitions that it computes or that call
  # it in a parameter default. CASCADE drops the views and definitions; a stored expression stays, so
  # it refuses the drop.
  module DefinitionDependents
    DefinitionUse = Struct.new(:text, :view, :definition)

    private

    def definition_text(defn)
      name, args = defn.values_at(:name, :args)
      case defn[:group]
      when FileFormat::CAT_OPERATOR then "operator #{name}(#{args.map { |type| type.empty? ? 'NONE' : type }.join(', ')})"
      when FileFormat::CAT_CAST then "cast from type #{args.first} to type #{args.last}"
      when FileFormat::CAT_AGGREGATE then "function #{name}(#{aggregate_arguments(defn)})"
      else "function #{name}(#{args.join(', ')})"
      end
    end

    def aggregate_arguments(defn)
      direct = defn[:direct]
      return defn[:args].join(', ') unless direct
      [defn[:args].take(direct).join(', '), "ORDER BY #{defn[:args].drop(direct).join(', ')}"].reject(&:empty?).join(' ')
    end

    def definition_uses(defn, dropping)
      stored_uses(defn).uniq.map { |text| DefinitionUse.new(text) } +
        function_view_dependencies(defn).map { |name| DefinitionUse.new(view_object(name).text, name) } +
        definitions_built_on(defn, dropping).map { |other| DefinitionUse.new(definition_text(other), nil, other) }
    end

    def stored_uses(defn)
      each_stored_expression.filter_map do |text, bindings, node, column|
        text if bindings ? bindings.any? { |binding| binds_definition?(binding, defn) } : default_uses?(node, defn, column)
      end
    end

    # Each stored expression as its description with the bindings it keeps, or with its tree when it
    # resolves each time it runs.
    def each_stored_expression
      return enum_for(:each_stored_expression) unless block_given?
      @tables.each_value do |table|
        table[:columns].each do |column|
          if column[:generated] then yield column_object(table, column[:name]).text, column[:generated_deps] || []
          elsif column[:default].is_a?(Hash) then yield default_object(column[:name], relation_description(table)).text, nil, column[:default], column
          end
        end
        (table[:constraints] + table[:indexes]).each do |object|
          text = object[:kind] == :check ? constraint_object(object, table).text : "index #{described(object[:name].to_s)}"
          yield text, object[:host_deps] || []
        end
      end
      (@domains || {}).each do |name, domain|
        yield "type #{described(name)}", nil, domain[:default] if domain[:default]
        domain[:checks].each { |check| yield "constraint #{check[:name]} on type #{described(name)}", check[:host_deps] || [] }
      end
    end

    def binds_definition?(binding, defn)
      operands = defn[:args].reject(&:empty?)
      case defn[:group]
      when FileFormat::CAT_FUNCTION
        binding[:origin] == 1 && binding[:name] == defn[:name] && binding[:arg_types] == defn[:args]
      when FileFormat::CAT_OPERATOR
        binding[:name] == defn[:function] && binding[:arg_types] == operands && binding.fetch(:roles, []).include?(defn[:name])
      when FileFormat::CAT_CAST
        binding[:name] == defn[:function] && binding.fetch(:roles, []).include?('::') && [binding[:arg_types].first, binding[:result]] == defn[:args]
      else false
      end
    end

    # A default names a function by its text, whichever overload it selects.
    def default_uses?(node, defn, column = nil)
      if defn[:group] == FileFormat::CAT_CAST
        return applies_cast?(defn) do
          expression = compile(node, [])
          assignment_cast(expression, column) if column
        end
      end
      return false unless names_definition?(node, defn)
      return true if defn[:group] == FileFormat::CAT_FUNCTION
      ViewBindings.new(self, nil, defn).reads_in?(node)
    rescue Error
      true
    end

    # No text names an implicit cast, so an expression or a query uses the casts
    # that resolving it applies. One that cannot resolve now keeps the dependency.
    def applies_cast?(defn)
      enclosing, @underway.applied_casts = @underway.applied_casts, []
      yield
      @underway.applied_casts.include?(defn[:args])
    rescue Error
      true
    ensure
      @underway.applied_casts = enclosing
    end

    def names_definition?(node, defn)
      visit_view_nodes(node) { |child| return true if definition_node?(child, defn) }
      false
    end

    def definition_node?(node, defn)
      case defn[:group]
      when FileFormat::CAT_OPERATOR then %i[binary unary].include?(node[:kind]) && node[:op] == defn[:name]
      else node[:kind] == :call && node[:name] == defn[:name]
      end
    end

    def definitions_built_on(defn, dropping)
      (@stored_definitions || []).select do |other|
        next false if dropping.include?(other)
        if other[:group] == FileFormat::CAT_FUNCTION
          other[:params].any? { |param| param[:default] && default_uses?(Parser.new(param[:default]).parse_expression, defn) }
        else
          defn[:group] == FileFormat::CAT_FUNCTION && computed_by?(other, defn)
        end
      end
    end

    def computed_by?(other, function)
      case other[:group]
      when FileFormat::CAT_OPERATOR then other[:function] == function[:name] && other[:args].reject(&:empty?) == function[:args]
      when FileFormat::CAT_AGGREGATE then aggregate_depends_on?(other, function)
      when FileFormat::CAT_CAST then other[:function] == function[:name] && other[:args].take(1) == function[:args]
      end
    end

    # Drops definitions, and under CASCADE the views and definitions that use them.
    def drop_definitions(targets, cascade)
      views = []
      dropping = targets.dup
      dropping.each do |defn|
        uses = definition_uses(defn, dropping)
        next if uses.empty?
        raise dependent_definition_error(defn, uses) unless cascade
        uses.each do |use|
          if use.view then views |= [use.view]
          elsif use.definition then dropping << use.definition
          else raise Error.new('0A000', "DROP ... CASCADE of #{definition_text(defn)} is not supported while a stored expression uses it: #{use.text}")
          end
        end
      end
      cascade_definition_views(views) unless views.empty?
      @stored_definitions = unlink_operators(@stored_definitions - dropping, dropping)
    end

    def dependent_definition_error(defn, uses)
      text = definition_text(defn)
      Error.new('2BP01', "cannot drop #{text} because other objects depend on it", hint: DependentObjects::CASCADE_HINT,
                detail: uses.map { |use| "#{use.text} depends on #{text}" }.sort_by(&:b).join("\n"))
    end

    # A partner of a dropped operator loses its link to it.
    def unlink_operators(definitions, dropped)
      dropped = dropped.select { |defn| defn[:group] == FileFormat::CAT_OPERATOR }
      return definitions if dropped.empty?
      definitions.map do |defn|
        next defn unless defn[:group] == FileFormat::CAT_OPERATOR
        cleared = %i[commutator negator].select do |fact|
          args = fact == :commutator ? defn[:args].reverse : defn[:args]
          dropped.any? { |gone| gone[:name] == defn[fact] && gone[:args] == args }
        end
        cleared.empty? ? defn : FileFormat.new.operator_entry(defn.merge(cleared.to_h { |fact| [fact, ''] }))
      end
    end

    # The definitions whose signatures name a dropped type, or the row type of a dropped table.
    def drop_type_definitions(statement)
      names = statement[:names] || [statement[:name]]
      uses = names.flat_map { |name| definitions_for_type(name).map { |defn| [defn, name] } }
      return if uses.empty?
      unless statement[:cascade]
        kind = statement[:kind] == :drop_table ? 'table' : 'type'
        raise Error.new('2BP01', "cannot drop #{kind} #{uses.first.last} because other objects depend on it", hint: DependentObjects::CASCADE_HINT,
                        detail: uses.map { |defn, name| "#{definition_text(defn)} depends on type #{described(name)}" }.join("\n"))
      end
      drop_definitions(uses.map(&:first).uniq, true)
    end
  end
  Engine.include(DefinitionDependents)
end
