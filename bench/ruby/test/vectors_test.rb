# frozen_string_literal: true

# Pins the splitmix64 + FNV-1a ports to the SAME vectors as bench/rust/src/lib.rs and
# bench/ts/tests/prng.test.ts (benchmarks.md §4/§6). These are the cross-language agreement
# contract: if the param stream or the answer checksum drifts, the gem bench's cross-engine
# checksum would silently disagree with the core's. Run: `mise exec -- ruby bench/ruby/test/vectors_test.rb`.

require "minitest/autorun"
$LOAD_PATH.unshift(File.expand_path("../lib", __dir__))
require "bench"

class VectorsTest < Minitest::Test
  def test_prng_vectors
    {
      1 => [0x910a2dec89025cc1, 0xbeeb8da1658eec67, 0xf893a2eefb32555e,
            0x71c18690ee42c90b, 0x71bb54d8d101b5b9],
      1_234_567 => [0x599ed017fb08fc85, 0x2c73f08458540fa5, 0x883ebce5a3f27c77,
                    0x3fbef740e9177b3f, 0xe3b8346708cb5ecd],
    }.each do |seed, want|
      prng = Bench::Prng.new(seed)
      want.each_with_index do |w, i|
        assert_equal w, prng.next_u64, "seed #{seed} output #{i}"
      end
    end
  end

  def test_checksum_vector
    c = Bench::Checksum.new
    c.int(1)
    c.null
    c.text("abc")
    c.end_row
    c.int(-7)
    c.end_row
    assert_equal "dd6e60407d30d28b", c.hex
  end

  def test_unordered_checksum_counts_duplicates
    [[1, 2, 1], [2, 1, 1]].each do |rows|
      c = Bench::Checksum.new(unordered_rows: true)
      assert_equal "0000000000000000", c.hex
      rows.each do |value|
        c.int(value)
        c.end_row
      end
      assert_equal "eb50964857fd3e2a", c.hex
    end
  end

  def test_real_text_checksum_preserves_integer_and_null_fields
    ["-0.07574654", "-0.07574654042243263"].each do |value|
      single = Bench::Checksum.new(real_text: 1)
      single.text(value)
      single.end_row
      assert_equal "3ceb147d8c844804", single.hex
      c = Bench::Checksum.new(real_text: 2)
      c.int(7)
      c.text(value)
      c.null
      c.end_row
      assert_equal "b5cef4def0777ed8", c.hex
    end
    ["", "NaN", "1.23x", "1e39"].each do |value|
      assert_raises(ArgumentError) { Bench::Checksum.new(real_text: 1).text(value) }
    end
  end

  def test_lower_sample_percentiles
    samples = (0..10).to_a
    assert_equal 5, Bench.percentile(samples, 50)
    assert_equal 9, Bench.percentile(samples, 90)
    assert_equal 9, Bench.percentile(samples, 99)
  end

  def test_write_target_extraction_covers_insert_update_and_delete
    assert_equal "orders", Bench.write_table("INSERT INTO orders VALUES ($1)")
    assert_equal "orders", Bench.write_table("UPDATE orders SET v = $1")
    assert_equal "orders", Bench.write_table("DELETE FROM orders WHERE id=$1")
  end
end
