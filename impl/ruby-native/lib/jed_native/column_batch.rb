# frozen_string_literal: true

module JedNative
  # Typed columns of a base table's rows, one batch at a time: a B+tree leaf of a paged table, or a slice
  # of a resident one. Compiled window programs and the operators above them read columns; a row object
  # is made only for a value no typed column holds (ruby-runtime-compilation.md "Column batches").
  #
  # The typed values of a column are immediate wherever Ruby allows: an integer, date, time or timestamp
  # is its stored Integer, a decimal of a fixed scale its unscaled Integer, a Boolean true or false. A uuid
  # is the engine's own value.
  # NULL is nil. Every value is in storage-key order, and everything a batch answers is shared and frozen.
  class BatchColumn
    # `form` is one of :integer, :decimal, :boolean, :float, :text and :uuid, or :engine for values as the
    # evaluator reads them (row_programs.rb). `dense` says that no value is NULL
    # or left in storage. `codes` and `entries`, if set, are the dictionary the values came from.
    # `widest` is the most bytes a value of a text column has.
    attr_reader :form, :scale, :dense, :codes, :entries, :widest, :bytes

    # Whether a value was left in storage.
    def stored?
      return @stored unless @stored.nil?
      @stored = @form == :text && !@dense && (@entries || @values).any?(StoredReference)
    end

    # `bytes` are what the values take, where only their maker can tell.
    def initialize(form, values, dense:, scale: nil, codes: nil, entries: nil, widest: 0, bytes: nil)
      @form, @values, @dense, @scale, @codes, @entries, @widest = form, values, dense, scale, codes, entries, widest
      return @bytes = bytes if bytes
      @bytes = 8 * (values || codes).length * (codes ? 2 : 1)
      @bytes += (entries || values).sum { |value| value.is_a?(String) ? 40 + value.bytesize : 40 } if form == :text
      @bytes += 8 * length if sized?
      @bytes += values.length * UUID_BYTES if form == :uuid
      @bytes += values.length * LeafColumns::DECIMAL_BYTES if form == :engine
    end

    # What Ruby holds for one, whose text is too long to lie within the smallest object.
    UUID_BYTES = 80

    # What `count` values from `first` hold beside their slots (memory.md §3).
    def payload(first, count)
      return (first...first + count).sum { |slot| LogicalMemory.payload(values[slot]) } if @form == :engine
      return 0 unless sized?
      first.zero? && count == length ? (@payload ||= sizes.sum) : sizes[first, count].sum
    end

    def length = (@codes || values).length

    # Whether what a value holds follows from its typed form, and is not nothing.
    def sized? = @form == :text || @form == :decimal

    # What each value holds beside its slot. The footprints of joins ask for it with every run.
    def sizes
      @sizes ||= if @codes then @entries.map { |value| size(value) }.values_at(*@codes)
                 else values.map { |value| size(value) }
                 end
    end

    # The same of the values at `slots`.
    def payload_at(slots)
      return 0 unless sized? || @form == :engine
      return payload(0, slots.length) if slots.length == length
      sized? ? sizes.values_at(*slots).sum : slots.sum { |slot| size(values[slot]) }
    end

    # The same of one value.
    def size(value)
      if value.nil? then 0
      elsif @form == :text then value.instance_of?(StoredReference) ? value.bytes : value.bytesize
      elsif @form == :decimal then BatchColumn.decimal_payload(value)
      else @form == :engine ? LogicalMemory.payload(value) : 0
      end
    end

    # What a decimal holds beside its slot, by its coefficient.
    def self.decimal_payload(value) = value.nil? || value.zero? ? 0 : ColumnProgram.groups(value.abs) * MemorySchedule::DECIMAL_GROUP

    # A dictionary's values are spelled out when something asks for them.
    def values = @values ||= @codes.map { |code| @entries[code] }.freeze

    # How many values are present, and their sum, least and greatest, of an :integer or :decimal column.
    def summary = @summary ||= BatchColumn.summarize(present)
    def present = @dense ? values : values.compact
    def self.summarize(present) = [present.length, present.sum, *present.minmax].freeze
  end

  # The engine's values of a column of a leaf, each read when it is first asked for: most cost more to read
  # than the row they are in, and a filter may leave few of them.
  class ValuesOnDemand
    include Enumerable
    attr_reader :length

    def initialize(length, &read)
      @length, @read = length, read
      @values = Array.new(length, UNREAD)
    end
    UNREAD = Object.new.freeze
    private_constant :UNREAD

    def [](slot, count = nil)
      return Array.new([count, @length - slot].min) { |index| self[slot + index] } if count
      value = @values[slot]
      UNREAD.equal?(value) ? @values[slot] = @read.call(slot) : value
    end

    def values_at(*slots) = slots.map { |slot| self[slot] }
    def each = @length.times { |slot| yield self[slot] }
    def to_ary = to_a
  end

  # How the engine's values and the typed ones become each other.
  module ColumnForms
    INTEGER_TYPES = %w[i16 i32 i64 date time timestamp timestamptz].freeze

    module_function

    # The form of a stored column, or nil when only the engine's own values will do.
    def of(column)
      type = column[:type]
      # The file names a host type by the scalar it is stored as.
      return if type.is_a?(HostStandIn)
      case type
      when *INTEGER_TYPES then :integer
      when 'boolean' then :boolean
      when 'f32', 'f64' then :float
      when 'text' then :text
      when 'uuid' then :uuid
      when 'decimal' then :decimal if fixed_scale(column)
      end
    end

    # The form of a computed value, or nil.
    def of_type(type)
      case type
      when *INTEGER_TYPES then :integer
      when 'boolean' then :boolean
      when 'f64' then :float
      when 'text', 'decimal', 'uuid' then type.to_sym
      end
    end

    # Whether a column holds decimals of any scale, which have no typed form.
    def free_decimal?(column) = decimal?(column) && fixed_scale(column).nil?

    # Whether a column has values that a program takes only as the evaluator reads them.
    def engine_values?(column) = column[:type].instance_of?(String) && of(column).nil?

    # Whether a column holds values without a typed form that can be read without the catalog.
    def opaque?(column)
      type = column[:type]
      return false unless type.instance_of?(String)
      OPAQUE_TYPES.include?(type) || Types::RANGES.key?(type) || type.end_with?('[]') && BUILT_IN.include?(type.delete_suffix('[]'))
    end
    OPAQUE_TYPES = %w[json jsonb interval bytea bpchar].freeze
    BUILT_IN = (INTEGER_TYPES + OPAQUE_TYPES + %w[boolean f32 f64 text uuid decimal]).freeze

    # Whether a stored column is a decimal, and not a host type that is stored as one.
    def decimal?(column) = column[:type].instance_of?(String) && column[:type] == 'decimal'

    # The scale every value of a decimal column has, or nil.
    def fixed_scale(column)
      precision, scale = modifier(column)
      scale if column[:type] == 'decimal' && precision&.between?(1, 38) && scale >= 0
    end

    # The most digits a value of a decimal column has.
    def precision(column) = modifier(column)[0]

    def modifier(column)
      precision, scale = column[:precision], column[:scale]
      if precision.nil? && (modifier = column[:type_mod])
        precision, scale = modifier.is_a?(Array) ? modifier : modifier.values_at(:precision, :scale)
      end
      [precision, scale || 0]
    end

    # The typed value of one of the engine's, whose scale a decimal loses.
    def raw(type, value)
      case type
      when 'decimal' then value&.coefficient
      when 'date', 'time', 'timestamp', 'timestamptz' then Types.storage_value(type, value)
      when 'text' then value.nil? || value.instance_of?(String) ? value : String.new(value)
      else value
      end
    end

    # The engine's value of a typed one.
    def engine_value(type, value, scale = nil)
      case type
      when 'decimal' then value && Decimal.new(value, scale, check: false)
      when 'date' then value && DateValue.stored(value)
      when 'timestamp', 'timestamptz' then value && TimestampValue.stored(value, type == 'timestamptz')
      when 'time' then Types.from_storage_value(type, value)
      else value
      end
    end

    # A decimal column that may have several scales, whose values stay the engine's.
    def scaled(values)
      BatchColumn.new(:engine, values.freeze, dense: !values.include?(nil)) if values.all? { |value| value.nil? || value.instance_of?(Decimal) }
    end

    # A column of the engine's values, or nil when one of them has no typed form.
    def typed(column, values)
      return scaled(values) if free_decimal?(column)
      return BatchColumn.new(:engine, values.freeze, dense: values.none?(nil)) if engine_values?(column)
      form, dense, scale = of(column), true, nil
      case form
      when nil then return
      when :decimal
        scale = fixed_scale(column)
        values = values.map do |value|
          next dense = nil if value.nil?
          return nil unless value.is_a?(Decimal) && value.scale == scale
          value.coefficient
        end
      when :text
        return typed_text(values)
      else
        case column[:type]
        when 'date', 'time', 'timestamp', 'timestamptz'
          values = values.map { |value| value.nil? ? dense = nil : Types.storage_value(column[:type], value) }
        when 'f32', 'f64'
          return unless values.all? { |value| value.nil? || value.instance_of?(Float) }
        when 'uuid'
          return unless values.all? { |value| value.nil? || value.instance_of?(UUID) }
        end
        dense &&= !values.include?(nil)
      end
      BatchColumn.new(form, values.freeze, dense: !!dense, scale: scale)
    end

    def typed_text(values)
      widest, dense = 0, true
      values = values.map do |value|
        next dense = nil if value.nil?
        if value.is_a?(StoredReference)
          dense = false
          widest = value.bytes if value.bytes > widest
          next value
        end
        # A label of a loaded collation is part of how the value compares.
        return nil if !value.instance_of?(String) && CollationRules.label(value)&.table
        # The copies of a column lie side by side; the rows' own strings lie where their statement
        # left them, and a scan of those waits for memory.
        value = String.new(value)
        widest = value.bytesize if value.bytesize > widest
        value
      end
      BatchColumn.new(:text, values.freeze, dense: !!dense, widest: widest)
    end
  end

  # The typed columns of a parsed leaf, decoded in bulk. The leaf's directory was validated when it was
  # parsed; what is checked here is what one value's decoding checks.
  module LeafColumns
    NULL_SLOTS = Array.new(256) { |bits| (0..7).select { |slot| bits.anybits?(0x80 >> slot) }.freeze }.freeze
    BIAS32, BIAS64 = 1 << 31, 1 << 63

    module_function

    # Column `region` of a leaf of `count` rows, or nil when it has no typed form. `large` answers the
    # reference that stands for a compressed or external value of a slot.
    def decode(column, region, count, &large)
      return (values = decimals(region)) && ColumnForms.scaled(values) if ColumnForms.free_decimal?(column)
      form = ColumnForms.of(column) or return
      return decode_text(region, count, &large) if form == :text
      values = decode_fixed(column[:type], form, region, count)
      dense = nulls(region[:bitmap], count, values)
      if column[:type] == 'time' && !values.all? { |value| value.nil? || value.between?(0, 86_400_000_000) }
        raise Error.new('XX001', 'time value out of range')
      end
      BatchColumn.new(form, values.freeze, dense: dense, scale: (ColumnForms.fixed_scale(column) if form == :decimal))
    end

    def decode_fixed(type, form, region, count)
      body, width = region[:body], region[:width]
      raise Error.new('XX001', 'unexpected end of page data') if body.bytesize < count * width
      if form == :float
        return body.unpack("#{type == 'f32' ? 'g' : 'G'}#{count}")
      elsif form == :uuid then return uuids(body, count)
      elsif form == :boolean
        return body.unpack("C#{count}").map! do |byte|
          raise Error.new('XX001', 'invalid boolean value') if byte > 1
          byte == 1
        end
      end
      case width
      when 2 then body.unpack("n#{count}").map! { |value| value - 32_768 }
      when 4 then body.unpack("N#{count}").map! { |value| value - BIAS32 }
      when 8 then halves(body.unpack("N#{2 * count}"), count)
      else
        # Two words of a 16-byte decimal.
        high = body.unpack("Q>#{2 * count}")
        Array.new(count) { |slot| ((high[2 * slot] - BIAS64) << 64) + high[2 * slot + 1] }
      end
    end

    def uuids(body, count)
      digits = body.unpack1("H#{32 * count}")
      Array.new(count) do |slot|
        at = 32 * slot
        UUID.new("#{digits[at, 8]}-#{digits[at + 8, 4]}-#{digits[at + 12, 4]}-#{digits[at + 16, 4]}-#{digits[at + 20, 12]}").freeze
      end
    end

    # A 64-bit value from its halves stays an immediate Integer all the way.
    def halves(words, count)
      values = Array.new(count)
      slot = word = 0
      while slot < count
        values[slot] = ((words[word] - BIAS32) << 32) + words[word + 1]
        slot += 1
        word += 2
      end
      values
    end

    # Whether a region has no NULL, or nil when some of its values do not stand whole in it.
    def in_place(region)
      return region[:bitmap].count("\0") == region[:bitmap].bytesize if region[:width]
      body, low, dense = region[:body], 0, true
      region[:ends].each do |high|
        if high == low then dense = false
        elsif (tag = body.getbyte(low)) != 0 && tag != FileFormat::TAG_INLINE_BARE then return nil
        end
        low = high
      end
      dense
    end

    # Puts the NULLs of a bitmap into its values; answers whether there were none.
    def nulls(bitmap, count, values)
      return true if bitmap.count("\0") == bitmap.bytesize
      bitmap.each_byte.with_index do |bits, index|
        next if bits.zero?
        NULL_SLOTS[bits].each { |slot| values[8 * index + slot] = nil if 8 * index + slot < count }
      end
      false
    end

    # What a Decimal and its place in an Array take, with a coefficient that is an immediate.
    DECIMAL_BYTES = 48

    # The values of a region of decimals of any scale, or nil when one of them is one `decimal` leaves.
    def decimals(region)
      return unless region[:ends]
      body, low = region[:body], 0
      region[:ends].map do |high|
        span = body.byteslice(low, high - low)
        low = high
        next if span.empty?
        decimal(span) || (return nil)
      end
    end

    # A decimal from its bytes (format.md "Value codec"), or nil when it is compressed, kept outside the
    # leaf or not as the codec writes it.
    def decimal(span)
      return if span.bytesize < 6
      tag, flags, scale, count, *groups = span.unpack('CCnnn*')
      return unless tag.zero? && flags < 2 && groups.length == count && span.bytesize == 6 + 2 * count
      coefficient = 0
      groups.each do |group|
        return if group > 9999
        coefficient = coefficient * 10_000 + group
      end
      Decimal.new(flags.zero? ? coefficient : -coefficient, scale)
    end

    # The value at `slot` of a region of decimals of one scale.
    def fixed_decimal(column, region, slot)
      scale, width = ColumnForms.fixed_scale(column), region[:width]
      return if scale.nil? || width.nil? || (region[:bitmap].getbyte(slot / 8) & (0x80 >> (slot % 8))) != 0
      coefficient = case width
                    when 2 then region[:body].unpack1('n', offset: slot * 2) - 32_768
                    when 4 then region[:body].unpack1('N', offset: slot * 4) - BIAS32
                    when 8 then region[:body].unpack1('Q>', offset: slot * 8) - BIAS64
                    else return
                    end
      Decimal.new(coefficient, scale, check: false)
    end

    def decode_text(region, count, &large)
      if (codes = region[:codes])
        used = codes.uniq
        entries = Array.new(region[:entries].length)
        used.each { |code| entries[code] = text_value(region[:entries][code], code) { large.call(codes.index(code)) } }
        present = used.map { |code| entries[code] }
        return BatchColumn.new(:text, nil, dense: present.all?(String), codes: codes, entries: entries.freeze, widest: widest(present))
      end
      body, low = region[:body], 0
      slot = -1
      values = region[:ends].map do |high|
        slot += 1
        span = body.byteslice(low, high - low)
        low = high
        text_value(span, slot, &large)
      end
      BatchColumn.new(:text, values.freeze, dense: values.all?(String), widest: widest(values))
    end

    def text_value(span, slot)
      return if span.empty?
      return yield(slot) unless span.getbyte(0) == FileFormat::TAG_INLINE_BARE
      value = span.byteslice(1, span.bytesize - 1).force_encoding(Encoding::UTF_8)
      raise Error.new('XX001', 'stored text is not valid UTF-8') unless value.valid_encoding?
      value.freeze
    end

    def widest(values)
      values.reduce(0) do |most, value|
        length = value.is_a?(String) ? value.bytesize : value ? value.bytes : 0
        length > most ? length : most
      end
    end
  end

  # The rows of one leaf of a paged table.
  class LeafBatch
    attr_reader :leaf

    def initialize(rows, leaf)
      @rows, @leaf = rows, leaf
    end

    def length = @leaf.data[:count]

    # The typed column `ordinal`, or nil.
    def column(ordinal) = @leaf.column(ordinal) || catalog_column(ordinal)

    # A column whose values only the catalog tells how to read. They stay with the batch, since a leaf may
    # outlive the types.
    def catalog_column(ordinal)
      definition = @rows.columns[ordinal]
      return if !ColumnForms.engine_values?(definition) || ColumnForms.free_decimal?(definition) || ColumnForms.opaque?(definition)
      @columns ||= {}
      @columns.fetch(ordinal) do
        dense = @leaf.in_place(ordinal)
        @columns[ordinal] = unless dense.nil?
                              BatchColumn.new(:engine, ValuesOnDemand.new(length) { |slot| @rows.value_at(@leaf, slot, ordinal) }, dense: dense, bytes: 0)
                            end
      end
    end

    # Whether a value of the column was left in storage.
    def stored?(ordinal) = !!column(ordinal)&.stored?

    # The row at `slot` as the evaluator reads it.
    def row(slot) = @rows.row_at(@leaf, slot)

    # The rows at `slots`, with the values of `ordinals` alone. nil when one of those has no typed form or
    # was left in storage.
    def rows(slots, ordinals, width)
      return if ordinals.any? { |ordinal| (typed = column(ordinal)).nil? || typed.stored? }
      return Array.new(slots.length) { Array.new(width) } if ordinals.empty?
      absent = Array.new(slots.length)
      Array.new(width) { |ordinal| ordinals.include?(ordinal) ? values(ordinal, slots) : absent }.transpose
    end

    # The bytes of the values of a text column at `slots` that are still in storage.
    def large_bytes(ordinal, slots)
      return 0 unless stored?(ordinal)
      column(ordinal).values.values_at(*slots).sum { |value| value.is_a?(StoredReference) ? value.bytes : 0 }
    end

    # A row with the values of `ordinals` alone.
    def partial_row(slot, ordinals, width)
      row = Array.new(width)
      ordinals.each { |ordinal| row[ordinal] = value(ordinal, slot) }
      row
    end

    def value(ordinal, slot)
      typed = column(ordinal) or return row(slot)[ordinal]
      engine_value(typed, ordinal, typed.values[slot])
    end

    # The engine's values of a column at `slots`, among which a join has a row as often as it matched.
    def values(ordinal, slots)
      typed = column(ordinal)
      return slots.map { |slot| row(slot)[ordinal] } unless typed
      values = typed.values.values_at(*slots)
      case typed.form
      when :text then typed.dense ? values : values.map { |value| value.is_a?(StoredReference) ? value.value : value }
      when :integer, :decimal
        type = @rows.columns[ordinal][:type]
        %w[i16 i32 i64].include?(type) ? values : values.map { |value| ColumnForms.engine_value(type, value, typed.scale) }
      else values
      end
    end

    private

    def engine_value(typed, ordinal, value)
      case typed.form
      when :text then value.is_a?(StoredReference) ? value.value : value
      when :integer, :decimal then value && ColumnForms.engine_value(@rows.columns[ordinal][:type], value, typed.scale)
      else value
      end
    end
  end

  # Rows of a resident table: a run of its entry list, or a slice of a row Array. The typed columns stay
  # with the run, which the versions of a table share until a write touches it. A run holds at most
  # COLUMNS of them, so they take at most that many references for each row.
  class RowBatch
    COLUMNS = 16

    # The batch of a run, whose columns `definitions` describes.
    def self.of(run, definitions)
      held = run.batch
      return held if held&.describes?(definitions)
      run.batch = new(definitions, run.rows)
    end

    def initialize(definitions, rows)
      @definitions, @rows = definitions, rows
      @columns = {}
    end

    def describes?(definitions) = @definitions.equal?(definitions)
    def length = @rows.length

    def column(ordinal)
      return @columns[ordinal] if @columns.key?(ordinal)
      values = @rows.map { |row| row[ordinal] }
      typed = @definitions[ordinal][:plain] ? BatchColumn.new(:engine, values.freeze, dense: false) : ColumnForms.typed(@definitions[ordinal], values)
      @columns = @columns.drop(1).to_h if @columns.length >= COLUMNS
      @columns[ordinal] = typed
    end

    def stored?(ordinal) = !!column(ordinal)&.stored?
    def row(slot) = @rows[slot]
    def slice(first, last) = first.zero? && last == @rows.length ? @rows : @rows[first...last]
    def values(ordinal, slots) = slots.map { |slot| @rows[slot][ordinal] }
  end

  # A leaf's typed columns are held with the leaf in the page cache.
  class PagedLeaf
    # The engine's value of a decimal, or nil where only the page's codec tells what is there.
    def decimal(slot, ordinal)
      region = data[:regions].fetch(ordinal)
      return LeafColumns.fixed_decimal(@columns[ordinal], region, slot) unless region[:ends]
      low = slot.zero? ? 0 : region[:ends][slot - 1]
      LeafColumns.decimal(region[:body].byteslice(low, region[:ends][slot] - low))
    rescue StandardError
      nil
    end

    # The same for a jsonb.
    def jsonb(slot, ordinal)
      region = data[:regions].fetch(ordinal)
      StoredJsonb.read(region[:body], slot.zero? ? 0 : region[:ends][slot - 1], region[:ends][slot])
    rescue Error
      nil
    end

    # Whether a column has no NULL, or nil when some of its values do not stand whole in the leaf.
    def in_place(ordinal) = LeafColumns.in_place(data[:regions].fetch(ordinal))

    # The bytes of a value of no fixed width as the leaf has them.
    def stored_bytes(slot, ordinal)
      region = data[:regions].fetch(ordinal)
      low = slot.zero? ? 0 : region[:ends][slot - 1]
      region[:body].byteslice(low, region[:ends][slot] - low)
    end

    # nil also for a column with a value that does not decode: reading that value reports it.
    def column(ordinal)
      leaf = data
      decoded = leaf[:decoded] ||= {}
      return decoded[ordinal] if decoded.key?(ordinal)
      typed = begin
        if ColumnForms.opaque?(@columns[ordinal]) then opaque_column(ordinal, leaf)
        else
          LeafColumns.decode(@columns[ordinal], leaf[:regions].fetch(ordinal), leaf[:count]) do |slot|
            StoredReference.new(StoredSlot.new(self, slot), ordinal)
          end
        end
      rescue Error
        nil
      end
      decoded[ordinal] = typed
      @pool.decoded_cache.hold(@cache_key, leaf, typed.bytes) if typed
      typed
    end

    # What a value takes beside its bytes, and what each of its bytes becomes, near enough.
    OPAQUE_VALUE, OPAQUE_GROWTH = 160, 8

    # nil when a value is compressed or kept outside the leaf: a program would hold those of many rows.
    def opaque_column(ordinal, leaf)
      region, type = leaf[:regions].fetch(ordinal), @columns[ordinal][:type]
      dense = LeafColumns.in_place(region)
      return if dense.nil?
      values = ValuesOnDemand.new(leaf[:count]) do |slot|
        type == 'jsonb' && jsonb(slot, ordinal) || Types.from_storage_value(type, value(slot, ordinal))
      end
      BatchColumn.new(:engine, values, dense: dense, bytes: leaf[:count] * OPAQUE_VALUE + region[:body].bytesize * OPAQUE_GROWTH)
    end
  end

  # The columns of a leaf not written yet, or of a one-leaf table, from its records.
  module RecordColumns
    # What only a page has.
    def decimal(_slot, _ordinal) = nil
    def jsonb(_slot, _ordinal) = nil
    def stored_bytes(slot, ordinal) = self[:recs][slot].row[ordinal]

    def in_place(ordinal)
      values = self[:recs].map { |record| record.row[ordinal] }
      values.none?(nil) unless values.any?(StoredValue)
    end

    def column(ordinal)
      @typed ||= {}
      return @typed[ordinal] if @typed.key?(ordinal)
      definition = @columns[ordinal]
      opaque = ColumnForms.opaque?(definition)
      typed = if opaque || ColumnForms.of(definition) || ColumnForms.free_decimal?(definition)
                values = Array.new(count) do |slot|
                  stored = self[:recs][slot].row[ordinal]
                  break if opaque && stored.is_a?(StoredValue)
                  next StoredReference.new(StoredSlot.new(self, slot), ordinal) if definition[:type] == 'text' && stored.is_a?(StoredValue)
                  Types.from_storage_value(definition[:type], value(slot, ordinal))
                end
                values && ColumnForms.typed(definition, values)
              end
      @typed[ordinal] = typed
    end
  end
  RecordLeaf.include(RecordColumns)
  ResidentLeaf.include(RecordColumns)

  # The batches of a base table's rows within the ranges of a scan, in the order the scan reads them.
  class ColumnSource
    # nil when the rows have no columns to offer, or the scan is of single rows.
    def self.open(stored, ranges, reverse: false)
      rows = stored[:rows]
      return unless rows.instance_of?(Array) && stored[:native_primary_entries].nil? || rows.is_a?(ResidentRows) || rows.is_a?(PagedRows)
      return if ranges.any?(&:point?)
      return if rows.instance_of?(Array) && ranges.any? { |range| range.low || range.high }
      new(stored, ranges, reverse: reverse)
    end

    def initialize(stored, ranges, reverse: false)
      @rows, @definitions, @ranges, @reverse = stored[:rows], stored[:columns], ranges, reverse
    end

    # Yields [batch, first, last]: the slots of the batch from `first` up to `last` are in a range. In
    # `reverse` the batches come from the end of each range.
    def each(&)
      @ranges.each { |range| each_in(range, &) }
    end

    # How many rows each range has.
    def lengths
      @lengths ||= @ranges.map do |range|
        next @rows.length if range.low.nil? && range.high.nil?
        length = 0
        each_in(range) { |_, first, last| length += last - first }
        length
      end
    end

    def length = lengths.sum

    def reaches?(count)
      each { |_, first, last| return true if (count -= last - first) <= 0 }
      false
    end

    def each_range(&) = @ranges.zip(lengths).each(&)

    # The rows after the first `skip` as the evaluator reads them.
    def rows(skip)
      Enumerator.new do |output|
        each do |batch, first, last|
          skipped = [skip, last - first].min
          skip -= skipped
          (first + skipped...last).each { |slot| output << batch.row(slot) }
        end
      end
    end

    private

    def each_in(range)
      case @rows
      when PagedRows then @rows.each_leaf_range(lower: range.lower, upper: range.upper, reverse: @reverse) { |leaf, first, last| yield LeafBatch.new(@rows, leaf), first, last }
      when ResidentRows then @rows.entries.each_run(range.lower, range.upper, reverse: @reverse) { |run, first, last| yield RowBatch.of(run, @definitions), first, last }
      else
        @slices ||= @rows.each_slice(EntryList::RUN_ENTRIES).map { |rows| RowBatch.new(@definitions, rows) }
        (@reverse ? @slices.reverse_each : @slices.each).each { |batch| yield batch, 0, batch.length }
      end
    end
  end

  # The slot of a leaf that a typed column's reference reads.
  StoredSlot = Struct.new(:leaf, :slot) do
    def [](ordinal) = leaf.value(slot, ordinal)
    def payload_length(ordinal) = leaf.payload_length(slot, ordinal)
  end
end
