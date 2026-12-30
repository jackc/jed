# frozen_string_literal: true

module JedNative
  # An enum value (spec/design/enum.md §3): its label, carried as the string itself so every text
  # rendering sees the label, and its immutable sort key, which alone orders values of one type.
  # Values of two enum types are never compared (§6), so label equality within a type is key
  # equality and String#hash / #eql? serve DISTINCT and GROUP BY.
  class EnumValue < String
    attr_reader :key, :type_name

    def initialize(label, key, type_name)
      super(label)
      @key = key
      @type_name = type_name
      freeze
    end

    def label = String.new(self)
    def sql_type = @type_name
    def <=>(other) = other.is_a?(EnumValue) ? @key <=> other.key : nil
    def <(other) = (self <=> other) == -1
    def >(other) = (self <=> other) == 1
    def <=(other) = (self <=> other) <= 0
    def >=(other) = (self <=> other) >= 0
    def inspect = "EnumValue(#{@type_name}:#{label})"
  end

  # An enum type's label table, ordered by sort key. ADD VALUE builds a new table; values of the old
  # table keep their keys, so they still compare correctly against the new one.
  class EnumType
    MAX_LABEL = 63
    MAX_KEY = 255
    attr_reader :name, :labels, :values

    def initialize(name, labels)
      @name = name
      @labels = labels.map { |label, key| [label.dup.force_encoding('UTF-8').freeze, key.b.freeze].freeze }.freeze
      @values = @labels.map { |label, key| EnumValue.new(label, key, name) }.freeze
      @by_label = @values.to_h { |value| [value.label, value] }.freeze
      freeze
    end

    def self.create(name, labels)
      pairs = []
      labels.each do |label|
        check_label(label)
        raise Error.new('42710', "enum label \"#{label}\" already exists") if pairs.any? { |existing, _| existing == label }
        pairs << [label, EnumKeys.between(pairs.last&.last, nil)]
      end
      new(name, pairs)
    end

    def self.check_label(label)
      return if label.bytesize <= MAX_LABEL

      raise Error.new('42602', "invalid enum label \"#{label}\"", detail: 'Labels must be 63 bytes or less.')
    end

    def value(label) = @by_label[label]
    def include?(label) = @by_label.key?(label)

    def parse(text)
      @by_label[text] || raise(Error.new('22P02', "invalid input value for enum #{@name}: \"#{text}\""))
    end

    def add(label, before: nil, after: nil)
      at = if before
             @labels.index { |existing, _| existing == before }
           elsif after
             (index = @labels.index { |existing, _| existing == after }) && index + 1
           else
             @labels.length
           end
      neighbor = before || after
      raise Error.new('22023', "\"#{neighbor}\" is not an existing enum label") if at.nil?

      lo = at.zero? ? nil : @labels[at - 1][1]
      hi = @labels[at]&.last
      key = EnumKeys.between(lo, hi)
      raise Error.new('54000', "enum \"#{@name}\" has no room for a new label here") if key.bytesize > MAX_KEY

      EnumType.new(@name, @labels.dup.insert(at, [label, key]))
    end

    def rename(name) = EnumType.new(name, @labels)
    def storage = { name: @name, labels: @labels }
  end

  module EnumTypes
    ENUM_FUNCTIONS = %w[enum_first enum_last enum_range].freeze

    def initialize(**options)
      @enums, @domains = {}, {}
      super
    end

    def snapshot = super + [{ native_enum_snapshot: true, enums: @enums }]

    def restore(state)
      if state.last.is_a?(Hash) && state.last[:native_enum_snapshot]
        @enums = state.last[:enums]
        super(state[0...-1])
      else
        super
      end
    end

    def enum_type(name) = name.is_a?(String) ? @enums[name] : nil

    # The registry the storage value conversions resolve user types through: composites by
    # fields, enums by label table.
    def storage_type_registry
      return @types if @enums.empty?
      unless @native_registry_types.equal?(@types) && @native_registry_enums.equal?(@enums)
        @native_registry_types, @native_registry_enums = @types, @enums
        @native_registry = @types.merge(@enums)
      end
      @native_registry
    end

    # The catalog's user types as the codec's type list (composites, enums, domains).
    def codec_type_list
      domains = @domains || {}
      unless @native_codec_types.equal?(@types) && @native_codec_enums.equal?(@enums) && @native_codec_domains.equal?(domains)
        @native_codec_types, @native_codec_enums, @native_codec_domains = @types, @enums, domains
        @native_codec_list = @types.map { |name, fields| { name: name, fields: fields } } +
                             @enums.values.map(&:storage) + domain_storage_list
      end
      @native_codec_list
    end

    def domain_storage_list = []

    def new_codec
      codec = super
      codec.set_types(codec_type_list)
      codec
    end

    # The engine's codec, kept for as long as the user types stay, with the leaf shapes it learned.
    def statistics_codec
      types = codec_type_list
      return @native_codec if @native_codec && @native_codec_list_used.equal?(types)
      @native_codec_list_used = types
      @native_codec = new_codec
    end

    def export_storage
      state = super
      state.merge(types: state[:types] + @enums.values.map(&:storage) + domain_storage_list)
    end

    def import_storage(state)
      types = state[:types] || []
      @enums = types.select { |type| type[:labels] }.to_h { |type| [type[:name], EnumType.new(type[:name], type[:labels])] }
      import_domains(types.select { |type| type[:domain] })
      super(state.merge(types: types.select { |type| type[:fields] }))
    end

    def import_domains(_domains) = nil

    def user_type_name?(name)
      @types.key?(name) || @enums.key?(name) || (respond_to?(:domain_type, true) && !domain_type(name).nil?)
    end

    def dispatch(statement)
      case statement[:kind]
      when :create_enum then return create_enum(statement)
      when :alter_type then return alter_enum(statement)
      when :drop_type, :drop_domain then return drop_user_types(statement)
      when :create_type
        raise Error.new('42710', "type \"#{statement[:name]}\" already exists") if user_type_name?(statement[:name])
      end
      super
    end

    # DROP TYPE / DROP DOMAIN (composite.md §7, enum.md §1.2, domain.md §6): every name first, then
    # the dependents outside the dropped set — a column, a composite field, a domain base, a stored
    # expression naming the type in a cast, a view. RESTRICT is 2BP01; CASCADE drops dependent views
    # and is 0A000 while anything else depends.
    def drop_user_types(statement)
      names = statement[:names] || [statement[:name]]
      domain_drop = statement[:kind] == :drop_domain
      existing = []
      names.each do |name|
        unless user_type_name?(name)
          next if statement[:if_exists]

          raise Error.new('42704', "type \"#{name}\" does not exist")
        end
        raise Error.new('42809', "\"#{name}\" is not a domain") if domain_drop && !(@domains || {}).key?(name)

        existing << name unless existing.include?(name)
      end
      return Result.new if existing.empty?

      if (dependent = user_type_dependent(existing))
        raise Error.new(statement[:cascade] ? '0A000' : '2BP01',
                        statement[:cascade] ? "cannot drop type #{dependent[1]} because #{dependent[0]} uses it" :
                                              "cannot drop type #{dependent[1]} because other objects depend on it")
      end
      drop_catalog_view_dependencies(:type_dependencies, existing, statement[:cascade])
      @types = @types.reject { |name, _| existing.include?(name) }
      @enums = @enums.reject { |name, _| existing.include?(name) }
      @domains = (@domains || {}).reject { |name, _| existing.include?(name) }
      catalog_changed
      Result.new
    end

    # The first object outside `names` that uses one of them, as [description, type name], or nil.
    def user_type_dependent(names)
      base = ->(type) { type.is_a?(String) ? Types.normalize(type).delete_suffix('[]') : nil }
      named = ->(type) { names.include?(base.(type)) }
      @tables.each_value do |table|
        table[:columns].each do |column|
          hit = [column[:type], column[:domain]].find { |type| named.(type) }
          return ["column #{column[:name]} of table #{table[:name]}", base.(hit)] if hit
        end
        stored = [table[:columns].map { |column| [column[:default], column[:generated], column[:checks]] },
                  table[:constraints], (table[:indexes] || []).map { |index| [index[:elements], index[:where]] }]
        if (hit = cast_type_named(stored, names))
          return ["an expression of table #{table[:name]}", hit]
        end
      end
      @types.each do |name, fields|
        next if names.include?(name)

        fields.each do |field|
          hit = [field[:type], field[:domain]].find { |type| named.(type) }
          return ["composite type #{name}", base.(hit)] if hit
        end
      end
      (@domains || {}).each do |name, domain|
        next if names.include?(name)

        return ["domain #{name}", base.(domain[:base])] if named.(domain[:base])
        if (hit = cast_type_named([domain[:default], domain[:checks].map { |check| check[:expr] }], names))
          return ["domain #{name}", hit]
        end
      end
      nil
    end

    # The first user type of `names` a cast or typed literal in the AST names, or nil.
    def cast_type_named(node, names)
      case node
      when Hash
        if node[:kind] == :cast && node[:type].is_a?(String)
          type = Types.normalize(node[:type]).delete_suffix('[]')
          return type if names.include?(type)
        end
        node.each_value do |child|
          next unless child.is_a?(Hash) || child.is_a?(Array)

          found = cast_type_named(child, names)
          return found if found
        end
      when Array
        node.each do |child|
          found = cast_type_named(child, names)
          return found if found
        end
      end
      nil
    end

    def create_enum(statement)
      name = statement[:name]
      raise Error.new('42939', 'reserved type name') if name.start_with?('jed_')
      raise Error.new('42710', "type \"#{name}\" already exists") if user_type_name?(name)

      @enums = @enums.merge(name => EnumType.create(name, statement[:labels]))
      catalog_changed
      Result.new
    end

    def alter_enum(statement)
      name = statement[:name]
      enum = @enums[name]
      unless enum
        raise Error.new('42809', "\"#{name}\" is not an enum") if user_type_name?(name)

        raise Error.new('42704', "type \"#{name}\" does not exist")
      end
      label = statement[:label]
      EnumType.check_label(label)
      if enum.include?(label)
        return Result.new if statement[:if_not_exists]

        raise Error.new('42710', "enum label \"#{label}\" already exists")
      end
      @enums = @enums.merge(name => enum.add(label, before: statement[:before], after: statement[:after]))
      catalog_changed
      Result.new
    end

    def validate_type(type, modifier = nil)
      base = type.delete_suffix('[]')
      if @enums.key?(base)
        raise Error.new('0A000', "type modifier is not allowed for type \"#{base}\"") if modifier && !type.end_with?('[]')
        return
      end
      super
    end

    def cast_value(value, type, source_type: nil)
      return nil if value.nil?
      if type.is_a?(String)
        if (enum = @enums[type])
          return enum_cast(value, enum)
        end
        if type.end_with?('[]') && (enum = @enums[type[0...-2]])
          elements = value.is_a?(String) ? Types.parse_array(value, 'text') : value
          raise Error.new('42846', "cannot cast to #{type}") unless elements.is_a?(Array)
          return ArrayValue.new(elements.map { |element| element.nil? ? nil : enum_cast(element, enum) }, element_type: enum.name,
                                dimensions: elements.respond_to?(:dimensions) ? elements.dimensions : nil,
                                lower_bounds: elements.respond_to?(:lower_bounds) ? elements.lower_bounds : nil)
        end
        if value.is_a?(EnumValue) && !%w[text unknown].include?(Types.base(type))
          raise Error.new('42846', "cannot cast type #{value.type_name} to #{type}")
        end
      end
      super
    end

    def enum_cast(value, enum)
      if value.is_a?(EnumValue)
        return value if value.type_name == enum.name

        raise Error.new('42846', "cannot cast type #{value.type_name} to #{enum.name}")
      end
      raise Error.new('42846', "cannot cast type #{Types.infer(value)} to #{enum.name}") unless value.is_a?(String) && !value.is_a?(Bytea) && !value.is_a?(UUID)

      enum.parse(value)
    end

    def site_literal_target?(type) = @enums.key?(type) || super

    def common_type(a, b)
      a_enum = @enums.key?(a.to_s.delete_suffix('[]'))
      b_enum = @enums.key?(b.to_s.delete_suffix('[]'))
      if a_enum || b_enum
        return b if a == 'unknown' || a == 'null'
        return a if b == 'unknown' || b == 'null' || a == b
        raise Error.new('42804', "types #{a} and #{b} cannot be matched")
      end
      super
    end

    def validate_comparison(left, right)
      types = [left.type, right.type]
      if types.any? { |type| @enums.key?(type) } && left.type != right.type && !types.include?('unknown') && !types.include?('null')
        raise Error.new('42883', "operator does not exist: #{left.type} = #{right.type}")
      end
      super
    end

    def compile(node, columns)
      if node[:kind] == :call && ENUM_FUNCTIONS.include?(node[:name].to_s.downcase) && !node[:over]
        return compile_enum_function(node, columns)
      end
      if node[:kind] == :cast && node[:expr].is_a?(Hash) && node[:expr][:kind] == :literal && node[:expr][:value].nil?
        target = Types.normalize(node[:type]).delete_suffix('[]')
        unless Types::BUILTIN_NAMES.include?(Types.base(target)) || user_type_name?(target)
          raise Error.new('42704', "type \"#{target}\" does not exist")
        end
      end
      expression = super
      if expression.is_a?(Expression)
        if expression.kind == :cast
          enum_check_cast(expression)
          # A precision is applied by a cast of its own.
          inner = expression.args.first
          enum_check_cast(inner) if inner.kind == :cast && expression.extra&.dig(:type_mod)
        end
        enum_adapt(expression)
      end
      expression
    end

    # Casts with an enum on either side (enum.md §2): text / varchar ↔ enum, an enum to itself, and
    # the element-wise text[] ↔ enum[]; every other one is 42846.
    def enum_check_cast(expression)
      target = expression.type
      source = expression.args.first.type
      return if target == source || %w[unknown null].include?(source)

      element = ->(type) { type.end_with?('[]') ? type[0...-2] : nil }
      target_enum = @enums.key?(target) || @enums.key?(element.(target).to_s)
      source_enum = @enums.key?(source) || @enums.key?(element.(source).to_s)
      return unless target_enum || source_enum

      return if %w[text bpchar].include?(target) || (source == 'text' && target_enum)
      if element.(target) || element.(source)
        return if element.(target) && element.(source) &&
                  [[element.(source), element.(target)]].all? { |s, t| (@enums.key?(t) && s == 'text') || (@enums.key?(s) && t == 'text') }
      end
      if [source, target].any? { |type| type.delete_suffix('[]') == 'bpchar' }
        raise Error.new('0A000', "casting #{source} to #{target} is not supported yet")
      end
      raise Error.new('42846', "cannot cast type #{source} to #{target}")
    end

    def literal_adapts?(expression, target)
      return true if expression.value.is_a?(String) && (@enums.key?(target) || @enums.key?(target.delete_suffix('[]')))

      super
    end

    def compile_enum_function(node, columns)
      name = node[:name].to_s.downcase
      args = (node[:args] || []).map { |arg| compile(arg, columns) }
      arity = name == 'enum_range' ? [1, 2] : [1]
      raise Error.new('42883', "function #{name} does not exist") unless arity.include?(args.length)
      enums = args.map(&:type).uniq.reject { |type| args.length == 2 && %w[unknown null].include?(type) && args.any? { |arg| @enums.key?(arg.type) } }
      unless enums.length == 1 && @enums.key?(enums[0])
        raise Error.new('42883', "function #{name}(#{args.map(&:type).join(', ')}) does not exist")
      end
      type = enums[0]
      args.each { |arg| arg.type = type if %w[unknown null].include?(arg.type) }
      Expression.new(kind: :enum_function, type: name == 'enum_range' ? "#{type}[]" : type, value: name, args: args,
                     extra: { enum: type })
    end

    def evaluate_enum_function(expression, row, group = nil)
      charge_checked
      enum = @enums[expression.extra[:enum]] or raise Error.new('42704', "type \"#{expression.extra[:enum]}\" does not exist")
      values = enum.values
      case expression.value
      when 'enum_first', 'enum_last'
        # The argument's value does not matter, but reading it can fail.
        evaluate(expression.args.first, row, group)
        raise Error.new('55000', "enum #{enum.name} contains no values") if values.empty?

        return expression.value == 'enum_first' ? values.first : values.last
      else
        args = expression.args.map { |arg| evaluate(arg, row, group) }
        lower, upper = args.length == 2 ? args : [nil, nil]
        selected = values.select { |value| (lower.nil? || value >= lower) && (upper.nil? || value <= upper) }
        return ArrayValue.new(selected, element_type: enum.name)
      end
    end

    private

    # Untyped string literals beside an enum read as the enum (enum.md §6 *Literal adaptation*):
    # the members of a unified list, and the elements of an ARRAY constructor.
    def enum_adapt(expression)
      type = expression.type
      return unless type.is_a?(String)

      case expression.kind
      when :call
        return unless %w[coalesce greatest least nullif].include?(expression.value)

        target = expression.value == 'nullif' ? expression.args.first&.type : type
        enum_adapt_literals(expression.args, target)
      when :case
        operand, branches, fallback = expression.args
        enum_adapt_literals(branches.map(&:last) + [fallback], type)
        enum_adapt_literals(branches.map(&:first), operand.type) if operand
      when :array
        enum_adapt_literals(expression.args, type.delete_suffix('[]')) if type.end_with?('[]')
      end
    end

    # An enum array concatenates with itself and with values of its enum.
    def enum_check_concatenation(left, right)
      element = [left, right].map { |arg| arg.type.delete_suffix('[]') }.find { |type| @enums.key?(type) }
      return unless element
      return if [left, right].all? { |arg| [element, "#{element}[]", 'unknown', 'null'].include?(arg.type) || site_bare_literal?(arg) }

      raise Error.new('42883', "operator does not exist: #{left.type} || #{right.type}")
    end

    def enum_adapt_literals(args, type)
      return unless @enums.key?(type)

      args.each do |arg|
        next unless arg.is_a?(Expression)

        if arg.kind == :literal && arg.value.is_a?(String) && !arg.value.is_a?(EnumValue) && arg.extra.is_a?(Hash) && arg.extra[:untyped]
          arg.value = cast_value(arg.value, type)
          arg.type = type
        elsif arg.kind == :literal && arg.value.nil?
          arg.type = type
        elsif arg.kind == :param && !arg.extra&.dig(:explicit_cast)
          cast_value(@params[arg.value], type) if @params && arg.value < @params.length
          arg.extra = (arg.extra || {}).merge(context_type: true)
          arg.type = type
        elsif arg.type != type && !%w[unknown null].include?(arg.type)
          raise Error.new('42804', "types #{type} and #{arg.type} cannot be matched")
        end
      end
    end
  end

  # The query API types enum_first/enum_last/enum_range before compile (enum.md
  # §4): the one enum among the arguments is the anyenum binding, an unknown
  # argument (NULL or an untyped parameter) takes it, and enum_range returns its
  # array. Compile keeps the arity and 42883 checks.
  module EnumBindings
    def function(node, scope, wanted)
      name = node[:name].to_s.downcase
      return super unless EnumTypes::ENUM_FUNCTIONS.include?(name)
      args = node[:args] || []
      types = args.map { |arg| expression(arg, scope) }
      enums = types.select { |type| known?(type) }.uniq
      return super unless enums.length == 1 && @engine.enum_type(enums[0])
      args.each_with_index { |arg, index| expression(arg, scope, enums[0]) if arg[:kind] == :param && !known?(types[index]) }
      name == 'enum_range' ? "#{enums[0]}[]" : enums[0]
    end
  end
end
