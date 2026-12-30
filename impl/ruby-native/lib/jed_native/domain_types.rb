# frozen_string_literal: true

module JedNative
  # Domains (spec/design/domain.md): a named base type plus NOT NULL / CHECK constraints. A domain
  # never appears in an expression's type — a declaration site reads its fully erased base and
  # records a domain use (`d` or `d[]`) that assignment sites check (§2–§4).
  module DomainTypes
    MAX_PLAN_DEPTH = 32
    VALUE_COLUMN = 'value'

    def domain_type(name) = name.is_a?(String) ? @domains[name] : nil

    # [erased type, erased type_mod, use, collation] for a declared type naming a domain `d` or an
    # array `d[]`; nil for any other type.
    def domain_erase(type, modifier = nil)
      return nil unless type.is_a?(String) && !@domains.empty?

      text = Types.normalize(type)
      element = text.end_with?('[]')
      name = element ? text[0...-2] : text
      domain = @domains[name] or return nil
      raise Error.new('42601', "type modifier is not allowed for type \"#{name}\"") if modifier
      if element
        raise Error.new('0A000', "an array of domain #{name} over an array is not supported") if domain[:type].end_with?('[]')

        return ["#{domain[:type]}[]", domain[:type_mod], text, domain[:collation]]
      end
      [domain[:type], domain[:type_mod], text, domain[:collation]]
    end

    def domain_param_type(type)
      erased = domain_erase(type)
      erased ? erased[0] : type
    rescue Error
      type
    end

    def erase_domain_member(member, attached: false)
      erased = domain_erase(member[:type], member[:type_mod]) or return member
      raise Error.new('0A000', 'a table of an attached database cannot use a domain') if attached
      raise Error.new('22023', 'identity column type must be smallint, integer, or bigint') if member[:identity]

      result = member.merge(type: erased[0], type_mod: erased[1], domain: erased[2])
      if erased[3] && !result[:collation]
        result[:collation] = erased[3]
        result[:collation_inherited] = true
      end
      result
    end

    def user_type_name?(name) = super || @domains.key?(name)

    def snapshot = super + [{ native_domain_snapshot: true, domains: @domains }]

    def restore(state)
      if state.last.is_a?(Hash) && state.last[:native_domain_snapshot]
        @domains = state.last[:domains]
        super(state[0...-1])
      else
        super
      end
    end

    def dispatch(statement)
      case statement[:kind]
      when :create_domain then return create_domain(statement)
      when :alter_domain then return alter_domain(statement)
      when :create_type
        if statement[:fields]
          raise Error.new('42710', "type \"#{statement[:name]}\" already exists") if user_type_name?(statement[:name])

          statement = statement.merge(fields: statement[:fields].map { |field| erase_domain_member(field) })
        end
      when :create_table
        attached = attached_database?(statement[:database] || domain_from_key(statement[:name]))
        if statement[:columns]
          columns = statement[:columns].map do |column|
            raise Error.new('0A000', 'a table of an attached database cannot use an enum type') if attached && enum_type(Types.normalize(column[:type]).delete_suffix('[]'))

            erase_domain_member(column, attached: attached)
          end
          statement = statement.merge(columns: columns)
        end
      when :alter_table
        if statement[:actions]
          attached = attached_database?(statement[:database] || domain_from_key(statement[:name])) ||
                     attached_database?(@tables[statement[:name]]&.dig(:database))
          actions = statement[:actions].map do |action|
            case action[:kind]
            when :add_column then action.merge(column: erase_domain_member(action[:column], attached: attached))
            when :set_type
              erased = domain_erase(action[:type], action[:type_mod])
              erased ? action.merge(type: erased[0], type_mod: erased[1], domain: erased[2]) : action.merge(domain: nil)
            else action
            end
          end
          statement = statement.merge(actions: actions)
        end
      end
      super(statement)
    end

    def attached_database?(database)
      database.is_a?(String) && !%w[main temp].include?(database) && (@attachments || {}).key?(database)
    end

    # The default an omitted column takes: its own, else its domain's (a direct use only, §4.3).
    def column_default_node(column)
      return column[:default] if column[:default]

      use = column[:domain]
      return nil unless use && !use.end_with?('[]')

      @domains[use]&.dig(:default)
    end

    def assign(value, column, source = nil)
      return super if @domain_checks_deferred

      use = column[:domain]
      unless use
        return super if @domains.empty? || !composite_type_has_domains?(column[:type])

        result = deferring_domain_checks { super }
        domain_check(result, [:composite, column[:type]])
        return result
      end

      if value.nil?
        domain_check(nil, use)
        return super
      end
      result = super
      domain_check(result, use)
      result
    end

    def compile(node, columns)
      if node[:kind] == :cast && (erased = domain_erase(node[:type], node[:type_mod]))
        # The erased cast compiles from the top, so a host base type's cast (and typmod) applies.
        inner = compile(node.merge(type: erased[0], type_mod: erased[1]), columns)
        domain_plan(erased[2].delete_suffix('[]'))
        result = Expression.new(kind: :domain_check, type: inner.type, value: erased[2], args: [inner],
                                extra: { charge: true, type_mod: erased[1] })
        label = inner.instance_variable_get(:@native_collation)
        label = collation_label(erased[3]) if erased[3] && !label&.explicit
        result.instance_variable_set(:@native_collation, label) if label
        return result
      end
      if node[:kind] == :cast && !@domains.empty? && composite_has_domains?(Types.normalize(node[:type]))
        expression = deferring_domain_checks { super }
        return expression if expression.kind == :domain_check

        return Expression.new(kind: :domain_check, type: expression.type, value: [:composite, expression.type], args: [expression],
                              extra: { charge: false, type_mod: nil })
      end
      super
    end

    # A domain's check runs where it is evaluated (domain.md §4), so its value
    # is no constant to an index bound or the growth rule (cost.md §8.1).
    def constant_expression?(expression)
      return false if expression.is_a?(Expression) && expression.kind == :domain_check

      super
    end

    # A cast to a composite is checked where its value is used: by its own
    # domain_check, or by the assignment it feeds.
    def runtime_cast(value, type, source_type)
      return super if @domains.empty? || !composite_type_has_domains?(type)

      deferring_domain_checks { super }
    end

    # A composite's fields convert before the whole value is checked once.
    def deferring_domain_checks
      previous, @domain_checks_deferred = @domain_checks_deferred, true
      yield
    ensure
      @domain_checks_deferred = previous
    end

    def evaluate(expression, row, group = nil)
      if expression.kind == :domain_check
        value = evaluate(expression.args[0], row, group)
        charge_checked if expression.extra[:charge]
        value = assign(value, expression.extra[:assign]) if expression.extra[:assign]
        domain_check(value, expression.value)
        label = expression.instance_variable_get(:@native_collation)
        return label ? CollationRules.wrap(value, label) : value
      end
      super
    end

    # Apply a domain use's check plan to an already converted value (§3).
    def domain_check(value, use)
      if use.is_a?(Array)
        type = use[1]
        if type.end_with?('[]')
          each_array_element(value || []) { |element| composite_domain_check(element, type[0...-2]) }
        else
          composite_domain_check(value, type)
        end
      elsif use.end_with?('[]')
        return if value.nil?

        name = use[0...-2]
        each_array_element(value) { |element| domain_check_direct(element, name) }
      else
        domain_check_direct(value, use)
      end
    end

    def each_array_element(value, &block)
      value.each do |element|
        if element.is_a?(Array) && !element.is_a?(CompositeValue)
          each_array_element(element, &block)
        else
          yield element
        end
      end
    end

    def domain_check_direct(value, name)
      plan = domain_plan(name)
      unless value.nil?
        if plan[:inner_use]
          domain_check(value, plan[:inner_use])
        elsif plan[:composite]
          composite_domain_check(value, plan[:composite])
        end
      end
      raise Error.new('23502', "domain #{name} does not allow null values", data_type_name: name) if value.nil? && plan[:not_null]

      plan[:checks].each do |check_name, expression|
        result = evaluate_domain_check(expression, value)
        raise Error.new('23514', "value for domain #{name} violates check constraint \"#{check_name}\"",
                        constraint_name: check_name, data_type_name: name) if result == false
      end
    end

    def evaluate_domain_check(expression, value)
      without_outer_scope { evaluate(expression, [value]) }
    end

    # A domain check or default sees only VALUE: no enclosing query's columns.
    def without_outer_scope
      outer = @outer
      @outer = []
      begin
        yield
      ensure
        @outer = outer
      end
    end

    def composite_domain_check(value, type)
      return if value.nil?

      fields = @types[type] or return
      fields.each_with_index do |field, index|
        if field[:domain]
          domain_check(value[index], field[:domain])
        elsif composite_has_domains?(field[:type])
          base = field[:type].delete_suffix('[]')
          if field[:type].end_with?('[]')
            each_array_element(value[index] || []) { |element| composite_domain_check(element, base) }
          else
            composite_domain_check(value[index], base)
          end
        end
      end
    end

    def composite_type_has_domains?(type)
      unless @native_domain_types_key.equal?(@types)
        @native_domain_types_key = @types
        @native_domain_types_cache = {}
      end
      cache = @native_domain_types_cache
      cache.key?(type) ? cache[type] : (cache[type] = composite_has_domains?(type))
    end

    def composite_has_domains?(type, seen = {})
      base = type.to_s.delete_suffix('[]')
      fields = @types[base] or return false
      return false if seen[base]

      seen[base] = true
      fields.any? { |field| field[:domain] || composite_has_domains?(field[:type], seen) }
    end

    # The check plan of domain `name`, built once per catalog version. Building it compiles each
    # level's checks; a check that casts to a domain builds that plan inside its own, bounded at 32
    # nested compiles (cost.md §7b).
    def domain_plan(name)
      key = [@domains, @types, @enums]
      unless @native_domain_plan_key&.zip(key)&.all? { |a, b| a.equal?(b) }
        @native_domain_plan_key = key
        @native_domain_plans = {}
      end
      @native_domain_plans[name] ||= build_domain_plan(name)
    end

    def build_domain_plan(name)
      chain = []
      current = name
      inner_use = nil
      loop do
        domain = @domains[current] or raise Error.new('42704', "type \"#{current}\" does not exist")
        chain << domain
        base = domain[:base]
        if base.end_with?('[]') && @domains.key?(base[0...-2])
          inner_use = base
          break
        end
        break unless @domains.key?(base)

        current = base
      end
      innermost = chain.last
      composite = inner_use.nil? && composite_has_domains?(innermost[:base]) ? innermost[:base] : nil
      checks = chain.reverse.flat_map do |domain|
        domain[:checks].sort_by { |check| check[:name].b }.map { |check| [check[:name], compile_domain_check(domain, check)] }
      end
      { not_null: chain.any? { |domain| domain[:not_null] }, checks: checks, inner_use: inner_use, composite: composite }
    end

    def compile_domain_check(domain, check)
      @native_domain_plan_depth = (@native_domain_plan_depth || 0) + 1
      verify_host_dependencies(check[:host_deps], "domain #{domain[:name]}")
      if @native_domain_plan_depth > MAX_PLAN_DEPTH
        raise Error.new('54001', "domain check plans nest more than #{MAX_PLAN_DEPTH} levels deep")
      end
      without_outer_scope { compile_bound(check[:expr], domain_value_scope(domain), check[:host_deps]) }
    ensure
      @native_domain_plan_depth -= 1
    end

    def domain_value_scope(domain)
      [{ name: VALUE_COLUMN, type: domain[:type], type_mod: domain[:type_mod], table: nil,
         collation: domain[:collation] }]
    end

    # --- CREATE DOMAIN ----------------------------------------------------------------------------

    def create_domain(statement)
      name = statement[:name]
      raise Error.new('42939', 'reserved type name') if name.start_with?('jed_')
      raise Error.new('42710', "type \"#{name}\" already exists") if user_type_name?(name)

      base = Types.normalize(statement[:base])
      modifier = statement[:base_mod]
      inherited = nil
      if (erased = domain_erase(base, modifier))
        type, type_mod, base, collation = erased
        inherited = @domains[base] unless base.end_with?('[]')
      else
        raise Error.new('42704', "type \"#{base}\" does not exist") if Sequences::SERIAL_TYPES.key?(base)

        begin
          validate_type(base, modifier)
        rescue Error => error
          error.position ||= SourcePosition.of(statement) if error.sqlstate == '42704'
          raise
        end
        type, type_mod, collation = base, modifier, nil
      end
      if statement[:collation]
        unless %w[text text[]].include?(type)
          raise Error.new('42804', "collations are not supported by type #{type}")
        end
        resolve_collation(statement[:collation])
        collation = statement[:collation]
      end
      domain = { name: name, base: base, base_mod: erased ? nil : modifier, type: type, type_mod: type_mod,
                 collation: collation, stored_collation: collation, not_null: nil, default: nil,
                 checks: [] }
      names = []
      (statement[:constraint_order] || []).each_with_index do |(kind, given), _|
        next unless kind == :not_null

        domain[:not_null] = given || "#{name}_not_null"
      end
      names << domain[:not_null] if domain[:not_null]
      check_nodes = statement[:checks]
      check_nodes.each do |check|
        next unless check[:name]
        raise Error.new('42710', "constraint \"#{check[:name]}\" for domain \"#{name}\" already exists") if names.include?(check[:name])

        names << check[:name]
      end
      check_nodes.each do |check|
        check_name = check[:name] || choose_domain_check_name(name, names)
        names << check_name unless check[:name]
        domain[:checks] << { name: check_name, expr: check[:expr], not_valid: false }
      end
      domain[:checks].each { |check| check[:host_deps] = validate_domain_check(domain, check[:expr]) }
      if statement[:default]
        validate_domain_default(domain, statement[:default])
        domain[:default] = statement[:default]
      elsif inherited
        domain[:default] = inherited[:default]
      end
      @domains = @domains.merge(name => domain)
      catalog_changed
      Result.new
    end

    def choose_domain_check_name(domain, taken)
      candidate = object_name(domain, nil, 'check')
      number = 0
      while taken.include?(candidate)
        number += 1
        candidate = object_name(domain, nil, "check#{number}")
      end
      candidate
    end

    def validate_domain_check(domain, node)
      domain_expression_walk(node) do |child|
        case child[:kind]
        when :subquery, :exists then raise Error.new('0A000', 'cannot use subquery in check constraint')
        when :in then raise Error.new('0A000', 'cannot use subquery in check constraint') if child[:query]
        when :param then raise Error.new('42P02', 'there is no parameter in a domain check')
        when :call
          raise Error.new('42P20', 'window functions are not allowed in check constraints') if child[:over]
          raise Error.new('42803', 'aggregate functions are not allowed in check constraints') if Functions.aggregate_call?(child)
        end
      end
      expression = without_outer_scope { compile(node, domain_value_scope(domain)) }
      return host_dependencies(expression, check: true) if %w[boolean unknown null].include?(expression.type)

      raise boolean_argument_error(node, domain_value_scope(domain), 'argument of CHECK must be type boolean')
    end

    def validate_domain_default(domain, node)
      domain_expression_walk(node) do |child|
        case child[:kind]
        when :column then raise Error.new('0A000', 'cannot use column reference in DEFAULT expression')
        when :subquery, :exists then raise Error.new('0A000', 'cannot use subquery in DEFAULT expression')
        when :in then raise Error.new('0A000', 'cannot use subquery in DEFAULT expression') if child[:query]
        end
      end
      expression = compile(node, [])
      unless %w[unknown null].include?(expression.type) || context_assignable?(expression, domain[:type])
        position = expression_location(node, []) if expression_default?({ type: domain[:type] })
        raise Error.new('42804', "column is of type #{domain[:type]} but default expression is of type #{expression.type}",
                        hint: ErrorDetails::ASSIGNMENT_HINT, position: position)
      end
      return unless expression.kind == :literal

      # The value is read here; its length or precision is checked where it is stored.
      column = { name: domain[:name], type: domain[:type], nullable: true }
      begin
        assign(expression.value, column, expression)
      rescue Error => error
        raise expression_default?(column) ? place_value_error(error, node) : error
      end
    end

    def domain_expression_walk(node, &block)
      case node
      when Hash
        yield node if node[:kind]
        node.each_value { |child| domain_expression_walk(child, &block) if child.is_a?(Hash) || child.is_a?(Array) }
      when Array
        node.each { |child| domain_expression_walk(child, &block) }
      end
    end

    # --- ALTER DOMAIN -----------------------------------------------------------------------------

    def alter_domain(statement)
      name = statement[:name]
      domain = @domains[name]
      unless domain
        raise Error.new('42809', "#{name} is not a domain") if user_type_name?(name)

        raise Error.new('42704', "type \"#{name}\" does not exist")
      end
      domain = domain.merge(checks: domain[:checks].map(&:dup))
      case statement[:action]
      when :set_default
        validate_domain_default(domain, statement[:expr])
        domain[:default] = statement[:expr]
      when :drop_default
        return Result.new unless domain[:default]
        domain[:default] = nil
      when :drop_not_null
        return Result.new unless domain[:not_null]
        domain[:not_null] = nil
      when :set_not_null
        return Result.new if domain[:not_null]
        refuse_domain_container_uses(name)
        scan_domain_values(name) do |value, column, table|
          next unless value.nil?
          raise Error.new('23502', "column \"#{column}\" of table \"#{table_fields(table)[:table_name]}\" contains null values",
                          column_name: column, **table_fields(table))
        end
        domain[:not_null] = statement[:constraint] || "#{name}_not_null"
      when :add_check
        check_name = statement[:constraint]
        taken = domain[:checks].map { |check| check[:name] } + [domain[:not_null]].compact
        if check_name && taken.include?(check_name)
          raise Error.new('42710', "constraint \"#{check_name}\" for domain \"#{name}\" already exists")
        end
        check_name ||= choose_domain_check_name(name, taken)
        deps = validate_domain_check(domain, statement[:expr])
        unless statement[:not_valid]
          refuse_domain_container_uses(name)
          scan_domain_check(domain, name, statement[:expr])
        end
        domain[:checks] << { name: check_name, expr: statement[:expr], not_valid: statement[:not_valid], host_deps: deps }
      when :validate_constraint
        check = domain[:checks].find { |item| item[:name] == statement[:constraint] }
        unless check
          raise Error.new('42809', "constraint \"#{statement[:constraint]}\" of domain \"#{name}\" is not a check constraint") if domain[:not_null] == statement[:constraint]

          raise Error.new('42704', "constraint \"#{statement[:constraint]}\" of domain \"#{name}\" does not exist")
        end
        return Result.new unless check[:not_valid]
        refuse_domain_container_uses(name)
        scan_domain_check(domain, name, check[:expr])
        check[:not_valid] = false
      when :drop_constraint
        target = statement[:constraint]
        if domain[:not_null] == target
          domain[:not_null] = nil
        elsif domain[:checks].any? { |check| check[:name] == target }
          domain[:checks] = domain[:checks].reject { |check| check[:name] == target }
        elsif statement[:if_exists]
          return Result.new
        else
          raise Error.new('42704', "constraint \"#{target}\" of domain \"#{name}\" does not exist")
        end
      when :rename_constraint
        old, new_name = statement[:constraint], statement[:new_name]
        check = domain[:checks].find { |item| item[:name] == old }
        unless check || domain[:not_null] == old
          raise Error.new('42704', "constraint \"#{old}\" for domain \"#{name}\" does not exist")
        end
        taken = domain[:checks].map { |item| item[:name] } + [domain[:not_null]].compact
        if taken.include?(new_name)
          raise Error.new('42710', "constraint \"#{new_name}\" for domain \"#{name}\" already exists")
        end
        check ? check[:name] = new_name : domain[:not_null] = new_name
      when :rename
        return rename_domain(name, statement[:new_name])
      else
        raise Error.new('0A000', "ALTER DOMAIN #{statement[:action]} is not supported")
      end
      @domains = @domains.merge(name => domain)
      catalog_changed
      Result.new
    end

    def rename_domain(name, new_name)
      raise Error.new('42710', "type \"#{new_name}\" already exists") if user_type_name?(new_name)
      raise Error.new('42939', 'reserved type name') if new_name.start_with?('jed_')

      dependent_view = @views.any? do |_, view|
        refs = view[:type_dependencies] || view_catalog_dependencies(view[:query], view_schema(view))[1]
        refs.include?(name)
      end
      stored = @tables.values.any? do |table|
        cast_type_named([table[:columns].map { |column| [column[:default], column[:generated], column[:checks]] },
                         table[:constraints], (table[:indexes] || []).map { |index| [index[:elements], index[:where]] }], [name])
      end
      stored ||= @domains.values.any? { |domain| cast_type_named([domain[:default], domain[:checks].map { |check| check[:expr] }], [name]) }
      raise Error.new('0A000', "cannot rename domain #{name} because a view or stored expression names it") if dependent_view || stored

      rename = lambda do |use|
        next use unless use.is_a?(String)

        use == name ? new_name : (use == "#{name}[]" ? "#{new_name}[]" : use)
      end
      @domains = @domains.to_h do |key, domain|
        domain = domain.merge(base: rename.(domain[:base]))
        key == name ? [new_name, domain.merge(name: new_name)] : [key, domain]
      end
      @types = @types.transform_values do |fields|
        fields.map { |field| field[:domain] ? field.merge(domain: rename.(field[:domain])) : field }
      end
      @tables.each_key.to_a.each do |key|
        table = @tables[key]
        next unless table[:columns].any? { |column| column[:domain] }

        @tables[key] = table.merge(columns: table[:columns].map { |column| column[:domain] ? column.merge(domain: rename.(column[:domain])) : column })
      end
      catalog_changed
      Result.new
    end

    # Whether a domain use (`d` or `d[]`, direct) reaches domain `target` through its chain.
    def domain_chain_includes?(use, target)
      current = use
      seen = {}
      while current && !seen[current]
        return true if current == target

        seen[current] = true
        current = @domains[current]&.dig(:base)
        current = nil if current&.end_with?('[]')
      end
      false
    end

    def refuse_domain_container_uses(name)
      ordered_domain_tables.each do |table|
        table[:columns].each do |column|
          use = column[:domain]
          contained = use&.end_with?('[]') && domain_chain_includes?(use[0...-2], name)
          contained ||= composite_reaches_domain?(column[:type], name)
          if contained
            raise Error.new('0A000', "cannot alter type \"#{name}\" because column \"#{table[:name]}.#{column[:name]}\" uses it")
          end
        end
      end
    end

    def composite_reaches_domain?(type, name, seen = {})
      base = type.to_s.delete_suffix('[]')
      fields = @types[base] or return false
      return false if seen[base]

      seen[base] = true
      fields.any? do |field|
        use = field[:domain]
        (use && domain_chain_includes?(use.delete_suffix('[]'), name)) || composite_reaches_domain?(field[:type], name, seen)
      end
    end

    def ordered_domain_tables
      @tables.values.reject { |table| table[:database] && !%w[main temp].include?(table[:database]) }.sort_by { |table| table[:name].to_s.b }
    end

    # Each stored value of a direct use of `name` (or a domain over it): tables in name order,
    # columns in ordinal order, rows in storage order.
    def scan_domain_values(name)
      ordered_domain_tables.each do |table|
        ordinals = table[:columns].each_index.select do |index|
          use = table[:columns][index][:domain]
          use && !use.end_with?('[]') && domain_chain_includes?(use, name)
        end
        next if ordinals.empty?

        debit(full_scan_pages(table))
        charge_scan_payload(table, nil, ordinals)
        ordinals.each do |index|
          table[:rows].each do |row|
            charge
            yield row[index], table[:columns][index][:name], table
          end
        end
      end
    end

    def scan_domain_check(domain, name, node)
      expression = nil
      scan_domain_values(name) do |value, column, table|
        expression ||= without_outer_scope { compile(node, domain_value_scope(domain)) }
        if evaluate_domain_check(expression, value) == false
          raise Error.new('23514', "column \"#{column}\" of table \"#{table_fields(table)[:table_name]}\" contains values that violate the new constraint",
                          column_name: column, **table_fields(table))
        end
      end
    end

    # --- persistence ------------------------------------------------------------------------------

    def domain_storage_list
      @domains.values.map do |domain|
        base = domain[:base]
        typmod = if domain[:base_mod]
                   export_column({ name: '', type: base.delete_suffix('[]'), type_mod: domain[:base_mod], nullable: true })
                 else
                   {}
                 end
        { name: domain[:name], base: base, domain: true, not_null: domain[:not_null],
          default: domain[:default] && catalog_expression(domain[:default]),
          collation: domain[:stored_collation],
          checks: domain[:checks].sort_by { |check| check[:name].b }.map { |check| [check[:name], catalog_expression(check[:expr]), !!check[:not_valid], check[:host_deps]] },
          precision: typmod[:precision], scale: typmod[:scale], varchar_len: typmod[:varchar_len], temporal: typmod[:temporal] }
      end
    end

    def import_domains(entries)
      records = entries.to_h do |entry|
        modifier = import_column({ name: '', type: entry[:base].delete_suffix('[]'), precision: entry[:precision], scale: entry[:scale],
                                   varchar_len: entry[:varchar_len], temporal: entry[:temporal] })[:type_mod]
        detail = "domain #{entry[:name].inspect}"
        [entry[:name], { name: entry[:name], base: entry[:base], base_mod: modifier, stored_collation: entry[:collation],
                         not_null: entry[:not_null],
                         default: entry[:default] && parse_stored_expression(entry[:default], "default of #{detail}"),
                         checks: entry[:checks].map { |check_name, text, not_valid, deps| { name: check_name, host_deps: deps, expr: parse_stored_expression(text, "check constraint #{check_name.inspect} of #{detail}"), not_valid: not_valid } } }]
      end
      resolve = lambda do |name, seen|
        record = records[name]
        return record if record[:type]
        raise Error.new('XX001', 'a cycle of domain bases') if seen.include?(name)

        base = record[:base]
        element = base.end_with?('[]')
        base_name = element ? base[0...-2] : base
        if records.key?(base_name)
          inner = resolve.(base_name, seen + [name])
          record[:type] = element ? "#{inner[:type]}[]" : inner[:type]
          record[:type_mod] = inner[:type_mod]
          record[:collation] = record[:stored_collation] || (element ? nil : inner[:collation])
        else
          record[:type], record[:type_mod] = base, record[:base_mod]
          record[:collation] = record[:stored_collation]
        end
        record
      end
      records.each_key { |name| resolve.(name, []) }
      @domains = records
    end

    def export_column(column, composite: false)
      return super unless column[:domain]

      plain = column.reject { |key, _| %i[default type_mod typmod].include?(key) }
      plain = plain.merge(collation: nil) if column[:collation_inherited]
      result = super(plain, composite: composite)
      result[:domain] = column[:domain]
      result[:default_expr] = catalog_expression(column[:default]) if column[:default] && !column[:generated]
      result
    end

    def import_column(column)
      result = super
      use = column[:domain] or return result
      result[:domain] = use
      domain = @domains[use.delete_suffix('[]')]
      if domain
        result[:type_mod] = domain[:type_mod]
        if !result[:collation] && domain[:collation]
          result[:collation] = domain[:collation]
          result[:collation_inherited] = true
        end
      end
      result
    end

    def introspection_type(column)
      return column[:domain] if column[:domain]

      super
    end

    def introspection_default(column)
      return catalog_expression(column[:default]) if column[:domain] && column[:default]

      super
    end
  end
end
