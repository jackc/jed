# frozen_string_literal: true

module JedNative
  # Reads a jsonb value straight from its bytes in a leaf (json.md §2.1), without the tagged nodes and the
  # printed numbers of the page codec. It reads only what the codec writes for a value that stands whole in
  # its leaf. Anything else is nil, and the codec reads the value or reports what is wrong with it.
  class StoredJsonb
    def self.read(bytes, low, high)
      return unless bytes.getbyte(low) == 0
      reader = new(bytes, low + 1, high)
      catch(:irregular) { JsonValue.new(reader.whole, measured: true) }
    end

    def initialize(bytes, at, finish)
      @bytes, @at, @finish = bytes, at, finish
    end

    def whole
      value = node(0)
      irregular unless @at == @finish
      value
    end

    private

    def irregular = throw(:irregular)

    def byte
      irregular if @at >= @finish
      value = @bytes.getbyte(@at)
      @at += 1
      value
    end

    def count
      value = byte
      return value if value < 0x80
      value &= 0x7f
      shift = 7
      loop do
        part = byte
        value |= (part & 0x7f) << shift
        return value if part < 0x80
        shift += 7
        irregular if shift > 28
      end
    end

    def text
      length = count
      from = @at
      @at += length
      irregular if @at > @finish
      @bytes.byteslice(from, length).force_encoding(Encoding::UTF_8)
    end

    def number
      irregular if @at + 5 > @finish
      flags, scale, groups = @bytes.unpack('Cnn', offset: @at)
      from = @at + 5
      @at = from + 2 * groups
      irregular if @at > @finish || flags > 1
      coefficient = 0
      groups.times do |index|
        group = (@bytes.getbyte(from + 2 * index) << 8) | @bytes.getbyte(from + 2 * index + 1)
        irregular if group > 9999
        coefficient = coefficient * 10_000 + group
      end
      Decimal.new(flags.zero? ? coefficient : -coefficient, scale)
    end

    def node(depth)
      irregular if depth > JsonParser::MAX_DEPTH
      case byte
      when 0 then nil
      when 1 then false
      when 2 then true
      when 3 then number
      when 4 then text
      when 6
        items = []
        count.times { items << node(depth + 1) }
        items
      when 7
        members = {}
        count.times do
          irregular unless byte == 4
          name = text
          members[name] = node(depth + 1)
        end
        members
      else irregular
      end
    end
  end
end
