# frozen_string_literal: true

require_relative "type_directory"
require_relative "host_routines"

module JedNative
  # Host types (spec/design/host-types.md): a host registers a scalar type of a layout class on the
  # immutable Environment. Its values compare by the class (or by a custom key, §2.3); jed stores
  # them by the class's byte rules and knows only the type's identity.
  class HostType
    CLASS_CODES = { 'varbytes' => TypeDirectory::CLASS_VARBYTES, 'bool' => TypeDirectory::CLASS_BOOL,
                    'int16' => TypeDirectory::CLASS_INT16, 'int32' => TypeDirectory::CLASS_INT32,
                    'int64' => TypeDirectory::CLASS_INT64, 'float32' => TypeDirectory::CLASS_FLOAT32,
                    'float64' => TypeDirectory::CLASS_FLOAT64, 'decimal' => TypeDirectory::CLASS_DECIMAL,
                    'interval' => TypeDirectory::CLASS_INTERVAL, 'jsonb' => TypeDirectory::CLASS_JSONB }.freeze
    INT_RANGES = { TypeDirectory::CLASS_INT16 => [-32_768, 32_767], TypeDirectory::CLASS_INT32 => [-(1 << 31), (1 << 31) - 1],
                   TypeDirectory::CLASS_INT64 => [-(1 << 63), (1 << 63) - 1] }.freeze
    INT_NAMES = { TypeDirectory::CLASS_INT16 => 'i16', TypeDirectory::CLASS_INT32 => 'i32', TypeDirectory::CLASS_INT64 => 'i64' }.freeze

    attr_reader :name, :component_id, :version, :cls, :width, :input, :session_input, :output, :category, :preferred,
                :key, :typmod_in, :typmod_out, :typmod_apply, :class_rule, :gist

    # Layouts are the named classes above or bytes(n).
    # typmod: { in:, out:, apply:, class_of: } (class_of optional, returning a layout string).
    def initialize(name, component_id, output:, input: nil, session_input: nil, version: 0, layout: 'varbytes', category: 'U',
                   preferred: false, key: nil, comparable: true, typmod: nil, gist: nil, stored_range: nil,
                   codec: nil, session_read: nil)
      @name = String(name).dup.freeze
      @component_id = String(component_id).dup.freeze
      @version = version
      @cls, @width = HostType.parse_layout(layout)
      @input, @output = input, output
      raise Error.new('22023', 'a session-reading input takes the place of the input') if session_input && (input || typmod&.dig(:input) || @cls == TypeDirectory::CLASS_BOOL)
      @session_input = session_input
      @codec, @session_read = codec, session_input ? method(:reads_session?) : session_read
      @category, @preferred = category, !!preferred
      @key = key
      @comparable = comparable
      if typmod
        @typmod_in, @typmod_out, @typmod_apply = typmod[:in], typmod[:out], typmod[:apply]
        @class_rule = typmod[:class_of]
        @typmod_input, @text_modifiers = typmod[:input], typmod[:text]
        if (form != :bytes && @text_modifiers) || (!%i[bytes int].include?(form) && (@typmod_input && codec != 'interval_io' || @class_rule))
          raise Error.new('22023', 'invalid modifier for layout')
        end
      end
      if stored_range && (!INT_RANGES.key?(@cls) || !stored_range.is_a?(Range) ||
                          ![stored_range.begin, stored_range.end].all? { |n| n.is_a?(Integer) && n.between?(*INT_RANGES[@cls]) } ||
                          stored_range.begin > stored_range.end || stored_range.exclude_end?)
        raise Error.new('22023', 'invalid integer stored range')
      end
      @stored_range = stored_range&.dup&.freeze
      @gist = gist
      freeze
    end

    def self.parse_layout(layout)
      text = layout.to_s
      return [CLASS_CODES[text], nil] if CLASS_CODES.key?(text)
      if (m = /\Abytes\((\d+)\)\z/.match(text))
        n = m[1].to_i
        raise Error.new('22023', "host type bytes width #{n} is outside 1 … 255") unless n.between?(1, 255)
        return [TypeDirectory::CLASS_BYTES, n]
      end
      raise Error.new('22023', "unknown host type class #{text}")
    end

    def self.layout_name(cls, width)
      return "bytes(#{width})" if cls == TypeDirectory::CLASS_BYTES
      CLASS_CODES.key(cls) || "class #{cls}"
    end

    def with_gist(opclass)
      HostType.new(@name, @component_id, input: @input, output: @output, version: @version,
                   layout: HostType.layout_name(@cls, @width), category: @category, preferred: @preferred,
                   key: @key, comparable: @comparable, gist: opclass, stored_range: @stored_range,
                   typmod: @typmod_in && { in: @typmod_in, out: @typmod_out, apply: @typmod_apply, class_of: @class_rule })
    end

    def comparable? = @comparable != false
    def custom_key? = !@key.nil?
    def typmod? = !@typmod_in.nil?
    def form = HostType.form_of(@cls)
    def self.form_of(cls)
      return :int if INT_RANGES.key?(cls)
      case cls
      when TypeDirectory::CLASS_BOOL then :bool
      when TypeDirectory::CLASS_FLOAT32, TypeDirectory::CLASS_FLOAT64 then :float
      when TypeDirectory::CLASS_DECIMAL then :decimal
      when TypeDirectory::CLASS_INTERVAL then :interval
      when TypeDirectory::CLASS_JSONB then :jsonb
      else :bytes
      end
    end
    def fixed_key_width?(cls = @cls) = ![TypeDirectory::CLASS_VARBYTES, TypeDirectory::CLASS_DECIMAL, TypeDirectory::CLASS_JSONB].include?(cls)

    # kind flags of the directory entry: custom key 0x07, not comparable 0x18.
    def kind_flags
      return TypeDirectory::HOST_KIND_CUSTOM_KEY if custom_key?
      return TypeDirectory::HOST_KIND_NOT_COMPARABLE unless comparable?
      0
    end

    def identity
      { name: @name, component: @component_id, version: @version, cls: @cls, width: @width,
        flags: kind_flags | (@gist ? TypeDirectory::HOST_FLAG_GIST : 0) | (@codec == 'decimal_io' ? 0x80 : 0) }
    end

    # The class of a use with typmod (−1: none): rule(typmod) for a class-rule type.
    def use_class(typmod)
      return [@cls, @width] unless @class_rule && typmod && typmod >= 0
      layout = @class_rule.call(typmod)
      begin
        cls, width = HostType.parse_layout(layout)
      rescue Error
        raise Error.new('22023', "class rule for type #{@name} returned class #{layout}")
      end
      if HostType.form_of(cls) != form || cls == TypeDirectory::CLASS_BOOL
        raise Error.new('22023', "class rule for type #{@name} returned class #{layout}")
      end
      [cls, width]
    end

    # Checks a lane value against a class (the registered one by default): §2.1's errors.
    def check_lane(lane, cls = @cls, width = @width, typmod_name: nil)
      case HostType.form_of(cls)
      when :int
        raise Error.new('22000', "a value of host type #{@name} must be built from an integer") unless lane.is_a?(Integer)
        lo, hi = INT_RANGES[cls]
        raise Error.new('22003', "value out of range for type #{typmod_name || @name}") unless lane.between?(lo, hi) && (!@stored_range || @stored_range.cover?(lane))
      when :float, :decimal, :interval, :jsonb
        expected = { float: Float, decimal: Decimal, interval: IntervalValue, jsonb: JsonValue }.fetch(form)
        raise Error.new('22000', "invalid #{form} lane for #{@name}") unless lane.is_a?(expected)
      when :bool
        raise Error.new('22000', "a value of host type #{@name} must be built from a boolean") unless lane == true || lane == false
      else
        raise Error.new('22000', "a value of host type #{@name} must be built from bytes") unless lane.is_a?(String)
        if cls == TypeDirectory::CLASS_BYTES && lane.bytesize != width
          raise Error.new('22000', "a value of host type #{@name} must be #{width} bytes, not #{lane.bytesize}")
        end
      end
      lane
    end

    # text → value (the type's input). A host error that is a jed error stands; any other is 22P02.
    def parse(text, typmod = nil)
      text = text.to_s
      lane = begin
        if @session_input then session_lane(text)
        elsif typmod && @typmod_input then @typmod_input.call(text, typmod)
        else @input.call(text)
        end
      rescue Error
        raise
      rescue StandardError
        raise Error.new('22P02', "invalid input syntax for type #{@name}: \"#{text}\"")
      end
      lane = lane.b if lane.is_a?(String)
      check_lane(lane)
      value(lane)
    end

    def session_lane(text)
      engine = HostRegistry.engine
      context = HostInputContext.new(engine, @name, metered: engine.reading_row_input?)
      lane = @session_input.call(context, text)
      # A read's error stands although the input dropped it.
      raise context.failure if context.failure
      lane
    end
    private :session_lane

    # Whether reading a text consults the session.
    def reads_session?(text)
      context = HostInputContext.new(HostRegistry.engine, @name, metered: false)
      begin
        @session_input.call(context, text.to_s)
      rescue StandardError
        nil
      end
      context.read?
    end

    def stored_value(lane)
      if @stored_range && !@stored_range.cover?(lane)
        raise Error.new('XX001', "stored #{@name} value out of range")
      end
      value(lane)
    end

    def value(lane)
      lane = lane.b.freeze if lane.is_a?(String) && !(lane.frozen? && lane.encoding == Encoding::BINARY)
      HostValue.new(@name, lane, type: self, form: form)
    end

    def render(lane) = @output.call(lane.is_a?(String) ? lane.dup : lane).to_s

    def key_of(lane)
      return lane unless @key
      @key.call(lane.dup).b
    end

    def typmod_text(typmod) = typmod.nil? || typmod.negative? ? '' : @typmod_out.call(typmod).to_s
  end

  # A host value: its type and its lane value (a binary body for the bytes classes, an Integer for
  # the integer classes, true/false for bool). Built by name (HostValue.new / .int / .bool); the engine
  # binds a value a kernel built by name to the registered type.
  class HostValue
    include Comparable
    attr_reader :type_name, :lane, :form, :host_type, :sort_key, :key_type

    def initialize(type_name, body, type: nil, form: :bytes)
      @type_name = String(type_name).dup.freeze
      @form = form
      @lane = form == :bytes && body.is_a?(String) ? (body.frozen? && body.encoding == Encoding::BINARY ? body : body.b.freeze) : body
      @host_type = type
      @key_type = type || (form == :bytes && body.is_a?(String) ? HostRegistry.current.type(@type_name) : nil)
      @sort_key = if @key_type&.custom_key? && @lane.is_a?(String) then @key_type.key_of(@lane).freeze
                  elsif @lane == true then 1
                  elsif @lane == false then 0
                  else @lane
                  end
      freeze
    end

    def self.int(type_name, value) = new(type_name, value, form: :int)
    def self.bool(type_name, value) = new(type_name, value, form: :bool)

    def body = @form == :bytes ? @lane : nil
    def int = @form == :int ? @lane : nil
    def bool = @form == :bool ? @lane : nil
    def sql_type = @type_name
    def host_value? = true

    def <=>(other)
      return nil unless other.is_a?(HostValue)
      if other.type_name != @type_name
        # Two host types reconciled by an implicit cast (§5.2) where no expression carried it.
        converted = HostValue.reconcile(self, other)
        return converted ? converted[0] <=> converted[1] : nil
      end
      if @key_type && !@key_type.comparable?
        raise Error.new('42883', "could not identify an ordering operator for type #{@type_name}")
      end
      a, b = @sort_key, other.sort_key
      return Types.compare(a, b) if a.class == b.class
      nil
    end

    def ==(other) = other.is_a?(HostValue) && other.type_name == @type_name && Types.compare(other.sort_key, @sort_key).zero?

    def self.reconcile(left, right)
      registry = HostRegistry.current
      forward = registry.cast(left.type_name, right.type_name)
      backward = registry.cast(right.type_name, left.type_name)
      forward = nil unless forward&.context == :implicit
      backward = nil unless backward&.context == :implicit
      if forward && !backward
        [registry.convert(forward, left), right]
      elsif backward && !forward
        [left, registry.convert(backward, right)]
      end
    end
    def eql?(other) = self == other

    # A not-comparable type has no equality to hash by (DISTINCT, GROUP BY, UNION, PARTITION BY).
    def hash
      if @key_type && !@key_type.comparable?
        raise Error.new('42883', "could not identify an equality operator for type #{@type_name}")
      end
      [@type_name, @sort_key.is_a?(Float) && @sort_key.nan? ? :nan : @sort_key].hash
    end
    def to_s = @host_type ? @host_type.render(@lane) : (@lane.is_a?(String) ? @lane.unpack1('H*') : @lane.to_s)
    def inspect = "#<HostValue #{@type_name} #{@lane.inspect}>"
    def bytesize = @lane.is_a?(String) ? @lane.bytesize : (@form == :bool ? 1 : 8)
  end

  # Host terms are raw bytes. The codec owns framing and truncation (§7.4).
  class HostGinOpclass
    attr_reader :name, :operators, :extract_value, :extract_query, :component_id, :version

    def initialize(name:, operators:, extract_value:, extract_query:, component_id: nil, version: nil)
      @name = name.to_s.dup.freeze
      @operators = operators.map { |symbol, right| [symbol.to_s.freeze, Types.normalize(right).freeze].freeze }.freeze
      @extract_value, @extract_query = extract_value, extract_query
      @component_id, @version = component_id&.dup&.freeze, version
      freeze
    end

    def binding(type)
      { type: type.name, name: @name, component: @component_id || type.component_id, version: @version || type.version }
    end
  end

  # A GiST operator class of a host type (§7).
  class HostGistOpclass
    attr_reader :name, :operators, :leaf_key, :union, :consistent, :canonical_union, :ordering, :predicates
    def initialize(name:, operators:, union:, consistent:, leaf_key: nil, canonical_union: false, predicates: {}, ordering: {})
      @canonical_union, @predicates, @ordering = canonical_union, predicates.freeze, ordering.freeze
      @name = name.to_s.dup.freeze
      @operators = operators.map { |symbol, right| [symbol.to_s.freeze, Types.normalize(right).freeze].freeze }.freeze
      @leaf_key, @union, @consistent = leaf_key, union, consistent
      freeze
    end
    def leaf(body) = @leaf_key ? @leaf_key.call(body.dup).b : body.b
  end

  # A lane kernel's (or lane step's) failure at row index (extensibility.md §4.2.1).
  class HostLaneError < StandardError
    attr_reader :index, :error
    def initialize(index, error)
      @index, @error = index, error
      super(error.respond_to?(:message) ? error.message : error.to_s)
    end
  end

  # A host aggregate (extensibility.md §4.2.3): a strict transition step (row or lane), an optional
  # initial state and final.
  class HostAggregate
    MOVING_PARTS = %i[state step inverse initial final].freeze

    attr_reader :name, :args, :state, :result, :step, :lane_step, :initial, :final, :strict, :volatility, :context, :moving,
                :direct, :hypothetical, :keeps_inputs, :cost, :component_id, :semantic_version

    # A step takes the state and one row's arguments; `context: true` puts a HostCallContext before
    # them. `direct` makes an ordered-set aggregate, whose first arguments the final function takes.
    # `moving` is a hash of MOVING_PARTS.
    def initialize(name:, args:, state:, result:, step: nil, lane_step: nil, initial: nil, final: nil, strict: true, volatility: :immutable,
                   context: false, moving: nil, direct: nil, hypothetical: false, keeps_inputs: false, order_dependent: false, cost: 1,
                   component_id: nil, semantic_version: 0)
      @name = String(name).dup.freeze
      @args = args.map { |slot| HostSlots.normalize(slot) }.freeze
      @state, @result = HostSlots.normalize(state), HostSlots.normalize(result)
      @step, @lane_step, @initial, @final = step, lane_step, initial, final
      @strict, @volatility, @context, @moving = strict, volatility, context, moving&.dup&.freeze
      @direct, @hypothetical, @keeps_inputs = direct, hypothetical, keeps_inputs
      @order_dependent, @cost = !!order_dependent, cost
      @component_id = component_id && String(component_id).dup.freeze
      @semantic_version = semantic_version
      freeze
    end

    def order_dependent? = @order_dependent
  end

  # A column's host type name carrying its typmod (a type with a class rule), equal to the plain name.
  class HostTypmodName < String
    attr_reader :typmod
    def initialize(name, typmod)
      super(name)
      @typmod = typmod
    end

    def element = HostTypmodName.new(self[0...-2], @typmod)
  end

  HostCast = Struct.new(:source, :target, :function, :context, :cost, keyword_init: true)
  HostOperator = Struct.new(:symbol, :function, :left, :right, :commutator, :negator, :restrict, :component, keyword_init: true) do
    include HostPlainRoutine

    # A prefix operator has no left operand.
    def args = [left, right].compact
    def result = function.result
  end

  # The host part of an Environment: every registered type, cast, operator, GiST opclass and
  # aggregate. Immutable; each registration builds a new registry.
  class HostRegistry
    PARTS = %i[types casts operators aggregates prefixes kernels windows sets named_gist gin owners].freeze

    # `owners` names the component that registered each type; `components` holds the components in
    # the order of their first registrations.
    attr_reader(*PARTS, :components, :tiers)

    def initialize(components: [], **parts)
      PARTS.each { |part| instance_variable_set(:"@#{part}", parts.fetch(part, {}).freeze) }
      @components = components.freeze
      # jed's own routines come first and a database's definitions last (builtin-registration.md D1).
      @tiers = components.each_with_index.to_h.merge(preloaded: -1, database: components.length).freeze
      @stand_ins = {}
      freeze
    end
    EMPTY = new

    def with(**changes)
      HostRegistry.new(components: @components, **PARTS.to_h { |part| [part, public_send(part)] }, **changes)
    end

    def empty? = @windows.empty? && @sets.empty? && @types.empty? && @casts.empty? && @operators.empty? && @prefixes.empty? && @aggregates.empty?

    # The stand-in of a type string (a host type, or an array of one, with an optional typmod), or nil.
    def stand_in(type, typmod = nil)
      return nil if @types.empty? || !type.is_a?(String)
      key = [type, typmod]
      cached = @stand_ins[key]
      return cached unless cached.nil?
      array = type.end_with?('[]')
      base = array ? type[0...-2] : type
      host = @types[base.sub(/\(.*\)\z/, '')]
      @stand_ins[key] = host ? HostStandIn.for_type(host, typmod, array: array) : false
    end
    def type(name) = @types[name]
    def type?(name) = @types.key?(name)
    def gist_class(type, name = nil)
      default = @types[type]&.gist
      !name || name == default&.name ? default : @named_gist[[type, name]]
    end

    def cast(source, target) = @casts[[source, target]]

    # A value through a registered cast's function, bound to the cast's target type (uncharged).
    def convert(cast, value)
      result = cast.function.call_one(value)
      host = @types[cast.function.result]
      host && result.is_a?(HostValue) ? host.value(result.lane) : result
    end
    def prefix_operators_for(symbol) = @prefixes.fetch(symbol, [])
    def operators_for(symbol) = @operators.fetch(symbol, [])

    # The registry of the statement running on this thread (Types-level casts and parses need it).
    def self.current = Thread.current[:jed_native_host_registry] || EMPTY

    def self.engine = Thread.current[:jed_native_host_engine]

    def self.on_new_stack(&block)
      registry, owner = current, engine
      Fiber.new { with_current(registry, owner, &block) }.resume
    end

    # Runs one level of a recursion that is as deep as a statement's queries nest, which may be the
    # whole nesting limit. Every eighth level gets a VM stack of its own. +counter+ names the
    # instance variable of +holder+ that counts the levels.
    LEVELS_PER_STACK = 8

    def self.nested_level(holder, counter, &block)
      depth = holder.instance_variable_get(counter) || 0
      holder.instance_variable_set(counter, depth + 1)
      ((depth + 1) % LEVELS_PER_STACK).zero? ? on_new_stack(&block) : yield
    ensure
      holder.instance_variable_set(counter, depth)
    end

    def self.with_current(registry, engine = self.engine)
      previous_engine = self.engine
      Thread.current[:jed_native_host_engine] = engine
      previous = Thread.current[:jed_native_host_registry]
      Thread.current[:jed_native_host_registry] = registry
      yield
    ensure
      Thread.current[:jed_native_host_registry] = previous
      Thread.current[:jed_native_host_engine] = previous_engine
    end
  end

  # Names a host type may not take (§2): every built-in type name and alias, and record.
  HOST_RESERVED_TYPE_NAMES = (Types::BUILTIN_NAMES + %w[record time bpchar char character int2 int4 int8 float4 float8 json jsonb jsonpath
                                                      smallint integer int bigint real float double\ precision bool boolean numeric dec decimal
                                                      varchar string text bytea uuid date timestamp timestamptz interval
                                                      i16 i32 i64 f32 f64 timetz anyelement anyarray anyrange]).uniq.freeze

  # A host type use as the file format sees it: the built-in type of its class (bytea for varbytes, the
  # integer of an integer class, boolean for bool, uuid for bytes(16), the integer of width n for
  # bytes(2/4/8), else the generic `bytes(n)`), carrying the use's descriptor in #host — every byte rule
  # follows the class; only the type reference names the host type (host-types.md §8).
  # A dependency names the host type for resolution, while a physical
  # rewrite also needs the original directory identity without a registry.
  class HostSignatureName < String
    attr_reader :storage_type
    def initialize(type)
      @storage_type = type
      super(type.end_with?('[]') ? "#{type.host[:name]}[]" : type.host[:name])
      freeze
    end
  end

  class HostStandIn < String
    attr_reader :host

    def self.make(type, host)
      value = new(type)
      value.instance_variable_set(:@host, host)
      value.freeze
    end

    def storage_modifier
      return {} unless self == 'decimal' && @host[:ident][:flags].anybits?(0x80) && @host[:typmod]
      TypeDirectory.unpack_typmod('decimal', @host[:typmod]).slice(:precision, :scale)
    end

    def self.array_of(elem) = elem.is_a?(HostStandIn) ? make("#{elem}[]", elem.host) : "#{elem}[]"
    def element = HostStandIn.make(self[0...-2], @host)

    def self.class_type(cls, width)
      case cls
      when TypeDirectory::CLASS_VARBYTES then 'bytea'
      when TypeDirectory::CLASS_BOOL then 'boolean'
      when TypeDirectory::CLASS_INT16 then 'i16'
      when TypeDirectory::CLASS_INT32 then 'i32'
      when TypeDirectory::CLASS_INT64 then 'i64'
      when TypeDirectory::CLASS_FLOAT32 then 'f32'
      when TypeDirectory::CLASS_FLOAT64 then 'f64'
      when TypeDirectory::CLASS_INTERVAL then 'interval'
      when TypeDirectory::CLASS_DECIMAL then 'decimal'
      when TypeDirectory::CLASS_JSONB then 'jsonb'
      else { 16 => 'uuid', 2 => 'i16', 4 => 'i32', 8 => 'i64' }.fetch(width, "bytes(#{width})")
      end
    end

    # The stand-in of a registered type's use with typmod (nil: none).
    def self.for_type(type, typmod = nil, array: false)
      cls, width = type.use_class(typmod)
      host = { name: type.name, ident: type.identity, typmod: typmod, cls: cls, width: width }.freeze
      make(class_type(cls, width) + (array ? '[]' : ''), host)
    end

    # The stand-in a decoded reference names: its slot and typmod (−1: none).
    def self.from_slot(slot, typmod)
      cls, width = typmod >= 0 && slot[:pairs][typmod] || [slot[:cls], slot[:width]]
      ident = { name: slot[:name], component: slot[:component], version: slot[:version], cls: slot[:cls],
                width: slot[:width], flags: slot[:flags] }
      host = { name: slot[:name], ident: ident, typmod: typmod >= 0 ? typmod : nil, cls: cls, width: width, slot: slot }
      make(class_type(cls, width), host)
    end

    # A host value → the stand-in's storage form.
    def self.to_storage(stand_in, value)
      lane = value.lane
      case stand_in.to_s
      when 'decimal', 'interval', 'jsonb' then Types.storage_value(stand_in.to_s, lane)
      when 'bytea' then Bytea.new(lane)
      when 'boolean' then lane
      when 'uuid'
        h = lane.unpack1('H*')
        "#{h[0, 8]}-#{h[8, 4]}-#{h[12, 4]}-#{h[16, 4]}-#{h[20, 12]}"
      when 'i16', 'i32', 'i64'
        return lane if lane.is_a?(Integer)
        w = lane.bytesize
        u = lane.unpack1(w == 2 ? 'n' : (w == 4 ? 'N' : 'Q>'))
        u - (1 << (8 * w - 1))
      else lane
      end
    end

    # The stand-in's storage form → a lane of the host's form (:int, :bool or :bytes).
    def self.lane_from_storage(stand_in, raw, form)
      case stand_in.to_s
      when 'uuid' then [raw.to_s.delete('-')].pack('H*')
      when 'i16', 'i32', 'i64'
        return raw if form == :int
        # A resident (not re-decoded) leaf keeps a bytes(n) element in its lane form already.
        return raw.b if raw.is_a?(String)
        w = { 'i16' => 2, 'i32' => 4, 'i64' => 8 }[stand_in.to_s]
        u = raw + (1 << (8 * w - 1))
        [u].pack(w == 2 ? 'n' : (w == 4 ? 'N' : 'Q>'))
      when 'decimal', 'interval', 'jsonb' then Types.from_storage_value(stand_in.to_s, raw)
      when 'boolean' then raw
      else raw.is_a?(String) ? raw.b : raw
      end
    end
  end
end

require_relative 'host_codecs'
