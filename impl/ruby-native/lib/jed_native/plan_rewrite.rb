# frozen_string_literal: true

module JedNative
  # Logical rewrites of a resolved SELECT (planner.md §3): contradiction,
  # moving conjuncts to where they are first decidable, join edges written in
  # WHERE, and dependent grouping keys.
  module PlanRewrite
    PushedConjunct = Struct.new(:expression, :relation, :body, :on)

    # Expressions ---------------------------------------------------------

    # The expression with each column node replaced by the block's result. A
    # subquery's own body is not entered.
    def map_columns(node, &column)
      return node.map { |item| map_columns(item, &column) } if node.is_a?(Array)
      return node unless node.is_a?(Expression)
      return yield(node) if node.kind == :column
      return node if node.args.nil? || node.args.empty?

      node.dup.tap { |copy| copy.args = map_columns(node.args, &column) }
    end

    def column_at(node, slot) = node.dup.tap { |copy| copy.value = slot }

    def rebase(expression, offset)
      offset.zero? ? expression : map_columns(expression) { |column| column_at(column, column.value - offset) }
    end

    def column_nodes(expression)
      @engine.send(:expression_nodes, expression).select { |node| node.kind == :column }
    end

    # The one relation whose columns an expression reads, or nil.
    def single_relation(plan, expression)
      owners = column_nodes(expression).map { |node| plan.relation_of(node.value) }.uniq
      owners.length == 1 ? owners.first : nil
    end

    def pushdown_safe?(expression) = @engine.send(:pushdown_safe?, expression)

    def lossy?(expression) = @engine.send(:equality_lossy?, expression)

    # Grouping keys -------------------------------------------------------

    # Keys implied by a grouped primary key group nothing: those no output
    # reads are dropped (functional dependency, grouping.md §16).
    def prune_dependent_keys(plan, explicit)
      width = plan.group_keys.length
      return if !plan.aggregate || explicit == width || plan.group_sets.length != 1 || plan.group_sets.first != plan.group_keys
      return unless plan.group_expressions.empty? && plan.groupings.empty? && plan.windows.empty? && plan.having.nil?
      return if plan.aggregates.any? { |call| call.value == 'mode' || call.extra[:within_group] || call.extra[:host_aggregate] }

      outputs = plan.projections + plan.order_expressions
      return unless outputs.all? { |expression| expression.kind == :column }

      used = outputs.map(&:value) + plan.order.map(&:slot)
      kept = (0...width).select { |index| index < explicit || used.include?(index) }
      return if kept.length == width

      place = ->(slot) { slot < width ? kept.index(slot) : slot - (width - kept.length) }
      plan.projections = plan.projections.map { |expression| column_at(expression, place.call(expression.value)) }
      plan.order_expressions = plan.order_expressions.map { |expression| column_at(expression, place.call(expression.value)) }
      plan.order.each { |slot| slot.slot = place.call(slot.slot) }
      plan.group_keys = plan.group_keys.values_at(*kept)
      plan.group_sets = [plan.group_keys.dup]
    end

    # Join equalities -----------------------------------------------------

    # `a.x + 1 = b.y + 1` joins on the columns themselves when neither side can
    # overflow and both apply the same mapping.
    def simplify_join_equalities(expression, scope)
      shape = shape(expression)
      if shape.kind == :and
        args = expression.args.map { |part| simplify_join_equalities(part, scope) }
        return same_items?(args, expression.args) ? expression : expression.dup.tap { |copy| copy.args = args }
      end
      return expression unless shape.kind == :compare && shape.op == '=' && expression.kind == :binary

      left, right = join_image(shape.lhs, scope), join_image(shape.rhs, scope)
      cancel = left && right && left[:input] == right[:input] && left[:range] == right[:range]
      return expression unless cancel || left&.dig(:identity) || right&.dig(:identity)

      expression.dup.tap do |copy|
        copy.args = [cancel || left&.dig(:identity) ? left[:column] : expression.args[0],
                     cancel || right&.dig(:identity) ? right[:column] : expression.args[1]]
      end
    end

    # The column an integer expression maps one to one, and the image of its
    # type's range.
    def join_image(expression, scope)
      shape = shape(expression)
      return nil unless %i[arithmetic cast].include?(shape.kind) && integer_type?(expression.type)

      operand, operator, constant, reverse = shape.lhs, '+', 0, false
      if shape.kind == :arithmetic
        operator = shape.op
        value = shape.rhs
        if shape(operand).kind == :const
          operand, value, reverse = value, operand, true
        end
        return nil unless value && shape(value).kind == :const && value.value.is_a?(Integer)

        constant = value.value
        return nil unless %w[+ - *].include?(operator) || operator == '/' && !reverse && constant == 1
      end
      return nil unless shape(operand).kind == :column && integer_type?(scope[operand.value][:type])

      input = scope[operand.value][:type]
      limit = 1 << (Types::INTEGER_BITS[input] - 1)
      low, high = [-limit, limit - 1].map do |bound|
        first, second = reverse ? [constant, bound] : [bound, constant]
        operator == '/' ? first : first.public_send(operator, second)
      end
      return nil unless low != high && [low, high].all? { |bound| integer_in_range?(expression.type, bound) }

      { column: operand, input: input, range: [low, high], identity: expression.type == input && low == -limit && high == limit - 1 }
    end

    # Filters -------------------------------------------------------------

    # No row satisfies the conjunction, whatever the data. The plan depends on the
    # answer and not on the parameters it was found from, so it serves all that give it.
    # What a filter that may hold read of them is asked again more cheaply than the filter is.
    def contradiction?(parts)
      read = [@values_read, @nulls_read, @bound_pairs]
      @values_read, @nulls_read, @bound_pairs = {}, {}, {}
      answer = contradictory?(parts)
      if answer || !@values_read.empty?
        @answers << [parts, answer] unless [@values_read, @nulls_read, @bound_pairs].all?(&:empty?)
      else
        read[1].merge!(@nulls_read)
        read[2].merge!(@bound_pairs)
      end
      answer
    ensure
      @values_read, @nulls_read, @bound_pairs = read
    end

    def contradictory?(parts)
      parts.any? do |part|
        shape = shape(part)
        known = constant(part) if %i[const null param].include?(shape.kind)
        next known.value.nil? || known.value == false if known

        shape.kind == :compare && literal_comparison_false?(shape)
      end || conjuncts_contradict?(parts.select { |part| bounded_column?(part) })
    end

    def bounded_column?(part)
      operand, = comparison_parts(part)
      !operand.nil? && shape(operand).kind == :column
    end

    def literal_comparison_false?(shape)
      return false unless %w[= < <= > >=].include?(shape.op) && literal_operand?(shape.lhs) && literal_operand?(shape.rhs)
      return true if null_constant?(shape.lhs) || null_constant?(shape.rhs)

      left, right = constant(shape.lhs), constant(shape.rhs)
      return false if left.nil? || right.nil?
      return false if (left.type == 'text' || right.type == 'text') && shape.op != '='

      order = compare_constants(left, right)
      !order.nil? && !order_accepts?(order, shape.op)
    end

    def rewrite_filters(plan)
      parts = conjuncts(plan.filter)
      if contradiction?(parts)
        plan.pushdown = QueryPlan::Pushdown.new(contradiction: true)
        return
      end
      remaining = filter_join_edges(plan, parts)
      where_split = remaining.length != parts.length
      pushes = []
      on_split = Array.new(plan.joins.length, false)
      on_residual = Array.new(plan.joins.length)
      nullable = Array.new(plan.relations.length, false)
      plan.joins.each_with_index do |join, index|
        residual = []
        conjuncts(join.on).each do |part|
          owner = single_relation(plan, part)
          push = push_target(plan, part, owner) if owner && on_side?(join.kind, index, owner, nullable)
          if push
            push.on = true
            pushes << push
            on_split[index] = true
          else
            residual << part
          end
        end
        on_residual[index] = conjunction(residual)
        mark_nullable(nullable, join.kind, index)
      end
      residual = []
      remaining.each do |part|
        owner = single_relation(plan, part)
        if owner && !nullable[owner] && (push = push_target(plan, part, owner))
          pushes << push
          where_split = true
          next
        end
        pushes.concat(necessary_filters(plan, part)) if shape(part).kind == :or
        residual << part
      end
      return if !where_split && pushes.empty?

      install_pushdown(plan, pushes, where_split, conjunction(residual), on_split, on_residual)
    end

    def install_pushdown(plan, pushes, where_split, residual, on_split, on_residual)
      filters = Array.new(plan.relations.length)
      bodies = Array.new(plan.relations.length) { [] }
      access = plan.filter
      widened = nil
      pushes.each do |push|
        if push.body
          bodies[push.relation] << push.expression
          next
        end
        filters[push.relation] = conjunction([filters[push.relation], push.expression])
        next unless push.on

        access = conjunction([access, push.expression])
        widened = access
      end
      plan.pushdown = QueryPlan::Pushdown.new(contradiction: false, filters: filters.map { |filter| order_conjuncts(filter) }, bodies: bodies,
                                              where_split: where_split, residual: residual, on_split: on_split, on: on_residual, access: widened)
    end

    # Where a conjunct over one relation can move: into its body, or to its scan.
    def push_target(plan, part, owner)
      return nil unless pushdown_safe?(part)

      relation = plan.relations[owner]
      # MATERIALIZED keeps the reader's conjuncts out of the body.
      if (relation.kind == :derived || relation.body) && relation.cte&.hint != true
        body = relation.body
        if body_pushable?(body) && (!lossy?(part) || keeps_every_row?(body)) && body_reads_pushable?(part, relation.offset, body)
          return PushedConjunct.new(rebase(part, relation.offset), owner, true, false)
        end
      end
      return nil if relation.lateral || plan.relations.length < 2

      PushedConjunct.new(part, owner, false, false)
    end

    def on_side?(kind, index, owner, nullable)
      right = owner == index + 1
      case kind
      when :inner then right || owner <= index && !nullable[owner]
      when :left then right
      when :right then owner <= index && !nullable[owner]
      else false
      end
    end

    def mark_nullable(nullable, kind, index)
      nullable[index + 1] = true if %i[left full].include?(kind)
      (0..index).each { |prior| nullable[prior] = true } if %i[right full].include?(kind)
    end

    # `FROM a, b WHERE a.x = b.y` joins as if written with ON.
    def filter_join_edges(plan, parts)
      return parts if parts.empty? || parts.length > 64 || plan.joins.none? { |join| join.kind == :cross } || !safe_inner_chain?(plan)

      partners = Array.new(plan.joins.length)
      parts.reject do |part|
        shape = shape(part)
        next false unless shape.kind == :compare && shape.op == '=' && shape(shape.lhs).kind == :column && shape(shape.rhs).kind == :column

        left, right = [shape.lhs, shape.rhs].map { |column| plan.relation_of(column.value) }.minmax
        next false if left == right || !hash_key_pair?(plan, shape.lhs.value, shape.rhs.value)

        join = plan.joins[right - 1]
        next false if partners[right - 1] != left && (join.kind != :cross || join.on)

        partners[right - 1] = left
        join.kind = :inner
        join.on = conjunction([join.on, part])
        true
      end
    end

    def safe_inner_chain?(plan)
      plan.relations.all? { |relation| relation.base? && !relation.lateral } && plan.joins.all? { |join| %i[cross inner].include?(join.kind) } &&
        !join_may_trap?(plan) && (plan.filter.nil? || pushdown_safe?(plan.filter))
    end

    def join_may_trap?(plan) = plan.joins.any? { |join| join.on && !pushdown_safe?(join.on) }

    def slot_type(plan, slot)
      relation = plan.relations[plan.relation_of(slot)]
      relation.columns[slot - relation.offset][:type]
    end

    def hash_key_pair?(plan, left, right)
      @engine.send(:hash_join_key_pair?, slot_type(plan, left), slot_type(plan, right))
    end

    # (a = 1 AND b = 2) OR (a = 3 AND b = 4) also filters each side by the
    # values its column may take.
    def necessary_filters(plan, part)
      shape = shape(part)
      return [] unless [shape.lhs, shape.rhs].all? { |side| shape(side).kind == :and } && pushdown_safe?(part)
      return [] unless plan.joins.all? { |join| %i[inner cross].include?(join.kind) && (join.on.nil? || pushdown_safe?(join.on)) }
      return [] unless plan.relations.all? { |relation| relation.base? && !relation.lateral }

      first, second = shape(shape.lhs).lhs, shape(shape.lhs).rhs
      third, fourth = shape(shape.rhs).lhs, shape(shape.rhs).rhs
      return [] unless [first, second, third, fourth].all? do |leaf|
        compare = shape(leaf)
        compare.kind == :compare && compare.op == '=' && shape(compare.lhs).kind == :column && literal_operand?(compare.rhs)
      end

      column = ->(leaf) { shape(leaf).lhs.value }
      third, fourth = fourth, third if column.call(first) != column.call(third)
      return [] if column.call(first) != column.call(third) || column.call(second) != column.call(fourth)

      left, right = plan.relation_of(column.call(first)), plan.relation_of(column.call(second))
      return [] if left == right

      [PushedConjunct.new(disjunction(first, third), left, false, false), PushedConjunct.new(disjunction(second, fourth), right, false, false)]
    end

    def disjunction(left, right) = Expression.new(kind: :binary, type: 'boolean', value: 'or', args: [left, right])

    # A disjunction over two relations runs at the join that completes them.
    def place_pair_filter(plan)
      count = plan.relations.length
      pushdown, order = plan.pushdown, plan.physical.relation_order
      return if count < 3 || pushdown.nil? || pushdown.contradiction || order&.length != count || plan.physical.steps.length != count - 1

      filter = plan.residual_filter
      return unless filter && shape(filter).kind == :or && pushdown_safe?(plan.filter)

      pair = necessary_filters(plan, filter)
      return unless pair.length == 2

      position = pair.map { |push| order.index(push.relation) }.max
      return if position <= 0 || position == count - 1

      index = plan.physical.steps[position - 1].on.last
      return unless index && (on = plan.join_on(index))

      pushdown.on[index] = conjunction([on, filter])
      pushdown.on_split[index] = true
      pushdown.residual = nil
      pushdown.where_split = true
    end

    # Bodies --------------------------------------------------------------

    def body_pushable?(body)
      case body
      when QueryPlan::SelectPlan
        body.limit.nil? && body.offset.nil? && !bounded_tail?(body.statement) &&
          (!body.aggregate || body.group_sets.length == 1 && !body.group_keys.empty?)
      when QueryPlan::SetPlan
        body.limit.nil? && body.offset.nil? && !bounded_tail?(body.statement) && body_pushable?(body.left) && body_pushable?(body.right)
      else false
      end
    end

    # A LIMIT or OFFSET counts whether or not its value is known.
    def bounded_tail?(statement) = !statement[:limit].nil? || !statement[:offset].nil?

    def keeps_every_row?(body)
      case body
      when QueryPlan::SelectPlan then !body.aggregate && !body.distinct && body.distinct_on.nil? && body.windows.empty?
      when QueryPlan::SetPlan then body.operation.to_s == 'union' && body.all && keeps_every_row?(body.left) && keeps_every_row?(body.right)
      else false
      end
    end

    # The input-row slot output column `index` passes through, when a filter
    # on it keeps or drops whole groups, partitions and DISTINCT ON classes.
    def body_input_slot(body, index)
      output = body.projections[index]
      return nil unless output&.kind == :column

      slot = output.value
      return nil unless body.windows.all? { |window| window.partition.include?(slot) }
      return nil if body.distinct_on && body.order.first(body.distinct_on).none? { |order| order.slot == slot }
      return slot unless body.aggregate
      return nil if slot >= body.group_keys.length

      key = body.group_keys[slot]
      key < body.input_width ? key : nil
    end

    def body_output_pushable?(body, index, wanted)
      if body.is_a?(QueryPlan::SelectPlan)
        return !body_input_slot(body, index).nil? && !arm_widening(body.output_types[index], wanted).nil?
      end
      body_output_pushable?(body.left, index, wanted) && body_output_pushable?(body.right, index, wanted)
    end

    def body_reads_pushable?(part, offset, body)
      types = body.output_types
      column_nodes(part).all? { |node| node.value - offset < types.length && body_output_pushable?(body, node.value - offset, types[node.value - offset]) }
    end

    # How a set operation's arm widens to its column: :same, a cast's target,
    # or nil when a filter cannot follow it.
    def arm_widening(type, wanted)
      return :same if type == wanted || %w[unknown null].include?(type)
      return :same if integer_type?(type) && integer_type?(wanted)
      return :same if type.end_with?('[]') && wanted.end_with?('[]') && arm_widening(type.delete_suffix('[]'), wanted.delete_suffix('[]')) == :same
      return wanted if integer_type?(type) && wanted == 'decimal' || type == 'f32' && wanted == 'f64'

      nil
    end

    def substitute_body_columns(part, body, wanted)
      map_columns(part) do |column|
        input = column_at(column, body_input_slot(body, column.value))
        target = arm_widening(body.output_types[column.value], wanted[column.value])
        input.type = body.output_types[column.value]
        next input if target == :same

        Expression.new(kind: :cast, type: target, args: [input], extra: { kind: :cast, type: target })
      end
    end

    # Plans the relations' bodies for execution, each filtered by the
    # conjuncts that moved into it.
    def plan_bodies(plan)
      plan.relations.each_with_index do |relation, index|
        next unless relation.body

        pushed = plan.pushdown && !plan.pushdown.contradiction ? plan.pushdown.bodies[index] : []
        shape = relation.body
        relation.body = @engine.planning_scope(**relation.scope) { plan_pushed_query(relation.query, shape, pushed, shape.output_types) }
      end
    end

    def plan_pushed_query(query, shape, pushed, wanted)
      return plan_query(query) if pushed.empty?
      return plan_query(query, pushed.map { |part| substitute_body_columns(part, shape, wanted) }) if shape.is_a?(QueryPlan::SelectPlan)

      left = plan_pushed_query(query[:left], shape.left, pushed, wanted)
      right = plan_pushed_query(query[:right], shape.right, pushed, wanted)
      shape.dup.tap do |plan|
        plan.left = left
        plan.right = right
      end
    end
  end
end
