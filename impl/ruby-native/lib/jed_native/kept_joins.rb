# frozen_string_literal: true

module JedNative
  # What the runs of one join in a statement share. The body of a correlated subquery joins the same tables
  # for every row around it. A relation that does not depend on that row is read once, and each run pays for
  # it what reading it costs (ruby-runtime-compilation.md "Joins by column").
  class KeptJoin
    # The most rows of one relation that are kept.
    MAX_ROWS = 1 << 16

    # The parts of a scan as JoinColumns#each_input yields them, and what it owed. A step keeps the `side` it made
    # of them and its key `table`. The first relation of a join keeps `frames`, or itself `whole` and by key.
    # `payload` are the bytes of its rows beside their slots, where the runs account for them.
    Input = Struct.new(:parts, :rows, :units, :side, :table, :frames, :whole, :runs, :payload) do
      # Pays for the scan again.
      def pay(purse)
        self.runs = runs.to_i + 1
        purse.pay(units)
      end

      # Whether so many runs took it that more are to come. A recursive term mostly runs a few times.
      def lasting? = runs.to_i >= 4
    end

    def initialize(plan)
      @plan = plan
      @fixed, @inputs = {}, {}
    end

    # Whether relation `index` holds the same rows in every run.
    def fixed?(engine, index)
      @fixed.fetch(index) { @fixed[index] = engine.reads_columns?(@plan, index) && engine.settled_scan?(@plan, index) }
    end

    def known(index) = @inputs[index]

    # What was kept of a relation. The block reads it for the first time. Under a query-memory
    # limit it is kept only while there would be room for its rows and as much again.
    def input(engine, index, purse, footprint = nil)
      known = @inputs[index]
      return known.tap { known.pay(purse) } if known
      parts = []
      # A condition without a program is charged past the purse, so the statement's cost tells what the scan owed.
      rows, spent, mark = 0, engine.cost, engine.values_mark
      yield ->(batch, first, count, slots) { parts << [batch, first, count, slots]; rows += slots ? slots.length : count }
      input = Input.new(parts, rows, engine.cost - spent)
      input.payload = footprint.payload_of(index, parts) if footprint
      room = footprint.nil? || engine.query_memory_room?(2 * footprint.row_bytes(index, rows, input.payload))
      if room && rows <= MAX_ROWS && engine.values_mark == mark then @inputs[index] = input
      else @fixed[index] = false
      end
      input
    end
  end

  module KeptJoins
    # The kept parts of a join that has run in this statement before, or nil. They are an extra that no
    # limit accounts for (memory.md §5.4), and the tables of a write can change under them.
    def kept_join(plan)
      return if @paths || @plan_run.write
      kept = (@plan_run.joins ||= {}.compare_by_identity)[plan]
      return kept if kept
      # The first run only leaves a mark.
      @plan_run.joins[plan] = kept.nil? ? false : KeptJoin.new(plan)
      @plan_run.joins[plan] || nil
    end

    # Whether the bounds and conditions of a scan have the same values throughout the statement.
    def settled_scan?(plan, index)
      [block_facts(plan).filters[index], *access_expressions(plan.physical.accesses[index] || PlanAccess::FULL)].compact.all? do |expression|
        discard_safe?(expression) && !ColumnProgram.uncalled?(expression)
      end
    end
  end
  Engine.include(KeptJoins)
end
