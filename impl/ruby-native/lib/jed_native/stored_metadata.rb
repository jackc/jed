# frozen_string_literal: true

module JedNative
  # Answers taken from the stored record of a direct column, whose body stays
  # unread and unchecked (large-values.md §20).
  module StoredMetadata
    NOT_STORED = Object.new.freeze
    LENGTH_BITS = { 'octet_length' => 1, 'bit_length' => 8, 'length' => 1 }.freeze

    private

    # Whether the direct column +argument+ of a scanned row is NULL.
    def stored_null?(argument, row)
      return evaluate(argument, row).nil? unless argument.kind == :column && row.is_a?(LoadedOnDemand)
      row.null_at?(argument.value)
    end

    # What the length function +name+ answers for a direct column of a scanned
    # row, or NOT_STORED.
    def stored_length(name, argument, row)
      return NOT_STORED unless row.is_a?(LoadedOnDemand) && argument.kind == :column && (scale = LENGTH_BITS[name])
      return NOT_STORED unless argument.type == 'bytea' || name != 'length' && %w[text bpchar].include?(argument.type)
      return nil if row.null_at?(argument.value)
      length = row.payload_length(argument.value)
      length ? length * scale : NOT_STORED
    end
  end
  Engine.include(StoredMetadata)
end
