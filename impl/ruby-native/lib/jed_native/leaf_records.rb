# frozen_string_literal: true

module JedNative
  # The plan of one leaf record: its key, its values in storage form, and how each value is stored.
  # `forms[i]` is :inline, :inline_comp, :external or :external_comp, `comps[i]` the block of a
  # compressed value, and `size` the bytes format.md counts for the record.
  class LeafRecord
    # The forms and blocks of a record whose values are all plain inline, by column count.
    INLINE_FORMS = Array.new(65) { |count| Array.new(count, :inline).freeze }.freeze
    NO_BLOCKS = Array.new(65) { |count| Array.new(count).freeze }.freeze

    def self.inline_forms(count) = INLINE_FORMS[count] || Array.new(count, :inline).freeze
    def self.no_blocks(count) = NO_BLOCKS[count] || Array.new(count).freeze

    attr_reader :key, :row, :table, :forms, :comps, :size, :pointer_tag
    # Column => [record, its column there] of the resident records whose overflow chains this one keeps.
    attr_accessor :carried

    def initialize(key, row, table, forms, comps, size, pointer_tag = 0)
      @key, @row, @table, @forms, @comps, @size, @pointer_tag = key, row, table, forms, comps, size, pointer_tag
      @carried = @slots = nil
    end

    # Whether every value is plain inline.
    def inline? = forms.equal?(LeafRecord.inline_forms(forms.length)) || forms.all?(:inline)

    # Each column's value as its leaf region needs it (LeafEncoder#leaf_slots).
    def slots(codec, shape) = @slots ||= codec.leaf_slots(self, shape)
  end

  # A record read from its page. It keeps the decoded page, not its number, since a commit may give the
  # page to another node. Most edits of its leaf need only its slots, so its row is read when asked for.
  class PagedRecord < LeafRecord
    def initialize(leaf, data, slot, table, size, slots, inline, pointer_tag)
      @leaf, @data, @slot, @table, @size, @slots, @inline, @pointer_tag = leaf, data, slot, table, size, slots, inline, pointer_tag
      @carried = nil
      row unless inline
    end

    def key = @data[:keys][@slot]
    def row = @row ||= @leaf.stored_row(@data[:regions], @slot)
    def inline? = @inline

    def forms
      @forms ||= @inline ? LeafRecord.inline_forms(@leaf.columns.length) : row.map { |value| value.is_a?(StoredValue) ? value.form : :inline }
    end

    def comps
      @comps ||= @inline ? LeafRecord.no_blocks(@leaf.columns.length) : row.map { |value| value.is_a?(StoredValue) ? value.compressed_block : nil }
    end
  end
end
