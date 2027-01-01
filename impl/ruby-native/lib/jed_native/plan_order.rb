# frozen_string_literal: true

module JedNative
  # Orders and answers an access path gives without further work: storage-key
  # and index order, index endpoints, and aggregates an index answers alone.
  module PlanOrder
    # nil, :forward or :reverse. A reverse walk needs the whole key, or rows
    # with equal prefixes would come out in reverse storage order.
    def primary_order(table, order)
      keys = table.primary_key
      return nil if keys.empty?

      reverse = order.first.descending
      return nil if reverse && order.length < keys.length

      matched = order.zip(keys).take_while { |_, key| key }.all? do |slot, key|
        slot.descending == reverse && slot.slot == table.offset + key && order_collation?(table, key, slot)
      end
      return nil unless matched

      reverse ? :reverse : :forward
    end

    def order_collation?(table, column, slot)
      name = key_collation(table, column)
      name != :none && name == slot.collation.to_s
    end

    # The indexes whose entries come in the order asked for. Leading integer
    # columns an equality in `filter` fixes are passed over when `bound_prefix`.
    def index_orders(table, order, filter, bound_prefix:)
      return [] if table.primary_key.empty? || table.primary_key.any? { |column| codec.fixed_width(table.column_type(column)).nil? }

      terms = conjuncts(filter && localize(filter, table))
      secondary_indexes(table).filter_map do |name, metadata|
        next if metadata[:predicate] && (terms.empty? || !implied?(metadata[:predicate], terms))

        columns = index_columns(metadata)
        next unless columns

        skip = bound_prefix ? fixed_prefix(table, name, metadata, columns, order, terms) : 0
        reverse = index_direction(table, metadata, columns, order, skip)
        QueryPlan::IndexOrder.new(name, reverse, false) unless reverse.nil?
      end
    end

    def fixed_prefix(table, name, metadata, columns, order, terms)
      return 0 if terms.empty? || columns.length < 2 || order.first.slot == table.offset + columns.first

      bound = secondary_access(table, name, metadata, terms)
      return 0 unless bound

      skip = 0
      while skip < bound.equalities.length && skip + 1 < columns.length && table.offset + columns[skip] != order.first.slot && integer_type?(table.column_type(columns[skip]))
        skip += 1
      end
      skip
    end

    # false for entry order, true for its reverse, nil when neither fits. After
    # the index's columns only storage-key columns may follow, ascending.
    def index_direction(table, metadata, columns, order, skip)
      columns = columns.drop(skip)
      primary = table.primary_key
      return nil if order.length < columns.length || order.length - columns.length > primary.length

      descending, nulls_first = metadata[:orders][skip]
      first = order.first
      reverse = first.descending != !!descending
      return nil if (first.nulls_first != !!nulls_first) != reverse

      columns.each_with_index do |column, index|
        descending, nulls_first = metadata[:orders][index + skip]
        slot = order[index]
        return nil if slot.descending != (!!descending != reverse) || slot.nulls_first != (!!nulls_first != reverse)
        return nil if slot.slot != table.offset + column || !order_collation?(table, column, slot)
      end
      order.drop(columns.length).each_with_index do |slot, index|
        return nil if slot.descending || slot.slot != table.offset + primary[index] || !order_collation?(table, primary[index], slot)
      end
      reverse
    end

    # Aggregates ----------------------------------------------------------

    def count_star?(call) = call.value == 'count' && (call.args.empty? || call.args.first.kind == :star)

    def modified_aggregate?(call)
      extra = call.extra.is_a?(Hash) ? call.extra : {}
      extra[:distinct] || extra[:filter_expr] || extra[:host_aggregate] || !(extra[:aggregate_order] || []).empty?
    end

    def ungrouped?(plan)
      plan.aggregate && plan.group_keys.empty? && plan.group_sets.length == 1
    end

    # min(c) or max(c) at an end of an index on (c), or on (k, c) under k = x.
    def endpoint_access(plan, table)
      return nil unless ungrouped?(plan) && plan.aggregates.length == 1

      call = plan.aggregates.first
      return nil if !%w[min max].include?(call.value) || modified_aggregate?(call) || shape(call.args.first).kind != :column

      filter = plan.filter
      return nil if filter && !(shape(filter).kind == :compare && shape(filter).op == '=')

      secondary_indexes(table).each do |name, metadata|
        next if metadata[:predicate]

        columns = index_columns(metadata)
        next unless columns && columns.length == (filter ? 2 : 1) && table.offset + columns.last == call.args.first.value
        next unless columns.all? { |column| integer_type?(table.column_type(column)) }

        access = if filter
          secondary_access(table, name, metadata, conjuncts(localize(filter, table)))
        else
          PlanAccess.new(:secondary, name: name, key_count: 1, unique: unique_index?(metadata))
        end
        next if access.nil? || filter && (access.equalities.length != 1 || access.range)

        access.endpoint = (call.value == 'max') != !!metadata[:orders][columns.length - 1][0] ? :reverse : :forward
        return access
      end
      nil
    end

    # The index bound answers every conjunct, so counting its entries, or
    # folding one integer column, needs no filter.
    def exact_aggregate(plan, table, access)
      return nil unless ungrouped?(plan) && plan.windows.empty? && !plan.distinct && plan.distinct_on.nil? && plan.groupings.empty?
      return nil if plan.aggregates.empty? || plan.filter.nil? || access.partial

      column = folded_column(plan, table)
      return nil if column == :none

      keys = access.equalities + [access.range].compact
      columns = index_columns(table.stored[:native_secondary_metadata][access.name])
      return nil unless columns && keys.map(&:column).uniq.length == keys.length

      exact = keys.all? do |key|
        integer_type?(key.type) || column && key.type == 'text' && [nil, 'C'].include?(table.columns[key.column][:collation])
      end
      return nil unless exact && access.terms.length == conjuncts(plan.filter).length

      access.dup.tap do |exact_access|
        exact_access.count_only = column.nil?
        exact_access.fold_column = column
        exact_access.covered = !column.nil? && integer_cover(table, access.name, plan.touched.first)
      end
    end

    # The one integer column the aggregates read, nil when they read none, or
    # :none when an index cannot answer them.
    def folded_column(plan, table)
      folded = nil
      plan.aggregates.each do |call|
        return :none if modified_aggregate?(call)
        next if count_star?(call)
        return :none unless %w[min max count sum].include?(call.value) && (argument = shape(call.args.first)).kind == :column

        column = argument.value
        return :none unless table.local(column) && integer_type?(table.column_type(table.local(column)))
        return :none if folded && folded != table.local(column)

        folded = table.local(column)
      end
      folded
    end

    # Streaming -----------------------------------------------------------

    def single_table?(plan) = plan.relations.length == 1 && plan.joins.empty? && plan.relations.first.base?

    def calls_host_function?(plan)
      [plan.filter, *plan.projections].compact.any? do |expression|
        @engine.send(:expression_nodes, expression).any? { |node| %i[host_call host_cast].include?(node.kind) && !node.value.engine_kernel? }
      end
    end

    # Rows leave the scan one at a time, so a LIMIT stops it.
    def streaming_scan?(plan)
      return false if !single_table?(plan) || plan.aggregate || !plan.windows.empty?

      access = plan.physical.accesses.first
      if plan.order.empty?
        return !plan.distinct if plan.limit

        return !plan.distinct && plan.distinct_on.nil? && plan.projections.any? { |expression| @engine.uncollated(expression).kind != :column } && !calls_host_function?(plan)
      end
      return access.nil? || access.full? || !access.index? if plan.physical.primary_order

      index_order = plan.physical.index_order
      !index_order.nil? && !access.nil? && access.index? && access.name == index_order.name
    end

    # Every window is computed from the rows before it, in storage-key order.
    def streaming_windows?(plan)
      return false if plan.windows.empty? || plan.aggregate || plan.distinct || plan.limit.nil? || plan.physical.primary_order.nil? || !single_table?(plan)
      return false unless [:full, :primary].include?((plan.physical.accesses.first || PlanAccess::FULL).kind) && plan.window_keys.empty? && plan.order_expressions.empty?

      table = base_table(plan.relations.first)
      plan.windows.all? { |window| prefix_window?(plan, window, table) }
    end

    def prefix_window?(plan, window, table)
      return false if !window.partition.empty? || window.order.empty? || primary_order(table, window.order) != plan.physical.primary_order

      # A host window function may read any row of its partition (window.md §5.2a).
      return false if window.call.extra.is_a?(Hash) && window.call.extra[:host_window]

      name = window.call.value
      return true if %w[row_number rank dense_rank].include?(name)

      if name == 'lag'
        offset = window.arguments[1]
        return offset.nil? || shape(offset).kind == :null || shape(offset).kind == :const && offset.value.is_a?(Integer) && offset.value >= 0
      end
      return false if %w[lead ntile percent_rank cume_dist].include?(name)

      backward_frame?(window.frame, window.order.length >= table.primary_key.length)
    end

    def backward_frame?(frame, unique)
      return unique unless frame

      return frame[:mode] == :rows || unique if frame[:end][:kind] == :current_row

      frame[:end][:direction] == :preceding
    end
  end
end
