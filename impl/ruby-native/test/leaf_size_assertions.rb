# frozen_string_literal: true

require_relative '../lib/jed_native'

# A test-only mode that holds every leaf measure to the full measure of the same records, wherever a
# tree edit asks for one. A test requires this file; a corpus run loads it with
# RUBYOPT=-r<path to this file>.
module LeafSizeAssertions
  KEPT_SIZE = JedNative::LeafMeasure.instance_method(:size)

  class << self
    attr_accessor :checked
  end
  self.checked = 0

  def fits?(codec, records, capacity)
    verify(codec, records)
    super
  end

  def size(codec, records)
    verify(codec, records)
    super
  end

  private

  def verify(codec, records)
    LeafSizeAssertions.checked += 1
    full = codec.full_leaf_size(records)
    kept = KEPT_SIZE.bind_call(self, codec, records)
    return if kept == full

    # Not a StandardError: nothing in the engine may absorb it.
    raise NotImplementedError, "leaf measure #{kept} differs from the full measure #{full} for #{records.length} records"
  end
end
JedNative::LeafMeasure.prepend(LeafSizeAssertions)
