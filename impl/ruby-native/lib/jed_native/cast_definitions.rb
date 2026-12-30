# frozen_string_literal: true

module JedNative
  class Parser
    def cast_statement(drop)
      skip = if_exists if drop
      expect('(')
      source, = type_name
      expect('as')
      target, = type_name
      expect(')')
      args = [source, target]
      if drop
        cascade = accept('cascade')
        accept('restrict') unless cascade
        return { kind: :drop_cast, args: args, cascade: cascade, if_exists: skip }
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
      { kind: :create_cast, args: args, function: fn[:name], signature: fn[:args], context: context }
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

    def drop_bound_casts(targets, cascade)
      return if targets.empty?
      used = lambda do |deps|
        Array(deps).any? do |dep|
          dep[:roles]&.include?('::') && targets.any? do |d|
            dep[:name] == d[:function] && [dep[:arg_types].first, dep[:result]] == d[:args]
          end
        end
      end
      if @tables.values.any? { |t| (t[:constraints] + t[:indexes]).any? { |obj| used.call(obj[:host_deps]) } ||
        t[:columns].any? { |col| used.call(col[:generated_deps]) } }
        raise Error.new(cascade ? '0A000' : '2BP01', 'stored expression depends on cast')
      end
      views = targets.flat_map { |d| function_view_dependencies(d) }.uniq
      if views.any?
        raise Error.new('2BP01', 'view depends on cast') unless cascade
        cascade_definition_views(views)
      end
      @stored_definitions = @stored_definitions - targets
    end

    def change_cast(stmt)
      source, target = stmt[:args]
      existing = cast_definitions.select { |d| d[:args] == stmt[:args] }
      if stmt[:kind] == :drop_cast
        if existing.empty?
          raise Error.new('2BP01', 'preloaded cast') if registered_cast(source, target)
          raise Error.new('42704', 'cast does not exist') unless stmt[:if_exists]
          return Result.new
        end
        drop_bound_casts(existing, stmt[:cascade])
      else
        owned = stmt[:args].map do |type|
          type = type.delete_suffix('[]')
          next false if TypeDirectory.preloaded?(type) || Types::RANGES.key?(type)
          next true if host_type?(type) || enum_type(type) || domain_type(type) || @types.key?(type)
          raise Error.new('42704', "unknown type #{type}")
        end
        raise Error.new('42501', 'cannot create a cast between built-in types') unless owned.any?
        raise Error.new('42710', 'cast already exists') if existing.any? || registered_cast(source, target)
        name = stmt[:function]
        candidates = host_functions_named(name)
        candidates = candidates.select { |fn| (fn.is_a?(InternalFunction) ? fn.definition[:args] : fn.args) == stmt[:signature] } if stmt[:signature]
        if candidates.empty? && !function_definition({ name: name, args: stmt[:signature] }, skip: true)
          raise Error.new('42883', 'function does not exist')
        end
        unless source != target && candidates.any? { |fn| (fn.is_a?(InternalFunction) ? fn.definition[:args] : fn.args) == [source] && fn.result == target }
          raise Error.new('42P17', 'invalid cast function')
        end
        @stored_definitions = (@stored_definitions || []) + [FileFormat.new.cast_entry(stmt)]
      end
      catalog_changed
      Result.new
    end
  end
end
