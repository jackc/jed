# frozen_string_literal: true

module JedNative
  # Orders rows by columns of keys. The keys of a row become one Integer that also holds the row's
  # number, so a plain sort of Integers gives the order, and equal keys keep the order they came in.
  module KeyOrder
    # Sorting is fast while the Integers stay immediate.
    IMMEDIATE_BITS = 62

    # One key of the order: the Integers its values compare as, nil for NULL.
    Key = Struct.new(:codes, :descending, :nulls_first)

    module_function

    # Integers that compare as the engine's values do, equal where they are equal. nil when a value has
    # no such form, as text with a collation of its own.
    def codes(values)
      case values.find { |value| !value.nil? }
      when nil then values
      when Integer then values if values.all? { |value| value.instance_of?(Integer) || value.nil? }
      when true, false then boolean_codes(values)
      when UUID then ranks(values) if values.all? { |value| value.nil? || value.instance_of?(UUID) }
      when String then text_codes(values)
      when Float then float_codes(values)
      when Decimal then decimal_codes(values)
      when DateValue then instants(values, DateValue, :days)
      when TimestampValue then instants(values, TimestampValue, :micros)
      when TimeValue then instants(values, TimeValue, :micros)
      end
    end

    # What charging each value as a sort key adds up to (cost.md §3 "sort_key / hash_key"), for values
    # that `codes` takes.
    def key_units(values)
      case values.find { |value| !value.nil? }
      when UUID then 0
      when String then values.sum { |value| value ? value.bytesize : 0 }
      when Decimal then values.sum { |value| LogicalMemory.payload(value) }
      else 0
      end
    end

    # The same for each value as a hash key.
    def hash_units(values)
      case values.find { |value| !value.nil? }
      when UUID then 0
      when String then values.sum { |value| value ? ColumnProgram.hash_work(value.bytesize) : 0 }
      when Decimal then values.sum { |value| ColumnProgram.hash_work(LogicalMemory.payload(value)) }
      else 0
      end
    end

    # `codes` for the raw values of a typed column (column_batch.rb).
    def raw_codes(form, values)
      case form
      when :integer, :decimal then values
      when :boolean then boolean_codes(values)
      when :float then float_codes(values)
      when :text then text_codes(values)
      when :uuid then ranks(values)
      end
    end

    def boolean_codes(values)
      return unless values.all? { |value| value == true || value == false || value.nil? }
      values.map { |value| value ? 1 : value.nil? ? nil : 0 }
    end

    def text_codes(values)
      plain = values.map do |value|
        next value if value.nil? || value.instance_of?(String)
        return nil unless value.instance_of?(CollatedText) && !collated?(value)
        String.new(value)
      end
      ranks(plain)
    end

    def collated?(value)
      label = CollationRules.label(value) or return false
      !!(label.table || label.conflict || label.none)
    end

    # NaN is above every number and equal to itself, and the two zeros are equal.
    def float_codes(values)
      return unless values.all? { |value| value.nil? || value.instance_of?(Float) }
      ranked = ranks(values.map { |value| value.nil? || value.nan? ? nil : value.zero? ? 0.0 : value })
      above = values.length
      ranked.each_with_index.map { |code, index| code || (values[index] && above) }
    end

    # Coefficients at one scale. A scale far from the others would only make long numbers.
    def decimal_codes(values)
      least = most = nil
      values.each do |value|
        next if value.nil?
        return nil unless value.instance_of?(Decimal)
        scale = value.scale
        least = scale if least.nil? || scale < least
        most = scale if most.nil? || scale > most
      end
      return values.map { |value| value&.coefficient } if least == most
      return if most - least > IMMEDIATE_BITS
      values.map { |value| value && value.coefficient * Decimal.power(most - value.scale) }
    end

    # Dates and times by their count, with the infinities outside all of them.
    def instants(values, type, count)
      values.map do |value|
        next if value.nil?
        return nil unless value.instance_of?(type)
        number = value.public_send(count)
        next number if number.is_a?(Integer)
        number.positive? ? 1 << 63 : -(1 << 63)
      end
    end

    # The place of each value among the distinct ones.
    def ranks(values)
      places = {}
      values.uniq.tap { |distinct| distinct.delete(nil) }.sort.each_with_index { |value, place| places[value] = place }
      values.map { |value| places[value] }
    end

    # One Integer for the keys of each row, not negative and below the count given beside it.
    def combine(keys)
      combined, count = offsets(keys.first)
      room = IMMEDIATE_BITS - combined.length.bit_length
      keys.drop(1).each do |key|
        codes, width = offsets(key)
        # Among so many rows only so many keys differ.
        combined, count = condensed(combined) if bits(count) + bits(width) > room && bits(count) > combined.length.bit_length
        codes, width = condensed(codes) if bits(count) + bits(width) > room
        index = -1
        combined = combined.map { |code| code * width + codes[index += 1] }
        count *= width
      end
      [combined, count]
    end

    def bits(count) = (count - 1).bit_length

    def condensed(codes)
      codes = ranks(codes)
      [codes, codes.max + 1]
    end

    # The codes of a key from zero on, in the direction it sorts and with NULL in its place.
    def offsets(key)
      codes, descending, nulls_first = *key
      present = codes.include?(nil) ? codes.compact : codes
      return [codes.map { 0 }, 1] if present.empty?
      least, greatest = present.minmax
      width = greatest - least + 1
      return [descending ? codes.map { |code| greatest - code } : least.zero? ? codes : codes.map { |code| code - least }, width] if present.equal?(codes)
      absent = nulls_first ? 0 : width
      base = nulls_first ? 1 : 0
      moved = if descending then codes.map { |code| code ? greatest - code + base : absent }
              else codes.map { |code| code ? code - least + base : absent }
              end
      [moved, width + 1]
    end

    # The row numbers in the order of `combine`'s answer, or the first `keep` of them.
    def sorted(combined, count, keep = nil)
      shift = combined.length.bit_length
      combined, = condensed(combined) if bits(count) + shift > IMMEDIATE_BITS
      index = -1
      packed = combined.map { |code| (code << shift) | (index += 1) }
      packed = keep && keep < packed.length ? packed.min(keep) : packed.sort
      mask = (1 << shift) - 1
      packed.map! { |code| code & mask }
    end

    # The row numbers in the order of the keys.
    def permutation(keys, keep = nil)
      return [] if keys.first.codes.empty?
      sorted(*combine(keys), keep)
    end

    # The values at `positions`, which may be more than one call takes as arguments.
    def gather(values, positions)
      return values.values_at(*positions) if positions.length <= GATHERED
      positions.each_slice(GATHERED).flat_map { |part| values.values_at(*part) }
    end
    GATHERED = 4096
  end
end
