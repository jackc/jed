# frozen_string_literal: true

module JedNative
  # Types-level host awareness: a cast to a host type runs its input; a host value renders by its
  # output (HostValue#to_s). The registry is the running statement's (HostRegistry.current).
  module HostTypeCasts
    def cast(value, type, source_type: nil)
      return nil if value.nil?
      registry = HostRegistry.current
      unless registry.types.empty?
        target = type.is_a?(String) ? type : type.to_s
        unless target.end_with?(']')
          host = registry.type(target.sub(/\(.*\)\z/, ''))
          return HostTypeCasts.into(value, host) if host
        end
      end
      super
    end

    def self.into(value, host)
      case value
      when HostValue
        return value if value.type_name == host.name
        raise Error.new('42846', "cannot cast type #{value.type_name} to #{host.name}")
      when String
        return host.parse(value) unless value.is_a?(Bytea) || value.is_a?(UUID)
      end
      raise Error.new('42804', "cannot cast #{Types.infer(value)} to #{host.name}")
    end
  end
  Types.singleton_class.prepend(HostTypeCasts)

  # Host values to and from their class's storage form (host-types.md §8).
  module HostStorageValues
    def storage_value(type, value, composites = {})
      if value.is_a?(HostValue)
        stand_in = type.is_a?(HostStandIn) ? type : host_stand_in(type, value)
        return HostStandIn.to_storage(stand_in, value)
      end
      if type.is_a?(HostStandIn) && type.end_with?('[]') && value
        elem = type.element
        elements = value.map { |v| storage_value(elem, v, composites) }
        return elements unless value.respond_to?(:dimensions) && (value.dimensions.length > 1 || value.lower_bound != 1)
        return { dims: value.dimensions, lbounds: value.lower_bounds, elements: elements }
      end
      super
    end

    def host_stand_in(type, value)
      registered = value.host_type || HostRegistry.current.type(value.type_name)
      return HostStandIn.class_type(TypeDirectory::CLASS_VARBYTES, nil) unless registered
      HostStandIn.for_type(registered)
    end

    def from_storage_value(type, value, composites = {})
      return nil if value.nil?
      if type.is_a?(HostStandIn)
        if type.end_with?('[]')
          elem = type.element
          elements = value.is_a?(Hash) ? value.fetch(:elements) : value
          name = type.host[:name]
          return ArrayValue.new(elements.map { |v| from_storage_value(elem, v, composites) }, element_type: name,
                                dimensions: value.is_a?(Hash) ? value[:dims] : nil, lower_bounds: value.is_a?(Hash) ? value[:lbounds] : nil)
        end
        return HostStorageValues.host_value_from(type, value)
      end
      registry = HostRegistry.current
      if !registry.types.empty? && type.is_a?(String) && (registered = registry.type(type.sub(/\(.*\)\z/, '')))
        return registered.value(HostStandIn.lane_from_storage(HostStandIn.for_type(registered), value, registered.form))
      end
      super
    end

    def self.host_value_from(stand_in, raw)
      host = stand_in.host
      registered = HostRegistry.current.type(host[:name])
      form = HostType.form_of(host[:ident][:cls])
      lane = HostStandIn.lane_from_storage(stand_in, raw, form)
      registered && HostStorageValues.same_identity?(registered, host) ? registered.value(lane) : HostValue.new(host[:name], lane, form: form)
    end

    def self.same_identity?(registered, host)
      id = registered.identity
      id[:component] == host[:ident][:component] && id[:version] == host[:ident][:version] && id[:cls] == host[:ident][:cls] &&
        id[:width] == host[:ident][:width]
    end
  end
  Types.singleton_class.prepend(HostStorageValues)

  # The engine hands the codec its own column types; a host type there is its class's stand-in.
  module HostCodecTypes
    def host_codec_type(type)
      return type if !type.is_a?(String) || type.is_a?(HostStandIn)
      registry = HostRegistry.current
      return type if registry.types.empty?
      registry.stand_in(type) || type
    end

    def host_codec_column(column)
      type = column[:type]
      return column if !type.is_a?(String) || type.is_a?(HostStandIn)
      registry = HostRegistry.current
      return column if registry.types.empty?
      mod = column[:type_mod] || column[:typmod]
      stand_in = registry.stand_in(type, mod.is_a?(Hash) ? mod[:host] : nil)
      stand_in ? column.merge(type: stand_in, type_mod: nil, typmod: nil) : column
    end

    def host_codec_table(table)
      columns = table[:columns]
      return table if columns.nil? || HostRegistry.current.types.empty?
      mapped = columns.map { |column| host_codec_column(column) }
      mapped.each_with_index.any? { |column, i| !column.equal?(columns[i]) } ? table.merge(columns: mapped) : table
    end

    def host_codec_value(type, value)
      return HostStandIn.to_storage(type, value) if value.is_a?(HostValue) && type.is_a?(HostStandIn)
      if type.is_a?(HostStandIn) && value.is_a?(String) && %w[i16 i32 i64].include?(type.to_s)
        return HostStandIn.to_storage(type, HostValue.new(type.host[:name], value))
      end
      value
    end

    def encode_value(type, value)
      type = host_codec_type(type)
      super(type, host_codec_value(type, value))
    end

    def decode_value(type, buf, pos, fetch = nil) = super(host_codec_type(type), buf, pos, fetch)

    def key_body(type, value, collation = nil)
      type = host_codec_type(type)
      super(type, host_codec_value(type, value), collation)
    end

    def plan_record(table, key, row, cap, **options) = super(host_codec_table(table), key, row, cap, **options)
    def compression_units(table, key, row, cap) = super(host_codec_table(table), key, row, cap)
    def leaf_columns(columns, pk) = super(columns.map { |column| host_codec_column(column) }, pk)
    def tree_fixed_key?(table) = super(host_codec_table(table))
    def fixed_width(col) = super(col.is_a?(Hash) ? host_codec_column(col) : host_codec_type(col))
    def string_col?(c) = super(host_codec_column(c))
    def offset_col?(c) = super(host_codec_column(c))
    def bits_col?(c) = super(host_codec_column(c))
  end
  FileFormat.prepend(HostCodecTypes)

  module HostEngine
    def host_registry = @environment ? @environment.host : HostRegistry::EMPTY
    def host_type(name)
      return nil if name.nil?
      registry = host_registry
      return nil if registry.types.empty?
      registry.type(name.to_s.sub(/\(.*\)\z/, ''))
    end
    def host_type?(name) = !host_type(name).nil?

    def run(statement, params = [])
      registry = host_registry
      return super if registry.empty? && HostRegistry.current.equal?(registry)
      HostRegistry.with_current(registry) { super }
    end

    def validate_type(type, modifier = nil)
      if (host = host_type(type))
        if modifier && !host.typmod?
          raise Error.new('0A000', "a type modifier is not supported for type #{host.name}")
        end
        return
      end
      if type.is_a?(String) && type.end_with?('[]') && (host = host_type(type.delete_suffix('[]').sub(/\[\]\z/, '')))
        return
      end
      super
    end

    # --- casts (host-types.md §5) ------------------------------------------------------------------

    STRING_TYPES = %w[text bpchar varchar unknown].freeze

    def compile(node, columns)
      return super unless node.is_a?(Hash)
      if node[:kind] == :cast && node[:adopted_literal]
        type = Types.normalize(node[:type])
        return Expression.new(kind: :literal, type: type, value: cast_value(node[:expr][:value], type, source_type: 'text'),
                              extra: { kind: :literal })
      end
      if UNIFYING_KINDS.include?(node[:kind]) && (rebuilt = compile_unifying(node, columns))
        return super(rebuilt, columns)
      end
      registry = host_registry
      return super if registry.empty?
      case node[:kind]
      when :cast
        resolved = compile_host_cast(node, columns)
        return resolved if resolved
      when :call
        if host_function_name?(node[:name])
          resolved = compile_host_function_call(node, columns)
          return resolved if resolved
        end
      when :binary
        resolved = compile_host_operator(node, columns)
        case resolved
        when Expression then return resolved
        when Array
          left, right = resolved
          return super(node.merge(left: { kind: :resolved_expression, expression: left },
                                  right: { kind: :resolved_expression, expression: right }), columns)
        when :builtin_first
          begin
            return super
          rescue Error => error
            raise unless %w[42883 42804].include?(error.sqlstate)
            left, right = compile(node[:left], columns), compile(node[:right], columns)
            operator = resolve_host_operator(node[:op].to_s.downcase, registry.operators_for(node[:op].to_s.downcase), left, right)
            raise unless operator
            arguments = adopt_host_slots([left, right], [operator.left, operator.right])
            return Expression.new(kind: :host_call, type: operator.function.result, value: operator.function, args: arguments,
                                  extra: { operator: node[:op].to_s.downcase })
          end
        end
      end
      super
    end

    def host_cast_types(type)
      base = Types.normalize(type).to_s
      array = base.end_with?('[]')
      base = base.sub(/(\[\])+\z/, '')
      [base.sub(/\(.*\)\z/, ''), array]
    end

    def registered_cast(source, target)
      registry = host_registry
      return nil if registry.casts.empty?
      registry.cast(source, target)
    end

    # A cast with a host type on either side, or a registered cast between built-in types; nil leaves
    # the built-in resolution to answer.
    def compile_host_cast(node, columns)
      target_name, target_array = host_cast_types(node[:type])
      target_host = host_type(target_name)
      operand_preview = nil
      unless target_host
        return nil if host_registry.casts.empty? && !node_may_be_host?(node[:expr])
      end
      operand = compile(node[:expr], columns)
      source_name, source_array = host_cast_types(operand.type)
      source_host = host_type(source_name)
      if !target_host && !source_host
        return nil unless (cast = registered_cast(source_name, target_name)) && source_array == target_array
        return nil if builtin_cast?(source_name, target_name)
        return host_cast_expression(cast, operand, target_array ? "#{target_name}[]" : target_name, target_array, node)
      end
      target = target_array ? "#{target_name}[]" : target_name
      if source_array != target_array && !%w[unknown null].include?(operand.type)
        if target_host && !source_array && STRING_TYPES.include?(source_name)
          # text → H[]: the array input
        else
          raise Error.new('42846', "cannot cast type #{operand.type} to #{target}")
        end
      end
      if source_name == target_name
        return Expression.new(kind: :cast, type: target, args: [operand], extra: node.merge(host_identity: true))
      end
      if (cast = registered_cast(source_name, target_name))
        return host_cast_expression(cast, operand, target, target_array, node)
      end
      if target_host
        unless STRING_TYPES.include?(source_name) || %w[unknown null].include?(operand.type)
          raise Error.new('42804', "cannot cast #{operand.type} to #{target}")
        end
        return Expression.new(kind: :cast, type: target, args: [operand], extra: node)
      end
      if %w[text bpchar varchar].include?(target_name)
        return Expression.new(kind: :cast, type: Types.normalize(node[:type]), args: [operand], extra: node)
      end
      raise Error.new('0A000', "casting from #{source_name} is not supported yet")
    end

    def builtin_cast?(source, target) = FunctionCatalog::CAST_MODES.key?([source, target])

    def node_may_be_host?(node) = true

    def host_cast_expression(cast, operand, target, array, node)
      Expression.new(kind: :host_cast, type: target, value: cast.function, args: [operand],
                     extra: { array: array, node: node, cast: cast })
    end

    def evaluate(expression, row, group = nil)
      case expression.kind
      when :host_cast
        value = evaluate(expression.args[0], row, group)
        return nil if value.nil?
        function = expression.value
        if expression.extra[:array]
          return ArrayValue.new(value.map { |element| element.nil? ? nil : host_cast_call(function, element) },
                                element_type: expression.type.delete_suffix('[]'), dimensions: value.dimensions, lower_bounds: value.lower_bounds)
        end
        host_cast_call(function, value)
      when :host_call
        bind_host_result(expression.value, super)
      else super
      end
    end

    def host_cast_call(function, value)
      charge(function.cost)
      bind_host_result(function, function.call_one(value))
    end

    # A kernel's result for a declared host type, bound to the registered type (host-types.md §3).
    def bind_host_result(function, value)
      return value if value.nil?
      host = host_type(function.result)
      return value unless host
      unless value.is_a?(HostValue) && value.type_name == host.name
        raise Error.new('22000', "host function #{function.name} returned #{Types.infer(value)}, expected #{host.name}")
      end
      return value if value.host_type.equal?(host)
      host.check_lane(value.lane)
      host.value(value.lane)
    end

    def expression_work(expression)
      return super unless expression.is_a?(Expression) && expression.kind == :host_cast
      expression.value.cost + expression_work(expression.args[0])
    end

    def plan_expression(expression)
      if expression.kind == :host_call && expression.extra.is_a?(Hash) && (op = expression.extra[:operator])
        return "(#{plan_expression(expression.args[0])} #{op} #{plan_expression(expression.args[1])})"
      end
      return super unless expression.kind == :host_cast
      "cast(#{plan_expression(expression.args[0])} as #{expression.type})"
    end

    # --- host function and operator resolution (host-types.md §6.2, extensibility.md §4.2.2) ----------

    BUILTIN_CATEGORIES = {
      'i16' => ['N', false], 'i32' => ['N', false], 'i64' => ['N', false], 'decimal' => ['N', false],
      'f32' => ['N', false], 'f64' => ['N', true], 'boolean' => ['B', true], 'text' => ['S', true],
      'bpchar' => ['S', false], 'bytea' => ['U', false], 'uuid' => ['U', false], 'timestamp' => ['D', false],
      'timestamptz' => ['D', true], 'date' => ['D', false], 'time' => ['D', false], 'interval' => ['T', true],
      'json' => ['U', false], 'jsonb' => ['U', false], 'jsonpath' => ['U', false]
    }.freeze
    COMPARISON_OPERATORS = %w[= <> != < <= > >=].freeze

    def type_category(type)
      return ['A', false] if type.end_with?('[]')
      if (host = host_type(type))
        return [host.category, host.preferred]
      end
      return ['R', false] if Types::RANGES.key?(type)
      BUILTIN_CATEGORIES.fetch(type, ['U', false])
    end

    # An argument as resolution sees it: its type, and whether it is unknown (NULL, an untyped string
    # literal, an untyped parameter) or an untyped string literal.
    def host_argument_kind(expression)
      untyped = expression.kind == :literal && expression.extra.is_a?(Hash) && expression.extra[:untyped]
      return :null if %w[unknown null].include?(expression.type)
      return :string if untyped && expression.value.is_a?(String)
      return :integer if untyped && expression.value.is_a?(Integer)
      :typed
    end

    # The cost of passing an argument into a slot, or nil: 0 exact or unknown, 1 a built-in implicit
    # widening, 10 a registered implicit cast.
    def host_slot_cost(expression, kind, slot)
      type = expression.type
      return 0 if type == slot
      case kind
      when :null then return 0
      when :string then return 0 if host_type?(slot) || BUILTIN_CATEGORIES.key?(slot) && slot != 'boolean' || slot.end_with?('[]')
      when :integer
        return 0 if %w[i16 i32].include?(slot) && expression.value.between?(*Types::INTEGER_BOUNDS.fetch(slot).then { |l, h| [l, h - 1] })
        return 1 if %w[decimal f32 f64].include?(slot)
      end
      return 1 if FunctionCatalog::CAST_MODES[[type, slot]] == 'implicit'
      return 1 if Types::INTEGER_BITS.key?(type) && Types::INTEGER_BITS.key?(slot) && Types::INTEGER_BITS[type] <= Types::INTEGER_BITS[slot]
      cast = registered_cast(type, slot)
      return 10 if cast && cast.context == :implicit
      nil
    end

    # Selects among candidates (each with #args) for the arguments: exact first, then the cheapest
    # conversions, unknown positions narrowed by category; nil when none admits the call.
    def select_host_candidate(name, candidates, arguments, kinds)
      scored = candidates.filter_map do |candidate|
        next unless candidate_args(candidate).length == arguments.length
        total = 0
        ok = candidate_args(candidate).each_with_index.all? do |slot, index|
          cost = host_slot_cost(arguments[index], kinds[index], slot)
          total += cost if cost
          cost
        end
        [candidate, total] if ok
      end
      return nil if scored.empty?
      unknown = kinds.each_index.select { |index| %i[null string].include?(kinds[index]) }
      if unknown.any? && scored.any? { |_, total| total.positive? }
        # An unknown argument beside a typed argument that needs a coercion is not resolved (§12).
        scored = scored.select { |_, total| total.zero? }
        return nil if scored.empty?
      end
      minimum = scored.map(&:last).min
      kept = scored.select { |_, total| total == minimum }.map(&:first)
      return kept.first if kept.length == 1
      raise Error.new('42725', "function #{name} is not unique") if unknown.empty?
      kept = narrow_by_category(name, kept, unknown)
      kept.first
    end

    def candidate_args(candidate) = candidate.respond_to?(:args) ? candidate.args : [candidate.left, candidate.right]

    def narrow_by_category(name, kept, unknown)
      unknown.each do |index|
        slots = kept.map { |candidate| candidate_args(candidate)[index] }
        categories = slots.map { |slot| type_category(slot)[0] }
        category = if categories.include?('S') then 'S'
                   elsif categories.uniq.length == 1 then categories.first
                   else raise Error.new('42725', "function #{name} is not unique")
                   end
        kept = kept.select { |candidate| type_category(candidate_args(candidate)[index])[0] == category }
        preferred = kept.select { |candidate| type_category(candidate_args(candidate)[index])[1] }
        kept = preferred unless preferred.empty?
      end
      raise Error.new('42725', "function #{name} is not unique") unless kept.length == 1
      kept
    end

    # Converts compiled arguments into the selected slots.
    def adopt_host_slots(arguments, slots)
      arguments.each_with_index.map do |argument, index|
        slot = slots[index]
        next argument if argument.type == slot
        if %w[unknown null].include?(argument.type)
          argument.type = slot
          next argument
        end
        if argument.kind == :literal && argument.extra.is_a?(Hash) && argument.extra[:untyped]
          argument.value = cast_value(argument.value, slot, source_type: argument.type)
          argument.type = slot
          next argument
        end
        if (cast = registered_cast(argument.type, slot))
          next host_cast_expression(cast, argument, slot, false, nil)
        end
        Expression.new(kind: :cast, type: slot, args: [argument], extra: { kind: :cast, type: slot, implicit: true })
      end
    end

    def compile_host_function_call(node, columns)
      functions = host_functions_named(node[:name])
      return nil if functions.empty?
      return nil if node[:over] || node[:filter] || node[:distinct] || node[:within_group] || !(node[:order_by] || []).empty?
      args = node[:args] || []
      return nil if args.any? { |arg| arg[:kind] == :star }
      arguments = args.map { |arg| compile(arg, columns) }
      return nil if builtin_function_signature?(node[:name], arguments.map(&:type))
      kinds = arguments.map { |argument| host_argument_kind(argument) }
      function = select_host_candidate(node[:name], functions, arguments, kinds)
      return nil unless function
      arguments = adopt_host_slots(arguments, function.args)
      Expression.new(kind: :host_call, type: function.result, value: function, args: arguments)
    end

    # A binary operator over a host type, or one the built-in operators reject.
    def compile_host_operator(node, columns)
      op = node[:op].to_s.downcase
      return nil unless HostTypeRegistration::OVERLOADABLE_OPERATORS.include?(op) || COMPARISON_OPERATORS.include?(op)
      left, right = compile(node[:left], columns), compile(node[:right], columns)
      left_host, right_host = host_type?(left.type.sub(/(\[\])+\z/, '')), host_type?(right.type.sub(/(\[\])+\z/, ''))
      return compile_host_comparison(op, left, right) if COMPARISON_OPERATORS.include?(op)
      operators = host_registry.operators_for(op)
      unless left_host || right_host
        return nil if operators.empty?
        return :builtin_first
      end
      operator = resolve_host_operator(op, operators, left, right)
      raise Error.new('42883', "operator does not exist: #{left.type} #{op} #{right.type}") unless operator
      arguments = adopt_host_slots([left, right], [operator.left, operator.right])
      Expression.new(kind: :host_call, type: operator.function.result, value: operator.function, args: arguments,
                     extra: { operator: op })
    end

    def resolve_host_operator(op, operators, left, right)
      kinds = [host_argument_kind(left), host_argument_kind(right)]
      unknown = kinds.map { |kind| %i[null string].include?(kind) }
      if unknown[0] ^ unknown[1]
        other = unknown[0] ? right.type : left.type
        same = operators.find { |operator| operator.left == other && operator.right == other }
        return same if same
      end
      if unknown[0] && unknown[1]
        candidates = operators.select { |operator| [operator.left, operator.right].all? { |slot| host_slot_cost(left, :string, slot) } }
        return nil if candidates.empty?
        kept = narrow_by_category(op, candidates, [0, 1]) rescue raise(Error.new('42725', "operator is not unique: unknown #{op} unknown"))
        if builtin_operator_symbol?(op)
          raise Error.new('42725', "operator is not unique: unknown #{op} unknown")
        end
        return kept.first
      end
      select_host_candidate(op, operators, [left, right], kinds)
    end

    def builtin_operator_symbol?(op) = %w[<< >> && @> <@ &< &> -|- + - * / % ||].include?(op)

    def compile_host_comparison(op, left, right)
      lt, rt = left.type, right.type
      return nil if lt == rt
      left_host, right_host = host_type(lt), host_type(rt)
      return nil unless left_host || right_host
      return nil if %w[unknown null].include?(lt) || %w[unknown null].include?(rt)
      kinds = [host_argument_kind(left), host_argument_kind(right)]
      return nil if kinds.include?(:string)
      to_right = registered_cast(lt, rt)
      to_left = registered_cast(rt, lt)
      to_right = nil unless to_right&.context == :implicit
      to_left = nil unless to_left&.context == :implicit
      if to_right && !to_left
        left = host_cast_expression(to_right, left, rt, false, nil)
      elsif to_left && !to_right
        right = host_cast_expression(to_left, right, lt, false, nil)
      else
        name = left_host ? lt : rt
        raise Error.new('42804', "cannot compare a #{name} value with a non-#{name} value")
      end
      [left, right]
    end

    # --- unification (host-types.md §5.3) ------------------------------------------------------------

    UNIFYING_KINDS = %i[call case array].freeze
    UNIFYING_CALLS = %w[coalesce greatest least].freeze
    ADOPTING_CATEGORIES = %w[U D T].freeze

    def untyped_string_node?(node)
      node.is_a?(Hash) && node[:kind] == :literal && node[:untyped] && node[:value].is_a?(String)
    end

    def null_node?(node) = node.is_a?(Hash) && node[:kind] == :literal && node[:value].nil? && %w[null unknown].include?(node[:type].to_s)

    def host_involved?(type)
      return false if host_registry.types.empty? || !type.is_a?(String)
      host_type?(type.sub(/(\[\])+\z/, ''))
    end

    # A common type a bare string literal is read as (rather than staying text).
    def literal_adopting?(type)
      return false if type.nil? || %w[unknown null text].include?(type)
      return true if type.end_with?('[]') || Types::RANGES.key?(type) || host_involved?(type)
      ADOPTING_CATEGORIES.include?(BUILTIN_CATEGORIES.fetch(type, ['N'])[0])
    end

    def unify_form(node)
      case node[:kind]
      when :call then node[:name].to_s.upcase
      when :case then 'CASE/WHEN'
      else 'ARRAY'
      end
    end

    # The inputs of a unifying form as [nodes, rebuild] — rebuild takes the replacement nodes.
    def unify_inputs(node)
      case node[:kind]
      when :call
        name = node[:name].to_s.downcase
        return nil unless UNIFYING_CALLS.include?(name) && !node[:over] && !node[:filter] && node[:args].is_a?(Array)
        [node[:args], ->(nodes) { node.merge(args: nodes) }]
      when :case
        branches = node[:branches]
        values = branches.map { |branch| branch.is_a?(Array) ? branch[1] : branch[:then] }
        inputs = values + [node[:else]].compact
        rebuild = lambda do |nodes|
          new_branches = branches.each_with_index.map do |branch, index|
            branch.is_a?(Array) ? [branch[0], nodes[index]] : branch.merge(then: nodes[index])
          end
          node.merge(branches: new_branches, else: node[:else] ? nodes[branches.length] : nil)
        end
        [inputs, rebuild]
      when :array
        args = node[:args] || node[:elements]
        return nil unless args.is_a?(Array) && !args.empty?
        [args, ->(nodes) { node.merge(args: nodes, elements: nil).compact }]
      end
    end

    def compile_unifying(node, columns)
      inputs, rebuild = unify_inputs(node)
      return nil unless inputs
      literal = inputs.any? { |input| untyped_string_node?(input) }
      return nil if !literal && host_registry.types.empty?
      compiled = inputs.map { |input| compile(input, columns) }
      typed = inputs.each_index.reject { |index| untyped_string_node?(inputs[index]) || %w[unknown null].include?(compiled[index].type) }
      types = typed.map { |index| compiled[index].type }
      return super_resolved(rebuild, compiled) if types.empty?
      form = unify_form(node)
      target = if types.any? { |type| host_involved?(type) }
                 host_select_common_type(form, types)
               else
                 begin
                   types.reduce { |a, b| common_type(a, b) }
                 rescue Error
                   nil
                 end
               end
      return super_resolved(rebuild, compiled) unless target
      if literal && literal_adopting?(target)
        inputs.each_index do |index|
          next unless untyped_string_node?(inputs[index])
          compiled[index] = Expression.new(kind: :literal, type: target, value: cast_value(inputs[index][:value], target, source_type: 'text'),
                                           extra: { kind: :literal })
        end
      end
      if host_involved?(target)
        typed.each do |index|
          expression = compiled[index]
          next if expression.type == target
          compiled[index] = host_unify_conversion(expression, target)
        end
      end
      super_resolved(rebuild, compiled)
    end

    def super_resolved(rebuild, compiled)
      rebuild.call(compiled.map { |expression| { kind: :resolved_expression, expression: expression } })
    end

    def host_unify_conversion(expression, target)
      source_name, source_array = host_cast_types(expression.type)
      target_name, target_array = host_cast_types(target)
      return expression if source_name == target_name
      cast = registered_cast(source_name, target_name)
      raise Error.new('42846', "could not convert type #{expression.type} to #{target}") unless cast
      host_cast_expression(cast, expression, target, target_array && source_array, nil)
    end

    def host_type_category(type)
      return ['A', false] if type.end_with?('[]')
      type_category(type)
    end

    # PostgreSQL's select_common_type over the implicit casts.
    def host_select_common_type(form, types)
      candidate = types.first
      types.drop(1).each do |type|
        next if type == candidate
        if host_type_category(type)[0] != host_type_category(candidate)[0]
          raise Error.new('42804', "#{form} types #{candidate} and #{type} cannot be matched")
        end
        if !host_type_category(candidate)[1] && implicitly_reaches?(candidate, type) && !implicitly_reaches?(type, candidate)
          candidate = type
        end
      end
      types.each do |type|
        next if type == candidate || implicitly_reaches?(type, candidate)
        raise Error.new('42846', "#{form} could not convert type #{type} to #{candidate}")
      end
      candidate
    end

    def implicitly_reaches?(source, target)
      return true if source == target
      source_array, target_array = source.end_with?('[]'), target.end_with?('[]')
      return false if source_array != target_array
      return implicitly_reaches?(source[0...-2], target[0...-2]) if source_array
      cast = registered_cast(source, target)
      return cast.context == :implicit if cast
      return false if host_type?(source) || host_type?(target)
      Types.promote(source, target) == target
    rescue Error
      false
    end

    def common_type(left, right)
      return super unless host_involved?(left.to_s) || host_involved?(right.to_s)
      return right if %w[unknown null].include?(left)
      return left if %w[unknown null].include?(right) || left == right
      host_select_common_type('UNION', [left, right])
    end

    # An implicit conversion of a value to a host type (a set-operation column, a recursive term).
    def cast_value(value, type, source_type: nil)
      if (value.is_a?(HostValue) || value.is_a?(ArrayValue)) && host_involved?(type.to_s)
        converted = host_convert_value(value, type)
        return converted unless converted.equal?(NOT_CONVERTED)
      end
      super
    end

    NOT_CONVERTED = Object.new.freeze

    def host_convert_value(value, type)
      target_name, = host_cast_types(type)
      if value.is_a?(ArrayValue)
        return NOT_CONVERTED unless type.end_with?('[]')
        return value unless value.any? { |element| element.is_a?(HostValue) && element.type_name != target_name }
        elements = value.map { |element| element.is_a?(HostValue) ? host_convert_scalar(element, target_name) : element }
        return ArrayValue.new(elements, element_type: target_name, dimensions: value.dimensions, lower_bounds: value.lower_bounds)
      end
      return NOT_CONVERTED if type.end_with?('[]')
      host_convert_scalar(value, target_name)
    end

    def host_convert_scalar(value, target_name)
      return value if value.type_name == target_name
      cast = registered_cast(value.type_name, target_name)
      raise Error.new('42846', "cannot cast type #{value.type_name} to #{target_name}") unless cast
      host_cast_call(cast.function, value)
    end

    # --- a bare string literal of a set-operation arm (host-types.md §5.3 step 1) --------------------

    def select_set(stmt)
      super(adopt_set_literals(stmt))
    end

    def materialize_recursive_cte(cte)
      body = cte[:query]
      if body.is_a?(Hash) && plain_select?(body[:right]) && body[:right][:columns].any? { |item| untyped_string_node?(item[:expr]) }
        anchor = static_arm_types(body[:left])
        if anchor
          cte = cte.merge(query: body.merge(right: adopt_arm_literals(body[:right], anchor)))
        end
      end
      super(cte)
    end

    def plain_select?(arm) = arm.is_a?(Hash) && arm[:kind] == :select && arm[:columns].is_a?(Array)

    def static_arm_types(arm)
      view_query_columns(arm, nil, @outer.flat_map(&:first)).map { |column| column[:type] }
    rescue Error, StandardError
      nil
    end

    def adopt_set_literals(stmt)
      left, right = stmt[:left], stmt[:right]
      left_literal = plain_select?(left) && left[:columns].any? { |item| untyped_string_node?(item[:expr]) }
      right_literal = plain_select?(right) && right[:columns].any? { |item| untyped_string_node?(item[:expr]) }
      return stmt unless left_literal || right_literal
      if right_literal && (types = static_arm_types(left))
        stmt = stmt.merge(right: adopt_arm_literals(right, types))
      end
      if left_literal && (types = static_arm_types(right))
        stmt = stmt.merge(left: adopt_arm_literals(left, types))
      end
      stmt
    end

    def adopt_arm_literals(arm, types)
      columns = arm[:columns].each_with_index.map do |item, index|
        type = types[index]
        next item unless untyped_string_node?(item[:expr]) && literal_adopting?(type)
        cast_value(item[:expr][:value], type, source_type: 'text')
        item.merge(expr: { kind: :cast, expr: item[:expr], type: type, type_mod: nil, adopted_literal: true })
      end
      arm.merge(columns: columns)
    end

    # --- persistence: a host column is erased to its class's stand-in (host-types.md §8) ----------

    def host_typmod_of(column)
      mod = column[:type_mod] || column[:typmod]
      mod.is_a?(Hash) ? mod[:host] : nil
    end

    def export_column(column, composite: false)
      type = column[:type]
      array = type.is_a?(String) && type.end_with?('[]')
      host = host_type(array ? type.delete_suffix('[]') : type)
      return super unless host
      stand_in = HostStandIn.for_type(host, host_typmod_of(column), array: array)
      result = super(column.merge(type: stand_in, type_mod: nil, typmod: nil), composite: composite)
      result[:type] = stand_in
      result[:host] = stand_in.host
      result
    end

    def attach_storage(storage = nil, **options)
      HostRegistry.with_current(host_registry) { super }
    end

    def import_storage(state)
      HostRegistry.with_current(host_registry) { super }
    end

    def import_column(column)
      type = column[:type]
      return super unless type.is_a?(HostStandIn)
      host = type.host
      result = super
      result[:type] = type.end_with?('[]') ? "#{host[:name]}[]" : host[:name]
      result[:type_mod] = host[:typmod] ? { precision: nil, scale: nil, host: host[:typmod] } : nil
      result[:host_storage] = type
      result
    end

    # An assignment converts by a registered implicit or assignment cast (host-types.md §5.2).
    def context_assignable?(expression, target)
      return true if host_assignable?(Types.normalize(expression.type).to_s, target.to_s)
      super
    end

    def assign(value, column, source = nil)
      if source && (target = column[:type]).is_a?(String) && host_assignable?(Types.normalize(source.type).to_s, target)
        value = host_convert_value(value, target) unless value.nil?
        source = Expression.new(kind: :source, type: target)
      end
      super(value, column, source)
    end

    def host_assignable?(source, target)
      return false if host_registry.casts.empty? || source == target
      source_array, target_array = source.end_with?('[]'), target.end_with?('[]')
      return false if source_array != target_array
      return host_assignable?(source[0...-2], target[0...-2]) if source_array
      cast = registered_cast(source, target.sub(/\(.*\)\z/, ''))
      !!cast && %i[implicit assignment].include?(cast.context)
    end

    private

    def literal_adapts?(expression, target)
      return true if expression.value.is_a?(String) && host_type?(target)
      super
    end
  end
