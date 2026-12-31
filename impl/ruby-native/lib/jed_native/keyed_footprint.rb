# frozen_string_literal: true

module JedNative
  # What a read by key holds as rows under a query-memory limit: the bytes that the general lanes reserve for
  # its one row, stage by stage (memory.md §5, §6.4 to §6.6), so that the peak and the refusal are the same.
  class KeyedFootprint
    # Whether the bytes of every stage follow from the rows. Sort keys under a collation have bytes of their
    # own, the sort of a spool copies its rows several times, and a join in the order of its driver holds
    # results instead.
    def self.known?(engine, plan)
      return false if plan.physical.join_primary_order
      !plan.sorted? || !engine.labeled_collations? && !(plan.relations.length > 1 && engine.spills_block?(plan))
    end

    def initialize(engine, plan, account)
      @engine, @plan, @account = engine, plan, account
      @lookups = plan.keyed.lookups
      if @lookups.length == 1 then @stage = engine.keyed_stage(plan)
      else
        @spools = engine.spills_block?(plan)
        @chained = @spools && engine.indexed_chain?(plan, plan.physical.relation_order || plan.relations.each_index.to_a)
        @wide = @spools || !plan.physical.relation_order.nil?
      end
      # What the row joined so far takes, what the lane keeps until its last step, and the values of that row.
      @left = @kept = @payload = @found = @found_payload = 0
    end

    # The row the read starts from.
    def driver(lookup, row)
      @payload = payload(lookup, row)
      @width = lookup.stored[:columns].length
      return @stage == :row && hold(row_bytes(@width, @payload)) if @lookups.length == 1
      @left = stage(row_bytes(@width, @payload))
      # A chain places the row without a buffer, and two tables on the row's own reservation.
      return if @chained || !@spools && !(@wide && @lookups.length > 2)
      placed = stage(row_bytes(@plan.input_width, @payload))
      @spools ? release(@left) : @kept = @left
      @left = placed
    end

    # The row a lookup found. A stage that may spill gathers it first and then moves it to its spool, or
    # puts it there at once when an index found it.
    def found(lookup, row)
      @found_payload = payload(lookup, row)
      bytes = row_bytes(lookup.stored[:columns].length, @found_payload)
      return @found = stage(bytes) if @spools && lookup.kind == :unique
      @found = hold(bytes)
      return unless @spools
      release(bytes)
      @found = stage(bytes)
    end

    # The joined row, which an outer join also makes without the found one. That is held until then.
    def joined(lookup, matched)
      @payload += @found_payload if matched
      if @chained && !lookup.equal?(@lookups.last)
        @kept += @found
      else
        bytes = row_bytes(@wide ? @plan.input_width : lookup.offset + lookup.stored[:columns].length, @payload)
        output = stage(bytes)
        release(@found + @left)
        release(@kept) if lookup.equal?(@lookups.last)
        @left = output
      end
      @found = @found_payload = 0
    end

    # The filter stage copies a spool even when it has nothing to test.
    def tested
      return unless @spools
      copy = stage(row_bytes(@plan.input_width, @payload))
      release(@left)
      @left = copy
    end

    # The row as the one table's last stage holds it.
    def gathered(row)
      case @stage
      when :sort then @engine.spill_available? && !@engine.heap_fits?(@plan) ? spool(row_bytes(@width, @payload)) : hold(row_bytes(@width, @payload))
      when Array then hold(@stage.sum { |slot| LogicalMemory.value_bytes(row[slot]) })
      end
    end

    # The result row, where the lane gathers those.
    def projected(values)
      hold(@engine.query_memory_row_bytes(values, @plan.columns)) if @stage == :result
    end

    # The columns that were gathered did not last, so the row is held.
    def hold_row
      @stage = :row
    end

    private

    def payload(lookup, row)
      lookup.sized.sum { |column| (row.large_bytes(column) if row.is_a?(LoadedOnDemand)) || LogicalMemory.payload(row[column]) }
    end

    def row_bytes(width, payload) = MemorySchedule::ROW + width * MemorySchedule::VALUE + payload

    def release(bytes) = @account.release(bytes)

    def stage(bytes) = @spools ? spool(bytes) : hold(bytes)

    def hold(bytes)
      @engine.query_memory_guard unless @account.reserve(bytes)
      bytes
    end

    # A spool that has no room, or may not keep a row that large, moves it to scratch.
    def spool(bytes)
      return 0 unless @account.reserve(bytes)
      return bytes if bytes <= @engine.work_mem
      release(bytes)
      0
    end
  end
end
