# frozen_string_literal: true

module JedNative
  # Ungrouped and grouped folds that never build their input rows: from the
  # entries of an index, from the elements of a lateral unnest, and from a join
  # to primary keys (cost.md §3).
  module PlanAggregates
    # Index entries that share one row read when they are only counted, and the
    # entries a fold visits between two tests of the ceiling.
    INDEX_ENTRY_BLOCK = 32
    ELEMENT_BLOCK = 64

    # Folds the rows the block yields, whose charges the block pays.
    def fold_whole(plan)
      owners = {} if @query_memory
      open_fold_entry([], owners) if owners
      runs = with_fold_owner(owners && owners[[]]) { plan.aggregates.map { |call| aggregate_run(call, [], charged: false) } }
      with_fold_owner(owners && owners[[]]) { yield runs }
      @plan_run.profile&.at(:aggregate)
      folded_groups(plan, { [] => runs }, owners)
    end

    # Exact index bounds --------------------------------------------------

    def folds_index?(plan)
      access = plan.physical.accesses.first
      return false unless plan.relations.length == 1 && access&.kind == :secondary && (access.count_only || access.fold_column)
      # An end no key can equal widens the range, which then needs the filter.
      slot = index_key_slots(plan.relations.first.stored, access.name)[access.equalities.length]
      (access.range&.terms || []).none? { |term| bound_key(slot, term.op, term.source, nil).nil? && !every_key?(slot, term) }
    end

    def index_groups(plan)
      stored = plan.relations.first.stored
      access = plan.physical.accesses.first
      @plan_run.profile&.at(:scan)
      range = index_ranges(stored, access).first
      unless range
        index_counts(plan, 0, 0)
        return fold_whole(plan) { nil }
      end
      return counted_entries(plan, stored, access, range) if access.count_only
      entry_columns(plan) || fold_entries(plan, stored, access, range)
    end

    # The same fold by column. The range stands for the whole WHERE, which then owes nothing.
    def entry_columns(plan)
      return unless reads_index?(plan) && folds_one_scan?(plan)
      fold = plan.entry_fold ||= plan.unread.tap { |copy| copy.filter = copy.pushdown = nil }
      columnar = column_plan(fold) and staged_columns(fold, columnar, nil)
    end

    # The pages of the walk, paid once it has ended and before the group is finished.
    def charge_index_walk(stored, access, range)
      profile = @plan_run.profile
      profile&.at(:scan)
      debit(secondary_page_count(stored, access.name, range.lower, range.upper))
      profile&.at(:aggregate)
    end

    # The entries an index fold visited. One charge covers `paid` reads and the
    # accumulators they feed.
    def index_counts(plan, entries, paid)
      @paths&.aggregate(plan, entries)
      profile = @plan_run.profile or return
      stream_counts(plan, entries, entries, 0)
      profile.move(paid * plan.aggregates.length, [:scan], [:aggregate])
    end

    def counted_entries(plan, stored, access, range)
      fold_whole(plan) do |runs|
        count = 0
        each_index_key(stored, access.name, range, false) do
          charge(1 + runs.length) if (count % INDEX_ENTRY_BLOCK).zero?
          count += 1
          runs.each { |run| run.take.call([]) }
        end
        @paths&.add('scan/covering', count, 0)
        index_counts(plan, count, (count + INDEX_ENTRY_BLOCK - 1) / INDEX_ENTRY_BLOCK)
        charge_index_walk(stored, access, range)
      end
    end

    def fold_entries(plan, stored, access, range)
      touched = plan.touched.first
      cover = covering_parts(stored, access.name, touched)
      height = stored.dig(:native_primary_metadata, :height) || 1
      unit = 1 + plan.aggregates.length + (cover ? CostSchedule::INDEX_COVER : height * CostSchedule::PAGE_READ + CostSchedule::INDEX_FETCH)
      rows = if cover
               each_index_key(stored, access.name, range, false).lazy.map { |key| covered_row(key, cover, touched.length) }
             else
               secondary_walk_entries(stored, access.name, range.lower, range.upper, reverse: false).lazy.map(&:last)
             end
      profile = @plan_run.profile
      fold_whole(plan) do |runs|
        count = 0
        rows.each do |row|
          guard if (count % INDEX_ENTRY_BLOCK).zero?
          count += 1
          debit(unit)
          profile&.at(:aggregate)
          runs.each { |run| run.take.call(row) }
          profile&.at(:scan)
        end
        @paths&.add(cover ? 'scan/covering' : 'scan/index', count, cover ? count : PathCapture.built(stored))
        index_counts(plan, count, count)
        charge_index_walk(stored, access, range)
      end
    end

    # Array elements ------------------------------------------------------

    # An ungrouped fold over `t CROSS JOIN unnest(t.integers)`.
    def folds_elements?(plan)
      return false unless plan.relations.length == 2 && plan.joins.first.kind == :cross && plan.join_on(0).nil? && plan.filter.nil?
      return false unless plan.windows.empty? && !plan.distinct && plan.distinct_on.nil? && plan.group_sets == [[]] && plan.groupings.empty? && !plan.aggregates.empty?
      table, elements = plan.relations
      return false unless table.base? && plan.physical.relation_order.to_a.first.to_i.zero? && elements.kind == :function && elements.lateral && elements.function.name == 'unnest'
      return false if [0, 1].any? { |index| plan.relation_filter(index) || plan.physical.probes[index] || !(plan.physical.accesses[index] || PlanAccess::FULL).full? }
      argument = elements.function.arguments.first
      return false unless elements.function.arguments.length == 1 && argument.kind == :outer && argument.value[0].zero?
      type = argument.type.to_s
      return false unless type.end_with?('[]') && Types::INTEGER_BITS.key?(type.delete_suffix('[]'))
      plan.aggregates.all? { |call| element_aggregate?(call, elements.offset) }
    end

    def element_aggregate?(call, slot)
      extra = call.extra
      return false if extra[:distinct] || extra[:filter_expr] || extra[:within_group] || extra[:host_aggregate] || !(extra[:aggregate_order] || []).empty?
      argument = call.args.first
      return call.value == 'count' if argument.nil? || argument.kind == :star
      %w[count min max sum avg].include?(call.value) && argument.kind == :column && argument.value == slot
    end

    def unnested_groups(plan)
      table, elements = plan.relations
      stored = table.stored
      column = elements.function.arguments.first.value[1]
      columns = touched_ordinals(plan, 0)
      range = ScanBounds::KeyBound.new
      profile = @plan_run.profile
      profile&.at(:scan)
      charge_primary_range(stored, range, [])
      row = Array.new(plan.input_width)
      visited = produced = 0
      fold_whole(plan) do |runs|
        each_primary_row(stored, range, false, path: 'scan/stream') do |source|
          charge
          large = primary_scan_units(stored, [source], columns).sum
          charge_checked(large) unless large.zero?
          visited += 1
          items = source[column] || []
          produced += items.length
          profile&.at(:aggregate)
          items.each_slice(ELEMENT_BLOCK) do |values|
            charge(values.length * (CostSchedule::GENERATED_ROW + CostSchedule::NESTED_PAIR + runs.length))
            values.each do |value|
              row[elements.offset] = value
              runs.each { |run| run.take.call(row) }
            end
          end
          next unless profile
          profile.at(:scan)
          profile.scan(1, items.length, items.length)
        end
        @paths&.add('join/aggregate', visited)
        next unless profile
        profile.scan(0, visited, visited)
        profile.move(produced * CostSchedule::GENERATED_ROW, [:aggregate], [:scan, 1])
        profile.move(produced * CostSchedule::NESTED_PAIR, [:aggregate], [:join])
        profile.output(:join, produced)
      end
    end
  end
  Engine.include(PlanAggregates)
end