end
JedNative::Engine.prepend(JedNative::HostEngine)

module JedNative
  # Statement typing (the metadata pass) of host constructs reads the compiled expression's type, and
  # a bare string literal beside an adopting type is read as that type (host-types.md §5.3).
  module HostBindings
    def resolve_expression(node, scope, wanted = nil)
      if node.is_a?(Hash) && host_binding_node?(node)
        begin
          return @engine.send(:compile, node, scope).type
        rescue Error => error
          raise unless %w[42P01 42703 42P02 08P01].include?(error.sqlstate)
        rescue StandardError
          nil
        end
      end
      super
    end

    def host_binding_node?(node)
      return true if node[:kind] == :cast && node[:adopted_literal]
      return false if @engine.host_registry.empty?
      return false if host_contains_param?(node)
      case node[:kind]
      when :cast
        name = Types.normalize(node[:type]).to_s.sub(/(\[\])+\z/, '')
        @engine.host_type?(name) || !@engine.host_registry.casts.empty?
      when :binary
        op = node[:op].to_s.downcase
        HostTypeRegistration::OVERLOADABLE_OPERATORS.include?(op) || HostEngine::COMPARISON_OPERATORS.include?(op)
      when :call then @engine.host_function_name?(node[:name])
      else false
      end
    end

    def host_contains_param?(node)
      case node
      when Hash
        return true if node[:kind] == :param
        return false if %i[subquery exists array_query].include?(node[:kind])
        node.each_value.any? { |value| host_contains_param?(value) }
      when Array then node.any? { |value| host_contains_param?(value) }
      else false
      end
    end

    def unify(nodes, scope, wanted = nil)
      if nodes.any? { |node| @engine.untyped_string_node?(node) }
        types = nodes.map { |node| @engine.untyped_string_node?(node) || @engine.null_node?(node) ? nil : expression(node, scope) }
        adopted = types.compact.find { |type| @engine.literal_adopting?(type) }
        if adopted
          nodes = nodes.map do |node|
            next node unless @engine.untyped_string_node?(node)
            { kind: :cast, expr: node, type: adopted, type_mod: nil, adopted_literal: true }
          end
        end
      end
      super(nodes, scope, wanted)
    end

    def statement(node, outer = [], targets = nil)
      if node.is_a?(Hash) && %i[set_operation setop].include?(node[:kind])
        node = host_adopt_set_literals(node, outer, targets)
      end
      super(node, outer, targets)
    end

    def host_adopt_set_literals(node, outer, targets)
      left, right = node[:left], node[:right]
      literal = ->(arm) { @engine.plain_select?(arm) && arm[:columns].any? { |item| @engine.untyped_string_node?(item[:expr]) } }
      if literal.call(right) && !literal.call(left)
        types = statement(left, outer, targets).map { |column| column[:type] }
        node = node.merge(right: @engine.adopt_arm_literals(right, types))
      elsif literal.call(left) && !literal.call(right)
        types = statement(right, outer, targets).map { |column| column[:type] }
        node = node.merge(left: @engine.adopt_arm_literals(left, types))
      end
      node
    end
  end
  ParameterBindings.prepend(HostBindings)
end
