# frozen_string_literal: true

module JedNative
  class Parser
    def cast_statement(drop)
      skip = if_exists if drop
      expect('(')
      source = definition_type
      expect('as')
      types = [source, definition_type]
      expect(')')
      if drop
        cascade = accept('cascade')
        accept('restrict') unless cascade
        return { kind: :drop_cast, args: types.map(&:first), cascade: cascade, if_exists: skip }
      end
      unsupported('cast without function') if at?('without')
      expect('with')
      unsupported('cast with inout') if at?('inout')
      expect('function')
      fn = function_target
      context = 0
      if accept('as')
        if accept('implicit')
          context = 2
        else
          expect('assignment')
          context = 1
        end
      end
      { kind: :create_cast, args: definition_types(types), function: fn[:name], signature: fn[:args], context: context }
    end
  end

  class FileFormat
    def cast_entry(stmt)
      data = (stmt[:args] + [stmt[:function]]).map { |s| length16(s) + s.b }.join.b
      decode_definition(CAT_CAST, stmt[:args].join(','), data << stmt[:context])
    end
  end

  module CastDefinitions
    CONTEXTS = %i[explicit assignment implicit].freeze
    def cast_definitions
      (@stored_definitions || []).select { |d| d[:group] == FileFormat::CAT_CAST }
    end

    def bind_casts(registry)
      return registry if cast_definitions.empty?
      casts = registry.casts.dup
      cast_definitions.each do |d|
        source, target = d[:args]
        fn = host_functions_named(d[:function]).find { |f| f.args == [source] && f.result == target }
        next unless fn
        casts[d[:args]] = HostCast.new(source: source, target: target, function: fn,
                                       context: CONTEXTS.fetch(d[:context]), cost: 10).freeze
      end
      registry.with(casts: casts)
    end

    def cast_catalog_rows
      cast_definitions.sort_by { |d| d[:key].b }.map do |d|
        source, target = d[:args]
        context = CONTEXTS.fetch(d[:context]).to_s
        sql = "CREATE CAST (#{source} AS #{target}) WITH FUNCTION #{catalog_identifier(d[:function])}(#{source})"
        sql << " AS #{context.upcase}" unless d[:context].zero?
        [source, target, d[:function], context, sql]
      end
    end

    def change_cast(stmt)
      before = cast_definitions
      stmt[:kind] == :drop_cast ? drop_cast(stmt) : create_cast(stmt)
      catalog_changed unless cast_definitions == before
      Result.new
    end

    def drop_cast(stmt)
      return if signature_type_missing?(stmt[:args], stmt[:if_exists])
      existing = cast_definitions.select { |d| d[:args] == stmt[:args] }
      return drop_definitions(existing, stmt[:cascade]) unless existing.empty?
      source, target = stmt[:args]
      if registered_cast(source, target) || FunctionCatalog::CAST_MODES.key?(stmt[:args])
        raise Error.new('2BP01', "cannot drop cast from #{source} to #{target} because it is required by the database system")
      end
      raise Error.new('42704', "cast from type #{source} to type #{target} does not exist") unless stmt[:if_exists]
    end

    def create_cast(stmt)
      source, target = stmt[:args]
      places = SourcePosition.part(stmt[:args], :types) || []
      stmt[:args].zip(places) { |type, position| check_concrete_type(type, position, 'a cast') }
      if stmt[:args].all? { |type| preloaded_cast_type?(type.delete_suffix('[]')) }
        raise Error.new('42501', "must be owner of type #{source} or type #{target}")
      end
      raise Error.new('42P17', 'source data type and target data type are the same') if source == target
      args, result = cast_function(stmt)
      raise Error.new('42P17', 'argument of cast function must match or be binary-coercible from source data type') unless args.first == source
      raise Error.new('42P17', 'return data type of cast function must match or be binary-coercible to target data type') unless result == target
      if cast_definitions.any? { |d| d[:args] == stmt[:args] } || registered_cast(source, target)
        raise Error.new('42710', "cast from type #{source} to type #{target} already exists")
      end
      @stored_definitions = (@stored_definitions || []) + [FileFormat.new.cast_entry(stmt)]
    end

    def preloaded_cast_type?(type)
      (TypeDirectory.preloaded?(type) || Types::RANGES.key?(type)) && !host_type?(type) && !domain_type(type)
    end

    # The argument types and the result of the function a cast names, by its signature or by a name
    # that only one function has.
    def cast_function(stmt)
      name, signature = stmt.values_at(:function, :signature)
      found = host_functions_named(name).map { |fn| fn.is_a?(InternalFunction) ? fn.definition.values_at(:args, :result) : [fn.args, fn.result] }
      if signature
        raise Error.new('0A000', "a cast function taking #{signature.length} arguments is not supported: it takes the source value alone") if signature.length != 1
        check_concrete_type(signature.first, SourcePosition.part(signature, :types)&.first, 'a cast function')
        found.select! { |args, _| args == signature }
        window = (@stored_definitions || []).any? { |d| d[:group] == FileFormat::CAT_FUNCTION && d[:name] == name && d[:args] == signature && d[:returns] == 3 }
        raise Error.new('42P17', 'cast function must be a normal function') if found.empty? && window
        raise Error.new('42883', "function #{name}(#{signature.first}) does not exist") if found.empty?
      end
      raise Error.new('42883', "could not find a function named \"#{name}\"") if found.empty?
      if found.length > 1
        raise Error.new('42725', "function name \"#{name}\" is not unique", hint: 'Specify the argument list to select the function unambiguously.')
      end
      unless found.first.first.length == 1 && found.first.first.none? { |type| FunctionDefinitions::PSEUDO_TYPES.include?(type) }
        raise Error.new('0A000', "function #{name} cannot back a cast: it takes the source value alone, of a concrete type")
      end
      found.first
    end
  end
end
