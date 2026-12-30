# frozen_string_literal: true

module JedNative
  # The hash table is lookup-only: build entries retain input order and probe
  # rows determine output order. Canonical key bytes also define work charges.
  module HashJoins
    # A composite or an enum is no hash key (enum.md §5).
    def hash_join_keyable?(type)
      return false if user_value_type?(type) || %w[record json jsonb jsonpath unknown null].include?(type)
      if type.end_with?('[]')
        element = type.delete_suffix('[]')
        return !element.end_with?('[]') && !Types::RANGES.key?(element) && hash_join_keyable?(element)
      end
      element = Types::RANGES[type]
      !element || hash_join_keyable?(element)
    end

    # Both sides of a hash key encode alike. Uses of one host type can have
    # different storage classes.
    def hash_join_key_pair?(left, right)
      left == right && hash_join_keyable?(left) && key_storage(left) == key_storage(right)
    end

    def key_storage(type)
      type.is_a?(HostTypmodName) ? host_registry.stand_in(String.new(type), type.typmod) : type
    end

    def hash_join_release(table)
      query_memory_release(table[3]) if @query_memory
    end

    # The four-byte blocks of join-key work in one encoded key (cost.md "JOIN").
    def hash_key_blocks(bytes) = bytes > 4 ? (bytes + 3) / 4 : 1

    def hash_join_row_key(row, keys, side, codec)
      unit = side == 1 ? CostSchedule::HASH_BUILD : CostSchedule::HASH_PROBE
      parts = []
      present = true
      keys.each do |key|
        value, type = row[key[side]], key[2]
        if value.nil?
          charge(unit)
          present = false
        else
          body = codec.key_body(type, statistics_value(type, value))
          charge(unit * hash_key_blocks(body.bytesize))
          parts << [body.bytesize].pack('N') << body
        end
      end
      parts.join.b if present
    end

    def hash_join_candidates(table, row)
      keys, codec, buckets = table
      bytes = hash_join_row_key(row, keys, 0, codec)
      return [] unless bytes
      (buckets[statistics_hash(bytes)] || []).filter_map do |candidate, index|
        charge(CostSchedule::HASH_PROBE * hash_key_blocks([bytes.bytesize, candidate.bytesize].min))
        index if bytes == candidate
      end
    end
  end

  Engine.prepend(HashJoins)
end
