# frozen_string_literal: true

module JedNative
  # char(n) / bpchar (spec/design/bpchar.md): a string that keeps its padding but whose trailing
  # U+0020 spaces are insignificant to equality, hashing and ordering (§2). It wraps the padded
  # text rather than subclassing String: Ruby's hash tables hash a String by its bytes whatever the
  # class overrides, and DISTINCT / GROUP BY / hash joins must see 'a' and 'a  ' as one key.
  class Bpchar
    include Comparable

    attr_reader :text

    def self.strip(text) = text.to_s.sub(/ +\z/, '')

    # The stripped text a comparison reads, keeping a collation label.
    def self.as_text(value)
      return value unless value.is_a?(Bpchar)
      return CollatedText.new(strip(value), value.collation_label) if value.is_a?(CollatedBpchar)

      strip(value)
    end

    def initialize(text)
      @text = String.new(text.to_s).force_encoding(Encoding::UTF_8).freeze
    end

    def stripped = Bpchar.strip(@text)
    def to_s = @text
    def to_str = @text
    def length = @text.length
    def bytesize = @text.bytesize
    def b = @text.b
    def encoding = @text.encoding
    def valid_encoding? = @text.valid_encoding?
    def frozen? = true

    # A bpchar against a plain string compares as text: the bpchar side stripped (bpchar.md §5).
    def <=>(other)
      case other
      when Bpchar then stripped <=> other.stripped
      when String then stripped <=> other
      end
    end

    def ==(other) = other.is_a?(Bpchar) && stripped == other.stripped
    def eql?(other) = other.is_a?(Bpchar) && stripped.eql?(other.stripped)
    def hash = [Bpchar, stripped].hash
    def inspect = "Bpchar(#{@text.inspect})"

    def method_missing(name, *args, &block)
      return @text.public_send(name, *args, &block) if @text.respond_to?(name)

      super
    end

    def respond_to_missing?(name, include_private = false) = @text.respond_to?(name) || super
  end

  # A bpchar value carrying an expression's collation (collations.rb CollatedText's bpchar twin).
  class CollatedBpchar < Bpchar
    attr_reader :collation_label

    def initialize(text, label)
      super(text)
      @collation_label = label
    end
  end

  module BpcharTypes
    LENGTH_MAX = 10_485_760

    def infer(value)
      return 'bpchar' if value.is_a?(Bpchar)

      super
    end

    def format(value, type = nil, *rest, **options)
      return value.to_s if value.is_a?(Bpchar)

      super
    end

    def cast(value, type, source_type: nil)
      return nil if value.nil?

      target = normalize(type)
      if target == 'bpchar'
        return value if value.is_a?(Bpchar)
        return Bpchar.new(value) if value.is_a?(String) && !value.is_a?(Bytea) && !value.is_a?(UUID)

        return Bpchar.new(super(value, 'text', source_type: source_type))
      elsif value.is_a?(Bpchar)
        return Bpchar.strip(value) if target == 'text'

        # bpchar → T reads T's text input over the padded string (bpchar.md §6)
        return super(value.to_s, type, source_type: 'text')
      end
      super
    end

    def compare(a, b)
      if a.is_a?(Bpchar) || b.is_a?(Bpchar)
        if (a.is_a?(String) || a.is_a?(Bpchar)) && (b.is_a?(String) || b.is_a?(Bpchar))
          return super(Bpchar.as_text(a), Bpchar.as_text(b))
        end
      end
      super
    end

    def promote(left, right)
      l, r = normalize(left), normalize(right)
      return l if [l, r].sort == %w[bpchar text]

      super
    end

    def binary(op, a, b, type: nil)
      if a.is_a?(Bpchar) || b.is_a?(Bpchar)
        name = op.to_s
        if name == '||' && !a.is_a?(Array) && !b.is_a?(Array)
          a = Bpchar.strip(a) if a.is_a?(Bpchar)
          b = Bpchar.strip(b) if b.is_a?(Bpchar)
        elsif %w[like ilike not\ like not\ ilike ~ ~* !~ !~*].include?(name)
          a = a.to_s if a.is_a?(Bpchar)
          b = Bpchar.strip(b) if b.is_a?(Bpchar)
        elsif %w[= <> != < <= > >=].include?(name) && (a.is_a?(Bpchar) || a.is_a?(String)) && (b.is_a?(Bpchar) || b.is_a?(String))
          c = compare(a, b)
          return case name
                 when '=' then c.zero?
                 when '<>', '!=' then !c.zero?
                 when '<' then c.negative?
                 when '<=' then c <= 0
                 when '>' then c.positive?
                 else c >= 0
                 end
        end
      end
      super
    end

    def storage_value(type, value, composites = {})
      return String.new(value.to_s) if value.is_a?(Bpchar)

      super
    end

    def from_storage_value(type, value, composites = {})
      return Bpchar.new(value) if type == 'bpchar' && value.is_a?(String)

      super
    end

    # char(n) on assignment: pad short values; a longer one is 22001 unless the excess is spaces.
    def bpchar_assign(value, length, column = nil)
      value = Bpchar.new(value) unless value.is_a?(Bpchar)
      return value unless length

      text = value.to_s
      size = text.length
      return Bpchar.new(text + ' ' * (length - size)) if size < length
      return value if size == length
      unless text[length..].match?(/\A *\z/)
        raise Error.new('22001', "value too long for type character(#{length}) in column #{column}", data_type_name: "bpchar(#{length})", column_name: column)
      end

      Bpchar.new(text[0, length])
    end

    # char(n) on an explicit cast: pad or cut, never 22001.
    def bpchar_explicit(value, length)
      value = Bpchar.new(value) unless value.is_a?(Bpchar)
      return value unless length

      text = value.to_s
      size = text.length
      return Bpchar.new(text + ' ' * (length - size)) if size < length

      size == length ? value : Bpchar.new(text[0, length])
    end
  end
  Types.singleton_class.prepend(BpcharTypes)

  module BpcharFunctions
    KEEP_SLOTS = %w[bpchar anyelement anycompatible anynonarray anyarray anycompatiblearray].freeze

    def call(name, args, context: nil, arg_types: nil)
      if args.any? { |arg| arg.is_a?(Bpchar) }
        case name
        when 'length', 'char_length', 'character_length'
          return args[0].is_a?(Bpchar) ? Bpchar.strip(args[0]).length : super
        when 'octet_length'
          return args[0].is_a?(Bpchar) ? args[0].bytesize : super
        end
        args = args.each_with_index.map do |arg, index|
          next arg unless arg.is_a?(Bpchar)

          case bpchar_slot(name, args.length, index)
          when :keep then arg
          when :text then Bpchar.strip(arg)
          else arg.to_s
          end
        end
      end
      super(name, args, context: context, arg_types: arg_types)
    end

    # A bpchar argument in a slot only text rows take is stripped (the implicit bpchar → text cast,
    # bpchar.md §7); a slot a bpchar or polymorphic row takes keeps the value; an `any` slot reads
    # the padded text form.
    def bpchar_slot(name, count, index)
      rows = FunctionCatalog::SIGNATURES[name]
      unless rows
        return :padded if %w[like ilike like_escape].include?(name) && index.zero?

        return %w[like ilike like_escape].include?(name) ? :text : :keep
      end

      slots = rows.filter_map do |families, _result, _promote, variadic, defaults|
        next unless variadic ? count >= families.length - 1 : count.between?(families.length - defaults, families.length)

        families[[index, families.length - 1].min]
      end
      return :keep unless (slots & KEEP_SLOTS).empty?
      return :text if slots.include?('text')

      :padded
    end

    def resolve_signature(name, types)
      return types.signature(name) { resolve_signature(name, types.to_a) } if types.instance_of?(Functions::ArgumentTypes)
      super
    rescue Error => error
      raise unless error.sqlstate == '42883' && types.any? { |type| Types.base(type) == 'bpchar' }

      super(name, types.map { |type| Types.base(type) == 'bpchar' ? 'text' : type })
    end
  end
  Functions.singleton_class.prepend(BpcharFunctions)
end
