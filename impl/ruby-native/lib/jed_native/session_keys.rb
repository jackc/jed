# frozen_string_literal: true

module JedNative
  # Associates a host value with a session (session.md §6.1). The key object is
  # its own identity: create one, and share it between the helper that binds the
  # value and the kernels that read it.
  class SessionKey
    Binding = Struct.new(:key, :value)

    # The optional block supplies the value at a session's first read. It must
    # return without entering jed again.
    def initialize(&initializer)
      @initializer = initializer
      freeze
    end

    attr_reader :initializer

    def bind(value) = Binding.new(self, value).freeze

    # Answers [value, present]; an absent key and a bound nil differ. A kernel's
    # context is the only way in: a type input has none.
    def get(context)
      raise Error.new('0A000', 'session bindings can be read only by a host function kernel') unless context.is_a?(HostCallContext)
      context.session_value(self)
    end
  end

  # One session's values. Cursors keep it after the session closes, so its lock
  # also covers their first reads.
  class SessionBindings
    def initialize(bindings = [])
      @lock = Mutex.new
      @values = {}.compare_by_identity
      bindings.each do |binding|
        unless binding.is_a?(SessionKey::Binding) && binding.key.is_a?(SessionKey)
          raise Error.new('22023', 'invalid session binding')
        end
        raise Error.new('22023', 'duplicate session binding') if @values.key?(binding.key)
        @values[binding.key] = binding.value
      end
    end

    def bound?(key) = @lock.synchronize { @values.key?(key) }

    def get(key)
      @lock.synchronize do
        return [@values[key], true] if @values.key?(key)
        return [nil, false] unless key.initializer
        [@values[key] = key.initializer.call, true]
      end
    end
  end

  module SessionBindingStore
    attr_reader :session_bindings

    def initialize(bindings: [], **options)
      @session_bindings = SessionBindings.new(bindings)
      super(**options)
    end
  end
  Engine.prepend(SessionBindingStore)
end
