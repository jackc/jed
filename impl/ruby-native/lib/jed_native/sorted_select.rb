# frozen_string_literal: true

require_relative 'gist_nearest'

module JedNative
  # A single-relation sort owns source rows. An ordinary LIMIT keeps a max
  # heap; collated ordering selects survivors before decorating retained rows.
  module SortedSelect
    private

    public

    def sort_heap_up(rows, index, compare)
      while index.positive?
        parent = (index - 1) / 2
        break unless compare.call(rows[index], rows[parent]).positive?
        rows[index], rows[parent] = rows[parent], rows[index]
        index = parent
      end
    end

    def sort_heap_down(rows, index, compare)
      loop do
        child = index * 2 + 1
        break if child >= rows.length
        child += 1 if child + 1 < rows.length && compare.call(rows[child + 1], rows[child]).positive?
        break unless compare.call(rows[child], rows[index]).positive?
        rows[index], rows[child] = rows[child], rows[index]
        index = child
      end
    end
  end
  Engine.prepend(SortedSelect)
end
