# frozen_string_literal: true

module JedNative
  # Subqueries that a column program tests by looking a value up: `IN` over the rows of an uncorrelated
  # subquery, and an EXISTS that the plan answers from a hash of the inner keys (existence_probes.rb).
  # Each hands the program a Hash of typed values when the first row needs it, and the program adds up
  # what the row lanes would charge. An uncorrelated scalar subquery hands over its one value.
  module ColumnLookups
    # The first position of each value among the rows of a subquery, counted from one.
    Members = Struct.new(:positions, :length, :absent) do
      def absent? = absent
    end

    # The most rows whose positions are kept beside them.
    MEMBERS = 1 << 18
    KEY_TYPES = [*Types::INTEGER_BITS.keys, 'text', 'uuid', 'boolean'].freeze

    module_function

    def node?(expression) = %i[query_membership query_value initplan].include?(expression.kind) || values?(expression)

    # Whether it is a list of values in the statement (value_lists.rb).
    def values?(expression) = expression.kind == :quantified || expression.kind == :binary && expression.value == 'or'

    def members(values)
      positions = {}
      values.each_with_index { |value, index| positions[value] ||= index + 1 unless value.nil? }
      Members.new(positions, values.length, values.include?(nil))
    end

    # Whether equal values of an IN and its rows are equal Ruby objects.
    def membership?(expression)
      data = expression.extra
      return false if data[:correlated] || data[:row_value] || data[:member_cast] || data[:op] != '=' || data[:quantifier] == 'all'
      left, right = expression.args.first.type, data[:field_types].first
      KEY_TYPES.include?(left) && (left == right || [left, right].all? { |type| Types::INTEGER_BITS.key?(type) })
    end

    # The hashed EXISTS nodes of a block over one relation.
    def existence(plan)
      return if plan.relations.length != 1 || plan.physical.existence.empty?
      plan.physical.existence.reject(&:index).to_h { |join| [join.node, join] }.compare_by_identity
    end

    # The bytes of each part of an EXISTS key, nil for text; nil in place of all when a part has a form
    # that is not looked up.
    def key_widths(join, columns)
      return unless join.types.each_with_index.all? { |type, part| KEY_TYPES.include?(type) && columns[join.outer[part]][:type] == type }
      join.types.map { |type| JoinSteps::WIDTHS[type] }
    end

    # The columns of the inner row that an EXISTS compares beside the key.
    def compared(join) = ColumnProgram.columns_read(join.candidate)

    # The rows of an IN as a lookup.
    class Membership
      def initialize(engine, expression)
        @engine, @expression = engine, expression
      end

      # nil when the subquery fails.
      def table
        @members ||= @engine.query_members(@expression)
        @members&.positions
      end

      def length = @members.length
      def absent? = @members.absent?
      def probed(_count) = nil
    end

    # The values that a statement lists: IN over constants and parameters, and = ANY of an array.
    ListedValues = Struct.new(:members) do
      def table = members.positions
      def length = members.length
      def absent? = members.absent?
      def probed(_count) = nil
    end

    # The value of a scalar subquery.
    class Scalar
      def initialize(engine, expression)
        @engine, @expression = engine, expression
      end

      # nil when the subquery fails.
      def table = @ran ||= @engine.scalar_known(@expression)

      def value = ColumnForms.raw(@expression.type, @ran.first)

      # The same as the evaluator has it.
      def whole = @ran.first

      # What a decimal of scale `scale` is compared by: the Integer that twice its coefficient compares
      # with as the values do, the largest magnitude of a coefficient that has no more digit groups than
      # this value at their common scale, those groups less one, and the factor to that scale.
      def bounds(scale)
        value = @ran.first or return
        common = [scale, value.scale].max
        factor, coefficient = 10**(common - scale), value.coefficient * 10**(common - value.scale)
        # A zero counts the digits it is widened by.
        widened = [common - scale, value.zero? ? common - value.scale : 0].max
        groups = [ColumnProgram.groups(coefficient.abs), ScalarWork.digit_groups(widened)].max
        whole, rest = coefficient.divmod(factor)
        [whole * 2 + (rest.zero? ? 0 : 1), (10**(ColumnProgram::GROUP_DIGITS * groups) - 1) / factor, groups - 1, factor]
      end

      def probed(_count) = nil
    end
  end

  module ColumnLookupTables
    # The lookup behind a node of a column program, or nil when the row lanes have to test it: storage of
    # their own is accounted for, and a subquery that has not run yet must see what the rows before it
    # have spent.
    def column_lookup(expression)
      if ColumnLookups.values?(expression)
        members = value_members(expression)
        return members && ColumnLookups::ListedValues.new(members)
      end
      return @plan_run.existence[expression] if expression.kind == :query_value
      # A run that is given up takes back what its subqueries did, which has to be all in the meter.
      return unless repeatable_body?(expression)
      return if (cost_limited? || @query_memory) && !subquery_ran?(expression)
      expression.kind == :initplan ? ColumnLookups::Scalar.new(self, expression) : ColumnLookups::Membership.new(self, expression)
    end

    def repeatable_body?(expression) = %i[nothing pattern].include?(expression.extra[:body_leaves])

    def subquery_ran?(expression)
      kept = expression.kind == :initplan ? @initplan_values : @subquery_hoists
      !!kept&.[](expression.value)&.key?(subquery_cte_scope(expression.value))
    end

    # Rows that may be asked for the subqueries of a filter.
    FIRST_ROWS = 1024

    # Under a limit, runs the subqueries of a filter for the first of `rows` that ask for them, as the row lanes
    # would, since what they may spend and hold depends on what the block has spent and holds by then.
    # That is `units` and `bytes`, of which rows of `input` that fail give theirs back. Only what the subqueries
    # spent stays paid.
    def run_first_subqueries(filter, subqueries, rows, units, bytes, input = nil)
      tested = 0
      attempt, spent = meter_mark, @underway.hoisted_spent || 0
      if @query_memory && bytes.positive?
        owner = query_memory_owner
        query_memory_add(owner, bytes)
      end
      charge(units) if units.positive?
      ran = rows.each do |row|
        passed = evaluate(filter, row) == true
        break true if subqueries.all? { |subquery| subquery_ran?(subquery) }
        # A row that fails leaves nothing behind, while one that passes may be held.
        break if passed && @query_memory || (tested += 1) == FIRST_ROWS
        query_memory_release(owner, input.given_back(row)) if owner && input
      end
      unpay(attempt, spent)
      query_memory_release(owner) if owner
      ran == true || discard_column_run(attempt)
    rescue Error => error
      # What the rows before this one paid is not counted here, so the row lanes tell where a limit is reached.
      raise if FoldLane::ENDING_STATES.include?(error.sqlstate) && tested.zero?
      discard_column_run(attempt)
    end

    # Under a memory limit the rows of a buffer that fail before a subquery is asked for are gone by then. So the
    # evaluator tests the first rows of `held` for good, till the subqueries have run. False where a row passes
    # before that, which is left to be tested again.
    def first_rows_settled?(filter, subqueries, held)
      held.drop_while do |row|
        next false if subqueries.all? { |subquery| subquery_ran?(subquery) }
        attempt, spent = meter_mark, @underway.hoisted_spent || 0
        next true if evaluate(filter, row) != true
        unpay(attempt, spent)
        false
      end
      subqueries.all? { |subquery| subquery_ran?(subquery) }
    end

    # Takes back what was paid since `attempt`, except by subqueries.
    def unpay(attempt, hoisted)
      own = @cost - attempt.cost - (@underway.hoisted_spent || 0) + hoisted
      @cost -= own
      @session_cost.total -= own
      rewind_values(attempt.values)
    end

    # The subqueries in the filter of a plan over one table that have yet to run.
    def waiting_subqueries(plan, columnar)
      return [] unless plan.relations.length == 1 && plan.residual_filter && plan.physical.existence.empty?
      subqueries_to_run(columnar)
    end

    def subqueries_to_run(columnar)
      columnar.layout(false).inputs.select do |input|
        %i[initplan query_membership].include?(input.kind) && repeatable_body?(input) && !subquery_ran?(input)
      end
    end

    # The value of an uncorrelated scalar subquery in an Array, or nil when it fails.
    def scalar_known(expression)
      attempt = meter_mark
      [initplan_value(expression)]
    rescue Error => error
      raise if FoldLane::ENDING_STATES.include?(error.sqlstate)
      meter_rewind(attempt)
      nil
    end

    # The positions of the values of an uncorrelated subquery, or nil when it fails or has too many rows.
    def query_members(expression)
      attempt = meter_mark
      rows = hoisted_query(expression.value, expression.extra[:native_subplan]).rows
      member_positions(expression, rows, least: 0)
    rescue Error => error
      raise if FoldLane::ENDING_STATES.include?(error.sqlstate)
      meter_rewind(attempt)
      nil
    end

    # Finds a value among rows of one column, counted from one.
    ListedPositions = Struct.new(:rows) do
      def [](value)
        index, count = 0, rows.length
        index += 1 while index < count && rows[index][0] != value
        index + 1 if index < count
      end
    end

    # Fewer rows than this are compared one by one.
    LEAST_MEMBERS = 8

    # The positions of the values of a one-column source, kept as long as its rows are. They are an extra
    # that no memory limit accounts for, so under one they are made only where they would still find room.
    # Otherwise the rows themselves are searched.
    def member_positions(expression, rows, least: LEAST_MEMBERS)
      return if rows.length < least || rows.length > ColumnLookups::MEMBERS || !ColumnLookups.membership?(expression) || labeled_collations?
      known = (@underway.member_positions ||= {}.compare_by_identity)[rows]
      return known if known
      if @query_memory && !query_memory_room?(rows.length * LoopKeys::ENTRY)
        return @underway.member_positions[rows] = ColumnLookups::Members.new(ListedPositions.new(rows), rows.length, rows.any? { |row| row[0].nil? })
      end
      @underway.member_positions[rows] = ColumnLookups.members(rows.map(&:first))
    end

    # What the block makes of the rows that pass an EXISTS body's own conditions, by their typed keys, or nil
    # with nothing charged when they have to be read by row.
    def existence_table(join)
      attempt = meter_mark
      stored = join.body.relations.first.stored
      columns = stored[:columns]
      if join.local
        join.scan ||= ColumnScans::ScanPlan.new(self, columns, join.local)
        return if join.scan.layout(false).nil?
      end
      keys = join.inner.each_with_index.map { |slot, part| JoinSteps::KeyColumn.new(join.outer[part], slot, JoinSteps::WIDTHS[join.types[part]]) }
      purse = JoinSteps::Purse.new(self)
      table = catch(JoinFrames::DECLINED) do
        locally do
          side = gathered_side(touched_ordinals(join.body, 0), columns) do |&take|
            each_scanned_part(stored, [ScanBounds::KeyBound.new], touched_ordinals(join.body, 0), join.scan, purse, &take)
          end
          built = JoinSteps::KeyTable.new(side, keys, join.inner)
          purse.pay(built.blocks * CostSchedule::HASH_BUILD)
          yield built
        end
      rescue Error => error
        # Under a memory limit the row lanes find out which limit comes first.
        raise if @query_memory ? error.sqlstate == '57014' : FoldLane::ENDING_STATES.include?(error.sqlstate)
      end
      return table if table
      meter_rewind(attempt)
      nil
    end
  end
  Engine.include(ColumnLookupTables)
end
