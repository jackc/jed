# frozen_string_literal: true

module JedNative
  # The declared argument slots of a host routine (extensibility.md §4.2.6). A slot is a type name,
  # a family ("family:integer") or a polymorphic pseudo-type.
  module HostSlots
    FAMILY_PREFIX = 'family:'
    FAMILY_MEMBERS = { 'integer' => %w[i16 i32 i64].freeze, 'float' => %w[f32 f64].freeze }.freeze
    FAMILY_DEFAULTS = { 'integer' => 'i64', 'float' => 'f64' }.freeze
    # One type variable that binds exactly, and one that binds to a common type.
    EXACT_FAMILY = %w[anyelement anyarray anyrange anyenum].freeze
    COMMON_FAMILY = %w[anycompatible anycompatiblearray].freeze
    POLYMORPHIC = [*EXACT_FAMILY, *COMMON_FAMILY, 'any'].freeze
    SPREAD_ELEMENTS = { 'anyarray' => 'anyelement', 'anycompatiblearray' => 'anycompatible', 'any' => 'any' }.freeze

    module_function

    def polymorphic?(slot) = POLYMORPHIC.include?(slot)
    def family(slot) = slot.start_with?(FAMILY_PREFIX) ? slot.delete_prefix(FAMILY_PREFIX) : nil
    # A slot whose type each call decides.
    def generic?(slot) = polymorphic?(slot) || slot.start_with?(FAMILY_PREFIX)
    def concrete_scalar?(slot) = !generic?(slot) && !slot.end_with?('[]') && !Types::RANGES.key?(slot)

    # The one spelling of a declared slot. A family of one type is that type, and any number of []
    # pairs names one array type.
    def normalize(name)
      name = String(name)
      if (family = family(name))
        return name.dup.freeze if FAMILY_MEMBERS.key?(family)
        return family.freeze if TypeDirectory.preloaded?(family)
        raise Error.new('42704', "type family \"#{family}\" does not exist")
      end
      return name.dup.freeze if polymorphic?(name)
      base = name.sub(/(\[\])+\z/, '')
      base = Types.normalize(base)
      (base.length < name.length && name.end_with?('[]') ? "#{base}[]" : base).dup.freeze
    end

    # The slot of each argument a VARIADIC parameter spreads over.
    def spread_element(slot)
      SPREAD_ELEMENTS.fetch(slot) do
        raise Error.new('42P13', 'VARIADIC parameter must be an array') unless slot.end_with?('[]')
        slot.delete_suffix('[]')
      end
    end

    # A declared result, checked against the slots that decide it (PostgreSQL's 42P13).
    def normalize_result(name, slots)
      name = String(name)
      if name == 'promoted'
        families = slots.filter_map { |slot| family(slot) }.uniq
        undecided('a promoted result requires family slots of one family') unless families.length == 1
        return name.dup.freeze
      end
      if name == 'same_as_input' || name.start_with?('same_as_input:')
        number = name == 'same_as_input' ? '1' : name.delete_prefix('same_as_input:')
        undecided("\"#{name}\" names no argument") unless number.match?(/\A[1-9][0-9]*\z/) && number.to_i <= slots.length
        return number == '1' ? 'same_as_input' : name.dup.freeze
      end
      undecided('a family is not a result type') if family(name)
      return normalize(name) unless polymorphic?(name)
      sources = case name
                when 'any' then []
                when 'anyrange' then %w[anyrange]
                when 'anycompatible', 'anycompatiblearray' then COMMON_FAMILY
                else EXACT_FAMILY
                end
      undecided("a result of type #{name} requires an argument that binds it") if (slots & sources).empty?
      name.dup.freeze
    end

    def undecided(detail)
      raise Error.new('42P13', "cannot determine result data type: #{detail}")
    end

    # The parameter a same_as_input result reads, or nil for another rule.
    def input_position(result)
      return 0 if result == 'same_as_input'
      result.delete_prefix('same_as_input:').to_i - 1 if result.start_with?('same_as_input:')
    end
  end

  # The part of a signature that call notation reads (extensibility.md §4.2.7), shared by host
  # functions, window functions and set-returning functions.
  module HostRoutine
    def normalize_signature(args, result, names, defaults, variadic)
      @args = args.map { |slot| HostSlots.normalize(slot) }.freeze
      @result = HostSlots.normalize_result(result, @args)
      @names = names.map { |name| name && String(name).dup.freeze }.freeze
      @variadic = variadic ? true : false
      @defaults = defaults.dup.freeze
      check_notation
    end

    def takes_count?(count)
      count == args.length || count < args.length && count + defaults.length >= args.length || variadic && count >= args.length
    end

    def generic? = args.any? { |slot| HostSlots.generic?(slot) } || !fixed_result?
    def fixed_result? = !HostSlots.polymorphic?(result) && result != 'promoted' && !HostSlots.input_position(result)

    # The value of the parameter at `index` among those with a default.
    def default_expression(_engine, index, type)
      Expression.new(kind: :literal, type: type, value: defaults[index], extra: { kind: :literal })
    end

    # The routine as the extension-level component `component` registers it.
    def registered_in(component)
      dup.tap { |copy| copy.adopt_component(component) }
    end

    private

    def check_notation
      unless @names.empty?
        invalid_definition("#{@names.length} parameter names for #{@args.length} parameters") unless @names.length == @args.length
        given = @names.compact.reject(&:empty?)
        invalid_definition('a parameter name is used more than once') if given.uniq.length != given.length
      end
      if @variadic
        invalid_definition('a VARIADIC function needs a parameter') if @args.empty?
        HostSlots.spread_element(@args.last)
        if @args.last == 'any' && HostSlots.input_position(@result) == @args.length - 1
          invalid_definition('same_as_input cannot name a VARIADIC "any" parameter')
        end
      end
      invalid_definition("#{@defaults.length} defaults for #{@args.length} parameters") if @defaults.length > @args.length
      @args.last(@defaults.length).zip(@defaults) do |slot, value|
        if HostSlots.generic?(slot)
          raise Error.new('0A000', "function #{name}: a default for a parameter of type #{slot} is not supported (a call decides its type)")
        end
        if value.nil? || HostRoutine.value_fits?(value, slot)
          Array(value).flatten.each { |item| Types.check_integer(item, slot.delete_suffix('[]')) if item.is_a?(Integer) }
          next
        end
        raise Error.new('42804', "function #{name}: a default is not a value of type #{slot}")
      end
    end

    def invalid_definition(message)
      raise Error.new('42P13', "function #{name}: #{message}")
    end

    def self.value_fits?(value, type)
      return value.is_a?(Array) && value.all? { |item| item.nil? || value_fits?(item, type.delete_suffix('[]')) } if type.end_with?('[]')
      return value.is_a?(Integer) if Types::INTEGER_BITS.key?(type)
      return value.is_a?(Float) if %w[f32 f64].include?(type)
      return value.type_name == type if value.is_a?(HostValue)
      Types.infer(value) == type
    end
  end

  # A routine that a call reaches with all of its arguments, by position.
  module HostPlainRoutine
    include HostRoutine
    NONE = [].freeze

    def names = NONE
    def defaults = NONE
    def variadic = false
  end
end
