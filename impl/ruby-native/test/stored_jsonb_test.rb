# frozen_string_literal: true

require_relative '../lib/jed_native'

# The direct reader of a jsonb in a leaf (stored_jsonb.rb) gives what the page codec gives for whatever the
# codec writes, and leaves every damaged value to it.
module StoredJsonbTest
  include JedNative
  module_function

  STRINGS = ['', 'a', 'é日本', 'x' * 300, "\u0001"].freeze

  def random_value(random, depth = 0)
    case random.rand(depth > 4 ? 5 : 8)
    when 0 then nil
    when 1 then random.rand(2).zero?
    when 2 then Decimal.new((random.rand(3) - 1) * random.rand(10**random.rand(1..40)), random.rand(20))
    when 3 then STRINGS.sample(random: random)
    when 4 then Decimal.new(random.rand(100))
    when 5, 6 then Array.new(random.rand(4)) { random_value(random, depth + 1) }
    else Array.new(random.rand(5)) { |index| [('a'.ord + index).chr * random.rand(1..200), random_value(random, depth + 1)] }.to_h
    end
  end

  def by_codec(codec, bytes)
    node, finish = codec.decode_jsonb_body(bytes, 1)
    finish == bytes.bytesize && bytes.getbyte(0).zero? ? JsonValue.new(Types.json_from_storage_node(node)) : nil
  rescue StandardError
    nil
  end

  def directly(bytes)
    StoredJsonb.read("zz".b + bytes + 'tail'.b, 2, 2 + bytes.bytesize)
  rescue Error
    nil
  end

  def run
    random, codec = Random.new(3), FileFormat.new
    4000.times do
      whole = "\0".b + codec.encode_jsonb_body(Types.json_storage_node(random_value(random)))
      raise "not read: #{whole.inspect}" unless directly(whole)
      damaged = whole.dup.tap { |bytes| bytes.setbyte(random.rand(bytes.bytesize), random.rand(256)) }
      [whole, damaged, whole[0, random.rand(1..whole.bytesize)]].each do |bytes|
        value = directly(bytes) or next
        raise "read otherwise: #{bytes.inspect}" unless value.value.inspect == by_codec(codec, bytes)&.value.inspect
      end
    end
    puts 'PASS stored_jsonb'
  end
end

StoredJsonbTest.run
