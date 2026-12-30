# frozen_string_literal: true

module JedNative
  # Reads the target rows of UPDATE, DELETE and MERGE by their planned access.
  # A write pays for its whole gather before it visits a row, and always reads
  # the stored row, even where an index covers the columns it needs.
  module PlanTargets
    # The rows of a key-bound source that this statement has run, or nil.
    def source_rows(expression)
      return unless @subquery_hoists && expression.kind == :query_membership && key_bound_source?(expression)

      @subquery_hoists[expression.value]&.[](subquery_cte_scope(expression.value))&.rows
    end

    private

    def plan_merge_targets(prepared)
      planner = QueryPlanner.new(self, @params)
      with_planner(planner) { planner.plan_merge_loop(prepared) }
    end

    def plan_write_target(statement, stored) = QueryPlanner.new(self, @params).plan_target(statement, stored)

    # The candidate rows in access order. The gather is paid here; reading each
    # row and testing the predicate are the caller's.
    def target_rows(target)
      return [] if target.contradiction

      stored, access = target.table.stored, target.access
      columns = target.touched.each_index.select { |column| target.touched[column] }
      case access.kind
      when :full, :primary, :primary_interval
        ranges = primary_ranges(stored, access)
        debit(ranges.sum { |range| primary_range_units(stored, range, columns) })
        Enumerator.new { |rows| ranges.each { |range| each_primary_row(stored, range, false) { |row| rows << row } } }
      when :secondary, :secondary_interval
        ranges = index_ranges(stored, access)
        rows = ranges.flat_map { |range| secondary_walk_entries(stored, access.name, range.lower, range.upper, reverse: false).map(&:last) }
        debit(ranges.sum { |range| secondary_page_count(stored, access.name, range.lower, range.upper) } +
              rows.sum { |row| point_fetch_units(stored, row, columns) })
        rows
      else
        enum_for(:each_opclass_row, stored, access, nil, columns, eager: true, reverse: false).to_a
      end
    end
  end
  Engine.include(PlanTargets)
end
