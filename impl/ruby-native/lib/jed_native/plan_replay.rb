# frozen_string_literal: true

module JedNative
  # A diagnostic request for one SELECT's physical accesses and join order
  # (plan-replay.md). One instance follows one planning of the statement.
  class PlanReplay
    MAXIMUM_SOURCES = 64
    MAXIMUM_BYTES = 16_384
    METHODS = %w[* scan reverse hash nested inl inl@where].freeze
    ACCESSES = %w[* pk full pk_interval].freeze
    NAMED_ACCESSES = %w[btree gin gist index_interval].freeze

    Decision = Struct.new(:relation, :method, :access) do
      def to_s = "#{relation + 1} #{self.method} #{access}"

      def matches?(made)
        relation == made.relation && (access == '*' || access == made.access) &&
          (self.method == '*' || self.method == made.method || self.method == 'inl' && made.method.start_with?('inl@'))
      end
    end

    # Raises 22023 for a malformed request.
    def initialize(request)
      @decisions = parse(request) || raise(Error.new('22023', 'invalid plan request'))
      @matched = 0
    end

    attr_reader :decisions

    def relation_at(position) = @decisions[position]&.relation

    def accept?(position, relation, method, access)
      return true if position >= @decisions.length
      return false unless @decisions[position].matches?(Decision.new(relation, method, access))

      @matched = [@matched, position + 1].max
      true
    end

    # Yields for the installed plan's decisions, which do not exist when the
    # search found no plan for the request.
    def verify
      position = @matched
      made = yield if position == @decisions.length
      position = @decisions.each_index.find { |index| made[index].nil? || !@decisions[index].matches?(made[index]) } if made
      raise Error.new('22023', "plan request unavailable at step #{position + 1}") if position
    end

    private

    def parse(request)
      return nil unless request.is_a?(Array) && request.length.between?(2, MAXIMUM_SOURCES + 1) && request.first == 'v1'
      return nil unless request.all? { |entry| entry.is_a?(String) && entry.dup.force_encoding('UTF-8').valid_encoding? && !entry.b.include?("\0".b) }
      return nil if request.sum(&:bytesize) > MAXIMUM_BYTES

      decisions = request.drop(1).map { |entry| decision(entry.dup.force_encoding('UTF-8')) || (return nil) }
      decisions if decisions.uniq(&:relation).length == decisions.length
    end

    # The first two spaces separate; an index name keeps its own.
    def decision(entry)
      source, method, access = entry.split(/ /, 3)
      relation = ordinal(source, MAXIMUM_SOURCES)
      Decision.new(relation, method, access) if relation && method?(method) && access?(access)
    end

    def ordinal(text, limit)
      number = text.to_i
      number - 1 if number.between?(1, limit) && number.to_s == text
    end

    def method?(method)
      METHODS.include?(method) || method.to_s.start_with?('inl@') && !ordinal(method.delete_prefix('inl@'), MAXIMUM_SOURCES - 1).nil?
    end

    def access?(access)
      return true if ACCESSES.include?(access)

      kind, name = access.to_s.split(':', 2)
      NAMED_ACCESSES.include?(kind) && !name.to_s.empty?
    end
  end

  # The decisions a planned SELECT embodies, and a request's hold on the
  # search. Only the statement the request was made for is constrained.
  module PlanReplays
    def select_requested_paths(plan, statement)
      return select_access_paths(plan) unless statement.equal?(@requested_statement)
      raise Error.new('0A000', 'plan replay requires a supported base-table SELECT') unless replayable?(plan)

      @replay = PlanReplay.new(statement[:plan_request])
      begin
        select_access_paths(plan)
        raise Error.new('0A000', 'plan replay requires a supported base-table SELECT') unless replayable?(plan)

        @replay.verify { plan_decisions(plan) }
      ensure
        @replay = nil
      end
    end

    # The complete request that reproduces `plan`, or nil.
    def plan_choices(plan)
      return nil unless plan.is_a?(QueryPlan::SelectPlan) && replayable?(plan)

      choices = ['v1', *plan_decisions(plan).map(&:to_s)]
      choices if choices.sum(&:bytesize) <= PlanReplay::MAXIMUM_BYTES
    end

    def replayable?(plan)
      plan.relations.length.between?(1, PlanReplay::MAXIMUM_SOURCES) && plan.physical.nearest.nil? &&
        plan.relations.all? { |relation| movable?(relation) } && plan.joins.all? { |join| %i[inner cross].include?(join.kind) } &&
        !(plan.relations.length == 1 && plan.physical.accesses.first&.endpoint)
    end

    def plan_decisions(plan)
      Array.new(plan.relations.length) do |position|
        relation = physical_ordinal(plan, position)
        access = plan.physical.accesses[relation]
        method = scan_method(plan.physical)
        if position.positive?
          many = plan.relations.length > 2
          step = plan.physical.steps[position - 1] if many
          keys = many ? step.hash_keys : plan.physical.hash_keys
          access = plan.physical.probes[relation] || access
          algorithm = if plan.physical.probes[relation] then :index_nested_loop
                      else keys ? :hash : :nested_loop
                      end
          method = join_method(algorithm, many ? step.probe_on : nil)
        end
        PlanReplay::Decision.new(relation, method, access_identity(access, plan.physical.index_order))
      end
    end

    # A recorded plan being replayed admits only the choices it names.
    def admits?(position, relation, method, access, index_order = nil)
      @replay.nil? || @replay.accept?(position, relation, method, access_identity(access, index_order))
    end

    def scan_method(choice) = choice.primary_order == :reverse || choice.index_order&.reverse ? 'reverse' : 'scan'

    # `on` is the ON clause a probe of a larger join reads, or -1 for WHERE.
    def join_method(algorithm, on = nil)
      case algorithm
      when :index_nested_loop then on.nil? ? 'inl' : "inl@#{on.negative? ? 'where' : on + 1}"
      when :hash then 'hash'
      else 'nested'
      end
    end

    def access_identity(access, index_order = nil)
      return index_order ? "btree:#{index_order.name}" : 'full' if access.nil? || access.full?

      case access.kind
      when :primary then 'pk'
      when :primary_interval then 'pk_interval'
      when :secondary then "btree:#{access.name}"
      when :secondary_interval then "index_interval:#{access.name}"
      else "#{access.kind}:#{access.bound[:name]}"
      end
    end
  end
end
