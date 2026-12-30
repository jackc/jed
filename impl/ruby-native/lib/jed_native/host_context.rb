# frozen_string_literal: true

module JedNative
  # What a kernel may learn about a type (extensibility.md §4.2.8): its name, an array's element or a
  # range's subtype, an enum's labels, a row type's fields, and a host type's component.
  HostTypeInfo = Struct.new(:name, :element, :labels, :fields, :component_id, keyword_init: true)

  # One call of a host routine as its kernel sees it: the types of its arguments and result, whether
  # the VARIADIC keyword passed one array, the input collation, and the constant arguments that a
  # prepare hook reads.
  class HostCall
    attr_reader :types, :result, :infos, :result_info, :variadic, :collation, :constants

    def initialize(types, result, infos: nil, result_info: nil, variadic: false, collation: nil, constants: nil)
      @types, @result, @infos, @result_info = types, result, infos, result_info
      @variadic, @collation, @constants = variadic, collation, constants
      freeze
    end
  end

  # The first parameter of a kernel registered with `context: true` (extensibility.md §4.2.4). It
  # meters the kernel's work and reads the session inputs that the registration's volatility permits.
  # A refusal fails the call even when the kernel ignores it. The context is valid only in the call.
  class HostCallContext
    # A speculative call used its context: the engine drops the batch and calls the kernel by rows.
    Abandoned = Class.new(StandardError)

    attr_reader :failure

    def initialize(engine, name, volatility, call: nil, prepared: nil, mode: nil)
      @engine, @name, @volatility = engine, name, volatility
      @call, @prepared, @mode = call, prepared, mode
    end

    def charge(units = 1)
      refuse('22023', 'a charge must be nonnegative') unless units.is_a?(Integer) && !units.negative?
      metered { @engine.charge_checked(units) }
    end

    def reserve(bytes)
      refuse('22023', 'a reservation must be nonnegative') unless bytes.is_a?(Integer) && !bytes.negative?
      outside_prepare('reserve scalar bytes')
      metered { @engine.consume_scalar_bytes(bytes) }
    end

    # Seconds east of UTC at an instant, as jed reads the zone to render a timestamptz.
    def timezone_offset(instant)
      reads(:stable, 'the session time zone')
      charge
      micros = instant.respond_to?(:micros) ? instant.micros : instant
      guarded { @engine.timezone_at(micros).first }
    end

    # The collation the call's text arguments derive, or nil when no argument is collatable.
    def collation
      reads(:stable, 'the input collation')
      label = @call&.collation
      return label if label.nil? || label.is_a?(String)
      refuse('42P22', 'could not determine which collation to use for string comparison', hint: CollationRules::INDETERMINATE_HINT) if label.conflict || label.none
      label.name
    end

    # The instant now() returns, in microseconds since 1970.
    def transaction_time
      reads(:stable, 'the transaction clock')
      outside_prepare('read the transaction clock')
      metered { @engine.clock_value('transaction').micros }
    end

    def random(count)
      reads(:volatile, 'the random source')
      outside_prepare('read the random source')
      metered { @engine.host_random(count) }
    end

    # A SessionKey's value: [value, present].
    def session_value(key)
      outside_prepare('read session bindings')
      reads(:stable, 'session bindings')
      guarded do
        raise Abandoned if speculative? && !@engine.session_bindings.bound?(key) && key.initializer
        @engine.session_bindings.get(key)
      end
    end

    def argument_count = @call ? @call.types.length : 0
    def argument_type(index) = @call.types.fetch(index)
    def argument_info(index) = @call.infos.fetch(index)
    def result_type = @call&.result
    def result_info = @call&.result_info
    def variadic? = @call ? @call.variadic : false
    def prepared = @prepared

    # In a prepare hook, [value, true] for an argument that the call passes as a constant.
    def constant(index)
      @mode == :prepare ? @call.constants.fetch(index) || [nil, false] : [nil, false]
    end

    def self.reads_session?(volatility, level) = level == :volatile ? volatility == :volatile : volatility != :immutable

    private

    def speculative? = @mode == :speculative

    def reads(level, input)
      return if HostCallContext.reads_session?(@volatility, level)
      refuse('38004', "host function #{@name} reads #{input}, which only a #{level == :volatile ? 'VOLATILE' : 'STABLE or VOLATILE'} registration may read")
    end

    def outside_prepare(action)
      refuse('0A000', "host function #{@name}: a prepare hook cannot #{action}") if @mode == :prepare
    end

    # Work that a call ahead of replay would do at the wrong point.
    def metered(&block)
      raise Abandoned if speculative?
      guarded(&block)
    end

    def guarded
      yield
    rescue Error => error
      @failure ||= error
      raise
    end

    def refuse(code, message, **fields)
      guarded { raise Error.new(code, message, **fields) }
    end
  end

  # What a type's session-reading input sees (host-types.md §5.1): the time zone, the casing table and
  # the transaction clock. It records whether the text made the input read any of them. Only the input of
  # a value that a row gives is metered.
  class HostInputContext < HostCallContext
    def initialize(engine, name, metered:)
      super(engine, "#{name} input", :stable)
      @metered = metered
    end

    def read? = !!@read

    def charge(units = 1)
      super if @metered || !units.is_a?(Integer) || units.negative?
    end

    def timezone_offset(instant)
      note_read
      super
    end

    def collation
      note_read
      'C'
    end

    def transaction_time
      note_read
      super
    end

    def session_value(_key)
      refuse('38004', "host type #{@name} reads session bindings, which an input may not read")
    end

    private

    def note_read
      @read = true
      @engine.note_session_read
    end
  end
end
