# frozen_string_literal: true

module JedNative
  # A result and a binding are owned by the caller. Mutable containers and
  # strings must never alias a stored cell or a retained prepared expression.
  module HostValues
    # Types whose values nothing can change, so that a caller may hold the engine's own.
    PLAIN_TYPES = %w[i16 i32 i64 boolean f32 f64 decimal date time timestamp timestamptz].freeze

    module_function

    # The places of the columns whose values `own_values!` copies.
    def copied_columns(types) = types.each_index.reject { |index| PLAIN_TYPES.include?(types[index]) }

    # Puts the caller's own copy of each value in `row`, an Array that nothing else holds.
    def own_values!(row, columns)
      index = 0
      while (column = columns[index])
        value = row.at(column)
        row[column] = copy(value) unless value.nil?
        index += 1
      end
      row
    end

    def copy(value, validate: true)
      case value
      when String
        # A collation label belongs to one statement's expressions.
        copy = value.instance_of?(CollatedText) ? String.new(value) : value.dup
        encoding = value.encoding
        unless value.is_a?(Bytea) || encoding == Encoding::BINARY || !validate
          # Naming an encoding makes Ruby forget that it has read the bytes, and it would read them again.
          copy.force_encoding(Encoding::UTF_8) unless encoding == Encoding::UTF_8
          raise Error.new('22021', 'text must be valid UTF-8 without NUL') unless copy.valid_encoding? && !copy.include?("\0")
        end
        copy
      when ArrayValue
        ArrayValue.new(value.map { |element| copy(element, validate: validate) }, element_type: value.element_type&.dup,
                       dimensions: value.dimensions.dup, lower_bounds: value.lower_bounds.dup)
      when CompositeValue
        CompositeValue.new(value.map { |element| copy(element, validate: validate) }, type_name: value.type_name.dup,
                           field_names: value.field_names&.map(&:dup), field_types: value.field_types&.map(&:dup))
      when CollatedBpchar then Bpchar.new(value.text)
      when Array then value.map { |element| copy(element, validate: validate) }
      when Hash then value.to_h { |key, element| [copy(key, validate: validate), copy(element, validate: validate)] }
      when JsonValue
        return JsonValue.stored(value.source.dup) if value.unread?
        JsonValue.new(copy(value.value, validate: value.binary && validate), binary: value.binary, source: value.source&.dup)
      else value
      end
    end
  end

  # A result row. Its class holds its column names: an instance variable of an
  # Array is kept outside the object, which costs several times what the row does.
  class Row < Array
    MAXIMUM_CLASSES = 256
    @classes = {}
    @classes_lock = Mutex.new

    class << self
      attr_reader :column_names

      # The class of the rows with these column names; `Row.of(names)[*values]` is one of them.
      def of(names)
        @classes_lock.synchronize do
          @classes[names] || begin
            @classes.shift if @classes.length >= MAXIMUM_CLASSES
            names = names.map { |name| name.dup.freeze }.freeze
            @classes[names] = Class.new(self) { @column_names = names }
          end
        end
      end
    end

    # The value of a column, by its place or its name, or a part of the row as Array#[] takes it.
    def [](key, length = (single = true))
      return single ? super(key) : super if key.is_a?(Integer)
      return super(*[key, *(length unless single)]) if key.is_a?(Range)
      index = self.class.column_names.index(key.to_s)
      index && super(index)
    end

    def to_h = self.class.column_names.zip(self).to_h
  end

  class Result
    include Enumerable
    attr_reader :columns, :column_types, :rows, :cost, :rows_affected
    alias column_names columns

    def initialize(columns: [], column_types: [], rows: [], cost: 0, rows_affected: nil)
      @columns, @column_types, @rows = columns, column_types, rows
      @cost, @rows_affected = cost, rows_affected
    end

    def each
      return enum_for(:each) unless block_given?
      type = Row.of(@columns)
      @rows.each { |values| yield type[*values] }
      self
    end

    def close = nil
    def empty? = @rows.empty?
    def size = @rows.size

    def detach
      @columns = @columns.map(&:dup)
      @column_types = @column_types.map(&:dup)
      copied = HostValues.copied_columns(@column_types)
      @rows = @rows.map { |row| HostValues.own_values!([*row.to_a], copied) }
      self
    end
  end
end
