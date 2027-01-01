# frozen_string_literal: true

module JedNative
  # Join order for three or more relations (estimator.md §10): dynamic programming
  # over islands of freely ordered base tables up to JOIN_DP_LIMIT relations,
  # and a greedy walk from two starts above it.
  module PlanJoinSearch
    # `on` is the ON clause a probe reads its bound from, -1 for WHERE.
    JoinAccess = Struct.new(:access, :probe, :on)
    SearchStep = Struct.new(:algorithm, :on, :hash_keys)

    class SearchState
      attr_reader :order, :accesses, :steps
      attr_accessor :estimate, :ordered

      def initialize(order, accesses, steps, ordered: false)
        @order = order
        @accesses = accesses
        @steps = steps
        @ordered = ordered
      end

      def extend(relation, access, step)
        SearchState.new(@order + [relation], @accesses + [access], @steps + [step], ordered: @ordered)
      end

      def cost = @cost ||= @estimate.cost
      def rows = @estimate.rows
      def logical = @estimate.logical

      # Ties: join order, then each access, then each step.
      def <=>(other)
        compared = @order <=> other.order
        return compared unless compared.zero?

        @accesses.each_with_index do |access, index|
          prior = other.accesses[index]
          compared = access.access.rank <=> prior.access.rank
          compared = access.on <=> prior.on if compared.zero? && access.probe && prior.probe
          return compared unless compared.zero?
        end
        @steps.each_with_index do |step, index|
          prior = other.steps[index]
          compared = PlanSelection::ALGORITHM_RANKS[step.algorithm] <=> PlanSelection::ALGORITHM_RANKS[prior.algorithm]
          return compared unless compared.zero?

          step.on.zip(prior.on).each { |left, right| return left <=> right if right && left != right }
        end
        0
      end

      def cheaper?(other)
        cost == other.cost ? (self <=> other).negative? : cost < other.cost
      end
    end

    # What one island search has already worked out. A probe from WHERE depends
    # only on the joined relations that share a conjunct with the inner one.
    class JoinMemo
      attr_reader :neighbors, :probes, :leaves

      def initialize(neighbors)
        @neighbors = neighbors
        @probes = {}
        @leaves = {}.compare_by_identity
      end
    end

    def select_join_order(plan)
      count = plan.relations.length
      return if count < 3 || plan.joins.length + 1 != count

      segments = join_segments(plan)
      written = plan.physical
      return if segments.none? { |segment| segment.is_a?(Array) } && written.probes.none?

      plan.physical = QueryPlan::Physical.new(count)
      plan.physical.relation_order = (0...count).to_a
      plan.physical.steps = Array.new(count - 1) { QueryPlan::JoinStep.new(-1, [], nil) }
      state = nil
      segments.each do |segment|
        state = if segment.is_a?(Array)
          search_island(plan, state, segment)
        else
          probe = !written.probes[segment].nil?
          append_fixed(plan, state, segment, JoinAccess.new(written.probes[segment] || written.accesses[segment] || PlanAccess::FULL, probe, segment - 1))
        end
        unless state
          plan.physical = written
          return
        end
      end
      install_state(plan, state)
      plan.physical.join_primary_order = state.ordered && join_primary_order?(plan)
    end

    # Runs of inner-joined base tables, which may be joined in any order, and
    # the single relations between them, which may not.
    def join_segments(plan)
      segments = []
      island = []
      close = lambda do
        segments << (island.length == 1 ? island.first : island) unless island.empty?
        island = []
      end
      plan.relations.each_with_index do |relation, index|
        free = movable?(relation) && (index.zero? || %i[inner cross].include?(plan.joins[index - 1].kind))
        close.call unless free
        free ? island << index : segments << index
      end
      close.call
      segments
    end

    def install_state(plan, state)
      count = plan.relations.length
      physical = QueryPlan::Physical.new(count)
      physical.estimates = plan.physical.estimates
      physical.relation_order = state.order + ((0...count).to_a - state.order)
      state.order.each_with_index { |ordinal, position| place_access(physical, ordinal, state.accesses[position]) }
      physical.steps = state.steps.each_with_index.map { |step, index| QueryPlan::JoinStep.new(state.accesses[index + 1].on, step.on, step.hash_keys) }
      plan.physical = physical
    end

    def place_access(physical, ordinal, choice)
      physical.accesses[ordinal] = choice.probe ? nil : choice.access
      physical.probes[ordinal] = choice.probe ? choice.access : nil
    end

    # Prices the state's last step above its already priced prefix.
    def price_state(plan, state, prefix, memo)
      position = state.order.length - 1
      inner, choice = state.order[position], state.accesses[position]
      physical = plan.physical
      place_access(physical, inner, choice)
      if prefix.nil?
        state.estimate = estimate_relation(plan, inner).root
        return state
      end
      state.order.each_with_index { |ordinal, index| physical.relation_order[index] = ordinal }
      step = state.steps.last
      physical.steps[position - 1] = QueryPlan::JoinStep.new(choice.on, step.on, step.hash_keys)
      physical.join_primary_order = false
      leaf = memo ? (memo.leaves[choice.access] ||= {})[inner] ||= estimate_relation(plan, inner).root : estimate_relation(plan, inner).root
      state.estimate = estimate_join_step(plan, position + 1, EstimatedTree.new(prefix.estimate), EstimatedTree.new(leaf)).root
      state
    end

    def initial_state(plan, ordinal, access)
      state = price_state(plan, SearchState.new([ordinal], [JoinAccess.new(access, false, -1)], []), nil, nil)
      state.ordered = driver_ordered?(plan, ordinal, access)
      state
    end

    # Starting from this scan can still give the ORDER BY without a sort.
    def driver_ordered?(plan, driver, access)
      return false if plan.aggregate || !plan.windows.empty? || plan.distinct || plan.order.empty? || !plan.order_expressions.empty? || plan.limit.nil?
      return false unless %i[full primary].include?(access.kind)

      primary_order(base_table(plan.relations[driver]), plan.order) == :forward
    end

    # Dependencies --------------------------------------------------------

    # The relations an expression reads, correlated subqueries included.
    def expression_relations(plan, expression)
      touched = Array.new(plan.input_width, false)
      touch_expression(expression, touched, plan.input_width)
      plan.relations.each_index.select { |index| touched[plan.relations[index].range].include?(true) }
    end

    # The relations each ON clause needs, its own right side among them.
    def join_dependencies(plan)
      plan.joins.each_with_index.map do |join, index|
        join.on ? (expression_relations(plan, join.on) | [index + 1]).sort : []
      end
    end

    # For each relation not yet joined, the ON clauses that joining it completes.
    # A clause over one relation alone waits for the first join.
    def ready_clauses(dependencies, present)
      ready = Array.new(present.length) { [] }
      single = present.count(true) == 1
      dependencies.each_with_index do |needed, index|
        missing = needed.reject { |ordinal| present[ordinal] }
        if missing.length == 1
          ready[missing.first] << index
        elsif missing.empty? && single && !needed.empty?
          present.each_with_index { |joined, ordinal| ready[ordinal] << index unless joined }
        end
      end
      ready
    end

    def join_memo(plan)
      return nil if plan.relations.length > EstimatorData::JOIN_DP_LIMIT

      neighbors = Array.new(plan.relations.length, 0)
      return JoinMemo.new(neighbors) unless plan.filter

      plan.relations.each_with_index do |relation, index|
        next unless relation.base?

        stored = relation.stored
        metadata = (stored[:native_secondary_metadata] || {}).values + (stored[:native_auxiliary_indexes] || {}).values
        neighbors[index] = -1 if metadata.any? { |entry| index_columns(entry).nil? }
      end
      conjuncts(plan.filter).each do |part|
        read = expression_relations(plan, part)
        mask = read.sum { |ordinal| 1 << ordinal }
        read.each { |ordinal| neighbors[ordinal] |= mask }
      end
      JoinMemo.new(neighbors)
    end

    def memoized_probes(plan, state, inner, on, memo)
      where = plan.filter if on.negative?
      return [] if on.negative? && where.nil?
      return join_probes(plan, on, where, inner, column_ranges(plan, state.order)) unless memo

      siblings = 0
      if on.negative?
        siblings = state.order.sum { |ordinal| 1 << ordinal } & memo.neighbors[inner]
        return [] if siblings.zero?
      end
      memo.probes[[inner, on, siblings]] ||= join_probes(plan, on, where, inner, column_ranges(plan, state.order))
    end

    # Extension -----------------------------------------------------------

    # Yields every state that joins one more relation. When some relation is
    # connected by a hash key or a probe, unconnected ones wait.
    def expand_state(plan, state, allowed, dependencies, scans, memo)
      position = state.order.length
      if @replay && (ordinal = @replay.relation_at(position))
        allowed = ordinal < plan.relations.length ? [ordinal] : []
      end
      present = Array.new(plan.relations.length) { |ordinal| state.order.include?(ordinal) }
      ready = ready_clauses(dependencies, present)
      extensions = allowed.reject { |inner| present[inner] }.map do |inner|
        probes = (ready[inner] + [-1]).flat_map { |on| memoized_probes(plan, state, inner, on, memo).map { |access| JoinAccess.new(access, true, on) } }
        [inner, probes, hash_keys(plan, state.order, inner, ready[inner])]
      end
      connected = extensions.any? { |_, probes, keys| keys || !probes.empty? }
      extensions.each do |inner, probes, keys|
        next if connected && keys.nil? && probes.empty?

        on = ready[inner]
        offer = ->(choice, algorithm, hash) { yield price_state(plan, state.extend(inner, choice, SearchStep.new(algorithm, on, hash)), state, memo) }
        probes.sort_by.with_index { |choice, index| [choice.access.rank, choice.on, index] }.each do |choice|
          offer.call(choice, :index_nested_loop, nil) if admits?(position, inner, join_method(:index_nested_loop, choice.on), choice.access)
        end
        scans[inner].each do |access|
          choice = JoinAccess.new(access, false, -1)
          offer.call(choice, :hash, keys) if keys && admits?(position, inner, 'hash', access)
          offer.call(choice, :nested_loop, nil) if admits?(position, inner, 'nested', access)
        end
      end
    end

    def search_island(plan, prefix, island)
      dependencies = join_dependencies(plan)
      scans = Array.new(plan.relations.length)
      island.each { |ordinal| scans[ordinal] = join_access_paths(plan, plan.relations[ordinal]) }
      drivers = island
      if @replay
        ordinal = @replay.relation_at(0)
        return nil unless island.include?(ordinal)

        scans[ordinal] = scans[ordinal].select { |access| admits?(0, ordinal, 'scan', access) }
        return nil if scans[ordinal].empty?

        drivers = [ordinal]
      end
      if island.length <= EstimatorData::JOIN_DP_LIMIT
        search_exhaustively(plan, prefix, island, drivers, dependencies, scans)
      else
        search_greedily(plan, prefix, island, drivers, dependencies, scans)
      end
    end

    # A finished join order competes as the whole query it belongs to.
    def finished_cost(plan, state)
      return state.cost unless state.order.length == plan.relations.length

      search = plan.physical
      install_state(plan, state)
      plan.physical.join_primary_order = state.ordered && join_primary_order?(plan)
      cost = estimate_select(plan).root.cost
      plan.physical = search
      cost
    end

    def better_state(plan, winner, winner_cost, state, competing)
      cost = competing ? finished_cost(plan, state) : state.cost
      return [state, cost] if winner.nil? || cost < winner_cost || cost == winner_cost && (state <=> winner).negative?

      [winner, winner_cost]
    end

    # Frontiers are kept per joined subset, and apart for states that still
    # give the query's order.
    def search_exhaustively(plan, prefix, island, drivers, dependencies, scans)
      memo = join_memo(plan)
      frontiers = Hash.new { |hash, key| hash[key] = [] }
      bits = island.each_with_index.to_h { |ordinal, position| [ordinal, 1 << position] }
      if prefix
        insert_frontier(frontiers[[0, prefix.ordered]], prefix)
      else
        drivers.each do |ordinal|
          scans[ordinal].each do |access|
            state = initial_state(plan, ordinal, access)
            insert_frontier(frontiers[[bits[ordinal], state.ordered]], state)
          end
        end
      end
      masks = (0...(1 << island.length)).group_by { |mask| mask.digits(2).sum }
      (prefix ? 0 : 1).upto(island.length - 1) do |size|
        masks[size].each do |mask|
          [false, true].each do |ordered|
            next unless frontiers.key?([mask, ordered])

            frontiers.delete([mask, ordered]).each do |state|
              expand_state(plan, state, island, dependencies, scans, memo) do |extended|
                insert_frontier(frontiers[[mask | bits[extended.order.last], extended.ordered]], extended)
              end
            end
          end
        end
      end
      full = (1 << island.length) - 1
      finished = [false, true].flat_map { |ordered| frontiers.fetch([full, ordered], []) }
      return finished.first if finished.length < 2
      # LIMIT weighs in only where the whole query is priced.
      whole = finished.first.order.length == plan.relations.length
      finished[whole ? paged_choice(:cheapest_order, plan, finished) : cheapest_order(plan, finished)]
    end

    def cheapest_order(plan, finished)
      winner = cost = nil
      finished.each { |state| winner, cost = better_state(plan, winner, cost, state, true) }
      finished.index(winner)
    end

    # A state survives unless another costs no more and yields no more rows.
    def insert_frontier(frontier, state)
      frontier.each do |prior|
        next unless prior.cost <= state.cost && prior.rows <= state.rows && prior.logical <= state.logical

        same = prior.cost == state.cost && prior.rows == state.rows && prior.logical == state.logical
        return if !same || (prior <=> state) <= 0
      end
      frontier.reject! { |prior| state.cost <= prior.cost && state.rows <= prior.rows && state.logical <= prior.logical }
      position = frontier.length
      position -= 1 while position.positive? && (frontier[position - 1] <=> state).positive?
      frontier.insert(position, state)
    end

    # Greedy --------------------------------------------------------------

    def search_greedily(plan, prefix, island, drivers, dependencies, scans)
      starts = prefix ? [prefix] : greedy_starts(plan, drivers, scans)
      target = island.length + (prefix ? prefix.order.length : 0)
      winner = winner_cost = alternate = nil
      # :failed when the walk cannot finish; stops early once it cannot win.
      walk = lambda do |state, initial|
        branch = nil
        while state.order.length < target
          return true if winner && plan.limit.nil? && state.cost > winner_cost

          extended = []
          expand_state(plan, state, island, dependencies, scans, nil) { |candidate| extended << candidate }
          return false if extended.empty?

          best, smaller = greedy_step(plan, extended, state.rows, initial && branch.nil?)
          state = best
          branch = smaller if smaller
        end
        previous = winner
        winner, winner_cost = better_state(plan, winner, winner_cost, state, starts.length > 1 || !branch.nil? || !initial)
        alternate = branch unless winner.equal?(previous)
        true
      end
      starts.reverse_each { |state| return nil unless walk.call(state, true) }
      return nil if alternate && !walk.call(alternate, false)

      winner
    end

    # The cheapest driver, and the smallest one that is filtered or smaller.
    def greedy_starts(plan, drivers, scans)
      states = drivers.map do |ordinal|
        scans[ordinal].map { |access| initial_state(plan, ordinal, access) }.reduce { |best, state| state.cheaper?(best) ? state : best }
      end
      first = states.reduce { |best, state| state.cheaper?(best) ? state : best }
      second = nil
      states.each do |state|
        next if state.equal?(first) || plan.relation_filter(state.order.first).nil? && state.rows >= first.rows

        second = state if second.nil? || state.rows < second.rows || state.rows == second.rows && state.cheaper?(second)
      end
      [first, second].compact
    end

    # The cheapest extension, and beside it one that shrinks the input when the
    # cheapest does not.
    def greedy_step(plan, extended, rows, alternative)
      groups = extended.chunk_while { |left, right| left.order.last == right.order.last }
      sources = groups.map { |group| group.reduce { |best, state| state.cheaper?(best) ? state : best } }
      best = sources.reduce { |winner, state| state.cheaper?(winner) ? state : winner }
      return [best, nil] unless alternative && best.rows >= rows && plan.relation_filter(best.order.last).nil?

      smaller = nil
      sources.each do |state|
        next unless state.rows < rows

        smaller = state if smaller.nil? || state.rows < smaller.rows || state.rows == smaller.rows && state.cheaper?(smaller)
      end
      [best, smaller]
    end

    # A relation that must follow the ones written before it. One the join
    # would probe is also priced as a scan, hashed or not.
    def append_fixed(plan, prefix, ordinal, choice)
      if prefix.nil?
        return price_state(plan, SearchState.new([ordinal], [choice], []), nil, nil)
      end
      on = [ordinal - 1]
      best = price_state(plan, prefix.extend(ordinal, choice, SearchStep.new(choice.probe ? :index_nested_loop : :nested_loop, on, nil)), prefix, nil)
      if choice.probe
        keys = hash_keys(plan, prefix.order, ordinal, on)
        join_access_paths(plan, plan.relations[ordinal]).each do |access|
          [[:hash, keys], [:nested_loop, nil]].each do |algorithm, hash|
            next if algorithm == :hash && keys.nil?

            state = price_state(plan, prefix.extend(ordinal, JoinAccess.new(access, false, 0), SearchStep.new(algorithm, on, hash)), prefix, nil)
            best = state if state.cheaper?(best)
          end
        end
      end
      best.ordered = false
      best
    end
  end
end
