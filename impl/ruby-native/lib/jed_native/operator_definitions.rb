# frozen_string_literal: true

module JedNative
  class Parser
    def definition_operator
      syntax('expected operator symbol') unless current.kind == :symbol && Lexer.operator_symbol?(current.value)
      advance.value
    end

    def create_operator_statement
      unsupported('operator classes are not supported') if at?('class') || at?('family')
      name = definition_operator
      expect('(')
      options = {}
      places = {}
      separated { operator_attribute(options, places) }
      expect(')')
      semantic('0A000', "operator #{name} cannot be overloaded") if options['leftarg'] && OperatorDefinitions::CLOSED.include?(name)
      semantic('42P13', 'operator function must be specified') unless options['function']
      unless options['rightarg']
        semantic('42P13', 'operator right argument type must be specified', detail: 'Postfix operators are not supported.') if options['leftarg']
        semantic('42P13', 'operator argument types must be specified')
      end
      args = placed([options.fetch('leftarg', ''), options['rightarg']], nil, types: places.values_at('leftarg', 'rightarg'))
      { kind: :create_operator, name: name, function: options['function'], args: args, commutator: options.fetch('commutator', ''),
        negator: options.fetch('negator', ''), restrict: options['restrict'] }
    end

    # A repeated attribute takes its last value, as in PostgreSQL.
    def operator_attribute(options, places)
      word = definition_attribute
      word = 'function' if word == 'procedure'
      valued = accept('=')
      code, message = if %w[join hashes merges].include?(word) then ['0A000', "CREATE OPERATOR ... #{word.upcase} is not supported"]
                      elsif !%w[function leftarg rightarg commutator negator restrict].include?(word) then ['42601', "operator attribute \"#{word}\" not recognized"]
                      end
      valued ? reject(code, message) : raise(Error.new(code, message)) if code
      syntax("#{word} requires a parameter") unless valued
      options[word] = case word
                      when 'function', 'restrict' then identifier
                      when 'leftarg', 'rightarg'
                        type, places[word] = definition_type
                        type
                      else definition_operator
                      end
    end

    def drop_operator_statement
      unsupported('operator classes are not supported') if at?('class') || at?('family')
      skip = if_exists
      targets = separated do
        name = definition_operator
        expect('(')
        left = at?('none') && at?(',', 1) && accept('none') ? ['', nil] : definition_type
        raise Error.new('42601', 'missing argument', hint: 'Use NONE to denote the missing argument of a unary operator.') unless accept(',')
        right = definition_type
        expect(')')
        { name: name, args: [left, right].map(&:first) }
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
    # Comparisons and pattern matches, whose meaning comes from the types (builtin-registration.md D8).
    CLOSED = %w[= <> != < > <= >= ~ ~* !~ !~* ~~ ~~* !~~ !~~*].freeze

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
      env = (@environment || Environment.new).with(host: registry, functions: functions, scope: :database)
      if left.empty?
        raise Error.new('42P13', 'prefix operator cannot have a commutator') unless defn[:commutator].empty?
        env = env.register_prefix_operator(name, defn[:function], right)
        fn = env.host.prefix_operators_for(name).last
      else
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

    def change_operator(stmt)
      if stmt[:kind] == :create_operator
        stmt[:args].each_with_index do |type, i|
          check_concrete_type(type, SourcePosition.part(stmt[:args], :types)&.[](i), 'an operator') unless type.empty?
        end
        restrict = RESTRICTIONS.index(stmt[:restrict] || 'opaque')
        stmt = stmt.merge(restrict: restrict || 0)
        bind_operator(stmt, host_registry)
        raise Error.new('22023', 'unknown selectivity class (RESTRICT takes match, matching or opaque)') unless restrict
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
          next if signature_type_missing?(target[:args].reject(&:empty?), stmt[:if_exists])
          d = operator_definitions.find { |op| op[:name] == target[:name] && op[:args] == target[:args] }
          if !d
            preloaded = host_registry.operators_for(target[:name]).any? { |op| [op.left, op.right] == target[:args] }
            raise Error.new('2BP01', 'cannot drop built-in operator') if preloaded || builtin_operator_signature?(target[:name], target[:args])
          end
          raise Error.new('42883', 'operator does not exist') unless d || stmt[:if_exists]
          d
        end.uniq
        return Result.new if targets.empty?
        drop_definitions(targets, stmt[:cascade])
      end
      catalog_changed
      Result.new
    end
  end
end
