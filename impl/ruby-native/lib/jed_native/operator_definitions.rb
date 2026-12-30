# frozen_string_literal: true

module JedNative
  class Parser
    def definition_operator
      syntax('expected operator symbol') unless current.kind == :symbol && Lexer.operator_symbol?(current.value)
      advance.value
    end

    def create_operator_statement
      unsupported('operator classes') if at?('class') || at?('family')
      name = definition_operator
      expect('(')
      options = {}
      separated do
        attribute = identifier
        unsupported("operator attribute #{attribute}") if %w[join hashes merges].include?(attribute)
        attribute = 'function' if attribute == 'procedure'
        syntax('duplicate operator attribute') if options.key?(attribute)
        expect('=')
        options[attribute] = case attribute
                             when 'function', 'restrict' then identifier
                             when 'leftarg', 'rightarg' then type_name.first
                             when 'commutator', 'negator' then definition_operator
                             else syntax('invalid operator attribute')
                             end
      end
      expect(')')
      raise Error.new('42P13', 'FUNCTION and RIGHTARG are required') unless options['function'] && options['rightarg']
      restrict = OperatorDefinitions::RESTRICTIONS.index(options.fetch('restrict', 'opaque'))
      raise Error.new('22023', 'unknown selectivity class') unless restrict
      { kind: :create_operator, name: name, function: options['function'],
        args: [options.fetch('leftarg', ''), options['rightarg']], commutator: options.fetch('commutator', ''),
        negator: options.fetch('negator', ''), restrict: restrict }
    end

    def drop_operator_statement
      skip = accept('if')
      expect('exists') if skip
      targets = separated do
        name = definition_operator
        expect('(')
        left = accept('none') ? '' : type_name.first
        expect(',')
        right = type_name.first
        expect(')')
        { name: name, args: [left, right] }
      end
      cascade = accept('cascade')
      accept('restrict') unless cascade
      { kind: :drop_operator, targets: targets, cascade: cascade, if_exists: skip }
    end
  end

  class FileFormat
    def operator_entry(defn)
      fields = [defn[:name], *defn[:args], defn[:function], defn[:commutator], defn[:negator]]
      bytes = fields.map { |s| length16(s) + s.b }.join.b << defn[:restrict]
      decode_definition(CAT_OPERATOR, "#{defn[:name]}(#{defn[:args].join(',')})", bytes)
    end
  end

  module OperatorDefinitions
    RESTRICTIONS = %w[opaque match matching].freeze

    def operator_definitions
      (@stored_definitions || []).select { |d| d[:group] == FileFormat::CAT_OPERATOR }
    end

    # Resolve stored operators in the same immutable registry as their functions.
    # An unavailable implementation leaves the definition visible in the catalog.
    def host_registry
      return super if !@stored_definitions || @stored_definitions.empty?
      unless @operator_defs.equal?(@stored_definitions) && @operator_env.equal?(@environment)
        registry = bind_casts(super)
        operator_definitions.each do |defn|
          begin
            registry = bind_operator(defn, registry)
          rescue Error
            next
          end
        end
        @operator_registry, @operator_defs, @operator_env = registry, @stored_definitions, @environment
      end
      @operator_registry
    end

    def builtin_operator_signature?(name, args)
      return false unless builtin_operator_symbol?(name) && !args.first.empty?
      return false if args.any? { |type| @environment&.host&.type?(type) }
      binary_type(name, *args)
      true
    rescue Error
      false
    end

    def bind_operator(defn, registry)
      name = defn[:name]
      left, right = defn[:args].map { |t| @tables.key?(t) ? 'record' : domain_param_type(t) }
      functions = host_functions_named(defn[:function])
      env = (@environment || Environment.new).with(host: registry, functions: functions)
      if left.empty?
        raise Error.new('42P13', 'prefix operator cannot have a commutator') unless defn[:commutator].empty?
        env = env.register_prefix_operator(name, defn[:function], right)
        fn = env.host.prefix_operators_for(name).last
      else
        raise Error.new('0A000', 'closed pattern operator') if %w[~ ~~].include?(name)
        raise Error.new('42723', 'built-in operator already exists') if builtin_operator_signature?(name, defn[:args])
        links = {}
        %i[commutator negator].each do |fact|
          next if defn[fact].empty?
          links[fact] = defn[fact]
          types = fact == :commutator ? [right, left] : [left, right]
          partner = registry.operators_for(defn[fact]).find { |op| [op.left, op.right] == types }
          raise Error.new('42P13', 'operator partner already linked') if partner && partner[fact] && partner[fact] != name
        end
        env = env.register_operator(name, defn[:function], left, right, **links, restrict: RESTRICTIONS.fetch(defn[:restrict]).to_sym)
        fn = env.host.operators_for(name).last.function
      end
      if defn[:negator] == name || (fn.result != 'boolean' && (!defn[:negator].empty? || defn[:restrict] != 0))
        raise Error.new('42P13', 'invalid operator facts')
      end
      env.host
    end

    def operator_catalog_rows
      operator_definitions.sort_by { |d| d[:key].b }.map do |d|
        left, right = d[:args]
        options = ["FUNCTION = #{catalog_identifier(d[:function])}"]
        options << "LEFTARG = #{left}" unless left.empty?
        options << "RIGHTARG = #{right}"
        options << "COMMUTATOR = #{d[:commutator]}" unless d[:commutator].empty?
        options << "NEGATOR = #{d[:negator]}" unless d[:negator].empty?
        restrict = RESTRICTIONS[d[:restrict]]
        options << "RESTRICT = #{restrict}" unless d[:restrict].zero?
        sql = "CREATE OPERATOR #{d[:name]} (#{options.join(', ')})"
        [d[:name], left, right, d[:function], d[:commutator], d[:negator], restrict, sql].map { |s| s.empty? ? nil : s }
      end
    end

    def drop_bound_operators(targets, cascade)
      return if targets.empty?
      used = lambda do |deps|
        (deps || []).any? do |dep|
          targets.any? do |d|
            d[:function] == dep[:name] && d[:args].reject(&:empty?) == dep[:arg_types] && dep.fetch(:roles, []).include?(d[:name])
          end
        end
      end
      tables = @tables.values.any? do |t|
        (t[:constraints] + t[:indexes]).any? { |obj| used.call(obj[:host_deps]) } ||
          t[:columns].any? { |column| used.call(column[:generated_deps]) }
      end
      raise Error.new(cascade ? '0A000' : '2BP01', 'stored expression depends on operator') if tables
      views = targets.flat_map { |d| function_view_dependencies(d) }.uniq
      if views.any?
        raise Error.new('2BP01', 'view depends on operator') unless cascade
        cascade_definition_views(views)
      end
      @stored_definitions = (@stored_definitions - targets).map do |d|
        next d unless d[:group] == FileFormat::CAT_OPERATOR
        cleared = {}
        %i[commutator negator].each do |fact|
          args = fact == :commutator ? d[:args].reverse : d[:args]
          cleared[fact] = '' if targets.any? { |t| t[:name] == d[fact] && t[:args] == args }
        end
        cleared.empty? ? d : FileFormat.new.operator_entry(d.merge(cleared))
      end
    end

    def change_operator(stmt)
      if stmt[:kind] == :create_operator
        stmt[:args].reject(&:empty?).each do |type|
          base = type.delete_suffix('[]')
          next if @tables.key?(base) || TypeDirectory.preloaded?(base) || host_registry.type?(base) || @types.key?(base) || enum_type(base) || domain_type(base) || Types::RANGES.key?(base)
          raise Error.new('0A000', 'polymorphic operator type') if base.start_with?('any')
          raise Error.new('42704', "unknown type #{base}")
        end
        bind_operator(stmt, host_registry)
        entry = FileFormat.new.operator_entry(stmt)
        defs = (@stored_definitions || []).map do |d|
          next d unless d[:group] == FileFormat::CAT_OPERATOR
          raise Error.new('42723', 'operator already exists') if d[:key] == entry[:key]
          linked = {}
          %i[commutator negator].each do |fact|
            args = fact == :commutator ? entry[:args].reverse : entry[:args]
            next unless args == d[:args] && (entry[fact] == d[:name] || d[fact] == entry[:name])
            if (!d[fact].empty? && d[fact] != entry[:name]) || (!entry[fact].empty? && entry[fact] != d[:name])
              raise Error.new('42P13', 'operator already linked')
            end
            linked[fact] = entry[:name]
            entry = FileFormat.new.operator_entry(entry.merge(fact => d[:name]))
          end
          linked.empty? ? d : FileFormat.new.operator_entry(d.merge(linked))
        end
        @stored_definitions = defs + [entry]
      else
        targets = stmt[:targets].filter_map do |target|
          d = operator_definitions.find { |op| op[:name] == target[:name] && op[:args] == target[:args] }
          if !d
            preloaded = host_registry.operators_for(target[:name]).any? { |op| [op.left, op.right] == target[:args] }
            raise Error.new('2BP01', 'cannot drop built-in operator') if preloaded || builtin_operator_signature?(target[:name], target[:args])
          end
          raise Error.new('42883', 'operator does not exist') unless d || stmt[:if_exists]
          d
        end
        return Result.new if targets.empty?
        drop_bound_operators(targets, stmt[:cascade])
      end
      catalog_changed
      Result.new
    end
  end
end
