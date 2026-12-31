# frozen_string_literal: true

module JedNative
  # Lets one plan serve the pages of a query, whose LIMIT and OFFSET are parameters. Most choices only ask
  # whether there is a LIMIT. The two that weigh it are asked again for each page, and a page for which
  # they come out otherwise gets a plan of its own.
  module PlanPages
    PAGES = 16

    # The values of LIMIT and OFFSET when this plan may serve others, else nil. The planner then has not
    # read them yet.
    def page_counts(plan, statement)
      return unless statement.equal?(@paged_statement) && pageable?(plan, statement)

      expressions = %i[limit offset].map { |clause| compile(statement[clause], []) if statement[clause] }
      return unless expressions.any? { |expression| expression&.kind == :param }

      @counts = expressions.map { |expression| expression.value if expression&.kind == :param }
      @fixed_counts = expressions.map { |expression| constant(expression)&.value if expression && expression.kind != :param }
      return counts_of(@params) if page?(@params)

      @counts = nil
    end

    # Whether the plan may serve other pages than the one it was made for.
    def pages? = !@counts.nil?

    # Makes what is planned depend on the values of LIMIT and OFFSET.
    def fix_page
      @counts&.each { |index| reads_value(index) if index }
      @counts = @page_choice = nil
    end

    # Answers a question about `plan` that LIMIT and OFFSET weigh in.
    def paged_choice(question, plan, *given)
      return send(question, plan, *given) unless @counts

      @page_choice = [question, [plan.dup, *given]]
      @page_answers = {}
      @page_answers[counts_of(@params)] = send(question, plan, *given)
    end

    # Whether the plan would also be chosen for the page that `params` ask for, where it may serve several.
    def same_page?(params)
      return false unless page?(params)
      return true unless @page_choice

      page = counts_of(params)
      unless @page_answers.key?(page)
        @page_answers.delete(@page_answers.keys[1]) if @page_answers.length >= PAGES
        @page_answers[page] = @engine.with_bound(params) { dup.choice_for(page, params) }
      end
      @page_answers[page] == @page_answers.first.last
    end

    # The plan for that page. It shares what execution has derived from `plan`.
    def paged(plan, params)
      limit, offset = counts_of(params)
      return plan if plan.limit == limit && plan.offset == offset

      plan.dup.tap do |page|
        page.limit, page.offset = limit, offset
        page.physical = plan.physical.dup.tap { |physical| physical.top_k = limit + (offset || 0) } if plan.physical.top_k
      end
    end

    protected

    # Takes over which pages a plan serves. What a choice between them weighs holds a table, so then it is
    # only the plan's own.
    def pages_of(plan, counts, fixed, choice)
      @counts, @fixed_counts = counts, fixed unless choice
      counts.zip([plan.limit, plan.offset]) { |index, value| @values_read[index] = value if index } if choice
    end

    def choice_for(page, params)
      question, (plan, *given) = @page_choice
      forget_reads(params)
      plan = plan.dup
      plan.limit, plan.offset = page
      send(question, plan, *given)
    end

    private

    # Only the statement's own block over one or two tables, without a nested query, which may weigh how
    # many rows are asked of it.
    def pageable?(plan, statement)
      plan.relations.length.between?(1, 2) && plan.relations.all? { |relation| relation.base? && !relation.lateral } &&
        plan.windows.empty? && !plan.distinct_on && @engine.planning_ctes.empty? && @engine.planning_outer.empty? && !@engine.send(:nested_query?, statement)
    end

    def counts_of(params) = @counts.zip(@fixed_counts).map { |index, fixed| index ? params[index] : fixed }

    # An OFFSET without LIMIT, LIMIT 0 and values that are no counts are left to a plan of their own.
    def page?(params)
      return false unless @counts.all? { |index| index.nil? || params[index].is_a?(Integer) }

      limit, offset = counts_of(params)
      !limit.nil? && limit.positive? && (offset.nil? || !offset.negative?) && limit + (offset || 0) <= EstimateMath::MAX
    end
  end
end
