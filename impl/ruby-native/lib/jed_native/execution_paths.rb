# frozen_string_literal: true

module JedNative
  # One physical path an execution took (api.md "Native execution paths"). A
  # count that is not known is -1.
  ExecutionPath = Struct.new(:path, :calls, :rows, :materialized_rows, :decoded_bytes)

  # The paths of one cursor's execution, by label in first-use order. What runs
  # never reads them. Every consumer here evaluates one row at a time, compiled
  # or not, so it reports the `row` label of its stage.
  class PathCapture
    MAXIMUM = (1 << 63) - 1
    LABELS = %w[
      scan/point scan/range scan/index scan/covering scan/stream scan/row
      filter/row project/row aggregate/row group/row
      join/hash join/index join/nested join/aggregate
      sort/top-k sort/full fallback/aggregate fallback/group
    ].to_h { |label| [label, true] }.freeze

    def initialize
      @entries = {}
    end

    # One visit. `decoded` stays unknown: a stored value is decoded where it is
    # first read, which can be in any stage.
    def add(path, rows = -1, materialized = -1)
      LABELS.fetch(path)
      entry = @entries[path]
      return @entries[path] = ExecutionPath.new(path, 1, rows, materialized, -1) unless entry
      entry.calls = sum(entry.calls, 1)
      entry.rows = sum(entry.rows, rows)
      entry.materialized_rows = sum(entry.materialized_rows, materialized)
    end

    def filter(rows) = add('filter/row', rows, 0)
    def project(rows) = add('project/row', rows, rows)
    def sort(keep, rows) = add(keep ? 'sort/top-k' : 'sort/full', rows)
    def aggregate(plan, rows) = add(plan.group_keys.empty? ? 'aggregate/row' : 'group/row', rows)
    def fallback(plan)
      add(if !plan.aggregate then 'fallback/project'
          elsif plan.group_keys.empty? then 'fallback/aggregate'
          else 'fallback/group'
          end)
    end

    # Yields a meter for one read, which ends with the block however it ends.
    # Its rows are those of `table`, or new ones when there is none.
    def scan(path, table)
      count = 0
      yield -> { count += 1 }
    ensure
      add(path, count, table ? PathCapture.built(table) : count)
    end

    # The rows that a read of a table's own rows makes: none of a resident one.
    # A paged one makes them for the leaves it does not hold.
    def self.built(table) = table[:rows].is_a?(PagedRows) ? -1 : 0

    def entries = @entries.each_value.map(&:dup)

    private

    def sum(left, right) = left.negative? || right.negative? ? -1 : [left + right, MAXIMUM].min
  end
end
