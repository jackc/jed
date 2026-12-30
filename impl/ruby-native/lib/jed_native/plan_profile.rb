# frozen_string_literal: true

module JedNative
  # What a run of a plan did at each of its rendered steps (explain.md §3). A
  # step is the `site` of its EXPLAIN line. While a block runs, every charge
  # goes to its current step; the inclusive costs EXPLAIN shows are summed from
  # those when the lines are measured.
  class PlanProfile
    # Rows into and out of a step; a count that was not observed is -1.
    # `hashed` is false for a hash join that never built its table.
    Observation = Struct.new(:input, :output, :loops, :probes, :hashed)
    Measurement = Struct.new(:cost, :actual_rows, :input_rows, :rows_removed, :loops, :hash_build_rows, :hash_probe_rows)
    Snapshot = Struct.new(:own, :observations)

    # `clock` answers the units charged so far.
    def initialize(&clock)
      @clock = clock
      # Steps a run paid for as they came, and steps whose whole cost,
      # including what runs under them, was measured at once.
      @own = Hash.new(0)
      @inclusive = {}
      @observations = {}
      @ran = {}
      @blocks = []
    end

    # Starts a plan. False when it has run before: only the first run of a body
    # is reported (explain.md §3 "repeated executions").
    def enter(plan)
      return false if @ran.key?(plan.object_id)
      @ran[plan.object_id] = true
      @blocks << [@plan, @site, @mark]
      @plan, @mark = plan, @clock.call
      @site = root(plan)
      return true unless plan.is_a?(QueryPlan::SelectPlan)
      output(:result, 1) if plan.relations.empty?
      plan.relations.each_index do |index|
        @observations[site(:scan, index)] = Observation.new(0, 0, 0, -1, true) if plan.relations[index].lateral || plan.physical.probes[index]
      end
      output(:sort, plan.physical.top_k || -1) if plan.sorted?
      read_nothing(plan) if plan.contradiction?
      true
    end

    def ran?(plan) = @ran.key?(plan.object_id)

    # Charges what the block runs, before any plan it belongs to starts, to the
    # Filter of `block` and to the outermost step of `plan`, a plan around it.
    def prepay(block, plan)
      before = @clock.call
      yield
      units = @clock.call - before
      @own[[block.object_id, :filter, 0]] += units if block
      @own[root(plan)] += units unless plan.nil? || plan.equal?(block)
    end

    # Leaves out what is charged while the block runs, such as by another
    # cursor of the session between two rows of this one.
    def suspend
      before = @clock.call
      yield
    ensure
      skipped = @clock.call - before
      @mark += skipped if @mark
      @blocks.each { |block| block[2] += skipped if block[2] }
    end

    # Ends the plan entered last, which returned `rows` rows.
    def leave(rows)
      output(:limit, rows) if (@plan.is_a?(QueryPlan::SelectPlan) || @plan.is_a?(QueryPlan::SetPlan)) && (@plan.limit || @plan.offset)
      output(:values, rows) if @plan.is_a?(QueryPlan::ValuesPlan)
      settle
      # The step around this plan pays for all of it.
      @plan, @site, @mark = @blocks.pop
    end

    # Charges from here on belong to this step of the current plan.
    def at(stage, index = 0)
      settle
      @site = site(stage, index)
    end

    # Charges from here on belong to the outermost step.
    def at_root
      settle
      @site = root(@plan)
    end

    # Ends the scan of a write's target.
    def leave_target(read, matched)
      scan(0, read, read)
      output(:filter, matched) if @plan.filter
      leave(0)
    end

    # Runs on under another plan of a chain that is pulled as one.
    def focus(plan)
      settle
      @ran[plan.object_id] = true
      @plan, @site = plan, root(plan)
    end

    # Charges the only relation of `reader` for all of the plan it reads.
    def nest(plan, reader)
      settle
      @own[[reader.object_id, :scan, 0]] += @own.sum { |site, units| site.first == plan.object_id ? units : 0 }
    end

    # Hands `units` charged to one step to another, for charges that cover both.
    def move(units, from, to)
      settle
      @own[site(*from)] -= units
      @own[site(*to)] += units
    end

    # One read of relation `index`.
    def scan(index, input, output)
      seen = (@observations[site(:scan, index)] ||= Observation.new(0, 0, 0, -1, true))
      seen.loops += 1
      seen.input += input
      seen.output += output
    end

    def output(stage, rows, index = 0)
      @observations[site(stage, index)] = Observation.new(-1, rows, 1, -1, true)
    end

    # A join that ended before it probed its whole left input.
    def probed(index, rows, hashed)
      seen = @observations[site(:join, index)]
      seen.probes, seen.hashed = rows, hashed
    end

    # A step with its whole cost, for work outside a query plan. Counts of nil
    # were not observed.
    def record(owner, stage, cost, input: nil, output: nil, index: 0)
      key = [owner.object_id, stage, index]
      @ran[owner.object_id] = true
      @inclusive[key] = (@inclusive[key] || 0) + cost
      @observations[key] = Observation.new(input || -1, output || -1, 1, -1, true)
    end

    # What a discarded attempt recorded goes with it.
    def snapshot
      settle
      Snapshot.new(@own.dup, @observations.transform_values(&:dup))
    end

    def restore(snapshot)
      @own, @observations = snapshot.own, snapshot.observations
      @own.default = 0
      @mark = @clock.call
    end

    # The measurements of a plan's lines, whose root returned `delivered` rows
    # for `total` units.
    def measure(lines, total, delivered)
      nodes = lines.map { |line| observed(line) }
      inclusive_costs(lines).each_with_index { |cost, index| nodes[index].cost = cost }
      nodes.first.cost = total
      count_rows(lines, nodes, delivered)
      each_definition_step(lines) { |index| nodes[index] = Measurement.new(0, -1, -1, -1, -1, -1, -1) }
      nodes
    end

    private

    # A contradiction is decided without a row, so each count below its filter
    # is a measured zero. A lateral relation has no left row to run for.
    def read_nothing(plan)
      plan.relations.each_with_index do |relation, index|
        @observations[site(:scan, index)] = Observation.new(0, 0, relation.lateral || plan.physical.probes[index] ? 0 : 1, -1, true)
      end
      plan.joins.each_index do |index|
        output(:join, 0, index)
        probed(index, 0, false)
      end
      output(:filter, 0)
    end

    def settle
      now = @clock.call
      @own[@site] += now - @mark
      @mark = now
    end

    def site(stage, index = 0) = [@plan.object_id, stage, index]

    # The outermost step of a plan, which owns its projection and result rows.
    def root(plan)
      case plan
      when QueryPlan::SelectPlan then [plan.object_id, *select_root(plan)]
      when QueryPlan::SetPlan then [plan.object_id, :combine, 0]
      when QueryPlan::ValuesPlan then [plan.object_id, :values, 0]
      when QueryPlan::TargetScan then [plan.object_id, :scan, 0]
      else [plan.object_id, :with, 0]
      end
    end

    def select_root(plan)
      return [:limit, 0] if plan.limit || plan.offset
      return [:distinct_on, 0] if plan.distinct_on
      return [:sort, 0] if plan.sorted?
      return [:distinct, 0] if plan.distinct
      return [:window, 0] unless plan.windows.empty?
      return [:aggregate, 0] if plan.aggregate
      return [:filter, 0] if plan.residual_filter
      return [:result, 0] if plan.relations.empty?
      plan.relations.length == 1 ? [:scan, 0] : [:join, plan.relations.length - 2]
    end

    def observed(line)
      seen = @observations[line.site]
      node = Measurement.new(0, -1, -1, -1, -1, -1, -1)
      if seen
        node.input_rows, node.actual_rows, node.loops = seen.input, seen.output, seen.loops
        if line.node == 'Hash Join'
          node.hash_probe_rows = seen.probes
          node.hash_build_rows = 0 unless seen.hashed
        end
      end
      node.loops = 1 if node.loops.negative? && @ran.key?(line.site.first)
      node
    end

    # A step's own charges and those of the steps of the same plan below it. A
    # nested plan's are already among its wrapper's.
    def inclusive_costs(lines)
      costs = Array.new(lines.length, 0)
      (lines.length - 1).downto(0) do |index|
        line = lines[index]
        if (whole = @inclusive[line.site])
          costs[index] = whole
          next
        end
        costs[index] = @own.fetch(line.site, 0)
        each_child(lines, index) { |child| costs[index] += costs[child] if lines[child].site.first == line.site.first }
      end
      costs
    end

    # The steps shown below an inlined common table. They describe its body;
    # what the body did is reported where it is read.
    def each_definition_step(lines)
      definition = nil
      lines.each_with_index do |line, index|
        definition = nil if definition && line.depth <= definition
        yield index if definition
        definition ||= line.depth if line.site[1] == :common_table && line.detail.start_with?('inlined')
      end
    end

    def each_child(lines, index)
      depth = lines[index].depth
      (index + 1...lines.length).each do |child|
        break if lines[child].depth <= depth
        yield child if lines[child].depth == depth + 1
      end
    end

    JOINS = ['Hash Join', 'Nested Loop', 'Union', 'Intersect', 'Except'].freeze
    STAGES = %w[Filter Aggregate Sort Distinct Window Limit].freeze
    REJECTING = /\A(Filter\z|Scan |CTE Scan |Catalog Scan |SRF |Subquery)/

    # Counts a step shares with the steps below it (explain.md §3.1).
    def count_rows(lines, nodes, delivered)
      nodes.first.actual_rows = delivered
      (nodes.length - 1).downto(0) do |index|
        node, name = nodes[index], lines[index].node
        children = []
        each_child(lines, index) { |child| children << nodes[child] }
        if children.length == 2 && JOINS.include?(name) then count_join(node, name, *children)
        elsif children.any? && STAGES.include?(name) then count_stage(node, name, children.first.actual_rows, index.zero?)
        elsif name == 'WITH'
          node.input_rows = children.last.actual_rows
          node.actual_rows = node.input_rows if node.actual_rows.negative?
        end
        node.loops = 1 if node.loops.negative? && (node.actual_rows >= 0 || node.input_rows >= 0)
        node.rows_removed = node.input_rows - node.actual_rows if node.input_rows >= 0 && node.actual_rows >= 0 && REJECTING.match?(name)
      end
    end

    def count_join(node, name, left, right)
      node.input_rows = left.actual_rows + right.actual_rows if left.actual_rows >= 0 && right.actual_rows >= 0
      return unless name == 'Hash Join'
      node.hash_build_rows = right.actual_rows if node.hash_build_rows.negative?
      node.hash_probe_rows = left.actual_rows if node.hash_probe_rows.negative?
    end

    # A window passes every row on, and so does a sort without a limit.
    def count_stage(node, name, input, root)
      node.input_rows = input
      return unless %w[Window Sort].include?(name)
      node.actual_rows = node.actual_rows.negative? ? input : root || name == 'Window' ? node.actual_rows : [node.actual_rows, input].min
    end
  end
end
