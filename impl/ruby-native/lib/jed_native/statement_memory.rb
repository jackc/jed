# frozen_string_literal: true

module JedNative
  # An engine keeps what it learns about a statement by the identity of its syntax tree, for the trees it
  # met last. The tree of a long statement takes some twenty times its text, so few of those stay.
  module StatementMemory
    ENTRIES = 64
    # From here a tree says how long its text was.
    LONG_STATEMENT = 16_384
    # What the texts of the long statements in one cache come to, unless there is only one.
    LONG_BYTES = 65_536

    # Drops from `cache` what `tree` takes the place of.
    def self.make_room(cache, tree)
      cache.shift if cache.length >= ENTRIES && !cache.key?(tree)
      return unless (left = tree[:sql_bytes])
      cache.keys.reverse_each { |held| cache.delete(held) if held[:sql_bytes] && !held.equal?(tree) && (left += held[:sql_bytes]) > LONG_BYTES }
    end
  end
end
