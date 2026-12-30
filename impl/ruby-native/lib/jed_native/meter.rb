# frozen_string_literal: true

module JedNative
  # The cost meter (spec/design/cost.md §6). A debit never raises: it stops at
  # the first exhausted ceiling, so work between two checkpoints may finish and
  # still reports the ceiling as its cost. A guard raises once a ceiling is
  # reached. Accounting is separate from the check, and a completed statement
  # needs no final guard.
  #
  #   debit(n)           work the next checkpoint covers: page blocks, new
  #                      state, index hits, accumulator updates
  #   charge(n)          guard, then debit: a row read or produced, a join pair,
  #                      a leaf expression node
  #   charge_checked(n)  debit, then guard: work whose size depends on a value,
  #                      and an expression node with operands. An exhausted
  #                      meter debits zero, so this also covers the guard on
  #                      entry and the entry guard of the first operand.
  #   charge_each(k, n)  k calls of charge(n), without the loop
  module Meter
    MAX_COST = (1 << 63) - 1
    # Totals up to here are immediate integers; only a larger one can saturate.
    IMMEDIATE_COST = (1 << 62) - 1

    # One session's cumulative cost, shared by its engine and all its cursors.
    SessionCost = Struct.new(:total)

    def lifetime_cost = @session_cost.total

    def guard
      return record_source_charge(0) if @host_batch_source_charges
      cost_exhausted if @max_cost > 0 && @cost >= @max_cost ||
                        @lifetime_max_cost > 0 && @session_cost.total >= @lifetime_max_cost
    end

    def debit(units = 1)
      return if units.zero?
      return record_source_charge(-units) if @host_batch_source_charges
      if @max_cost > 0
        room = @max_cost - @cost
        units = room > 0 ? room : 0 if units > room
      end
      session = @session_cost
      if @lifetime_max_cost > 0
        room = @lifetime_max_cost - session.total
        units = room > 0 ? room : 0 if units > room
      end
      cost = @cost + units
      total = session.total + units
      @cost = cost > IMMEDIATE_COST ? [cost, MAX_COST].min : cost
      session.total = total > IMMEDIATE_COST ? [total, MAX_COST].min : total
    end

    def charge(units = 1)
      return record_source_charge(units) if @host_batch_source_charges
      guard
      debit(units)
    end

    def charge_checked(units = 1)
      debit(units)
      guard
    end

    def charge_each(count, units = 1)
      return if count.zero?
      debit((count - 1) * units)
      charge(units)
    end

    # Pays, under a ceiling, for a row that a host takes, which leaves only while `spare` units are left after it. Another
    # statement of the session may have spent what was left when the row became ready.
    def pay_delivered(units, spare)
      guard if cost_headroom < 1
      debit(units)
      guard if cost_headroom < spare
    end

    # What the ceilings still allow.
    def cost_headroom
      room = @max_cost > 0 ? @max_cost - @cost : MAX_COST
      @lifetime_max_cost > 0 ? [room, @lifetime_max_cost - @session_cost.total].min : room
    end

    # A subquery, derived table, inline CTE body or set-operation arm runs on its
    # own statement counter under the same ceiling. The session pays as it runs.
    # The enclosing statement takes the total in one debit, for its next
    # checkpoint to test (cost.md §6).
    # The arms of a set operation (+whole+) add their full totals instead: the
    # combining step starts from their sum, which can be above the ceiling.
    def nested_execution(whole: false)
      outer, @cost = @cost, 0
      yield
    ensure
      inner = @cost
      inner = [inner, [@max_cost - outer, 0].max].min if @max_cost > 0 && !whole
      @cost = [outer + inner, MAX_COST].min
    end

    # The parts of a WITH each run under the full ceiling, so their running total
    # is tested between them. A completed part already checked the session budget.
    def guard_statement_total
      cost_exhausted if @max_cost > 0 && @cost >= @max_cost
    end

    def cost_exhausted
      if @max_cost > 0 && @cost >= @max_cost
        raise Error.new('54P01', "query exceeded the cost limit of #{@max_cost} (accrued #{@cost})")
      end
      raise Error.new('54P02', "session exceeded the lifetime cost limit of #{@lifetime_max_cost} (accrued #{@session_cost.total})")
    end

    # Rows pulled ahead for a host batch record their charges instead of paying
    # them; replay pays each row's as the row is consumed (host_batches.rb). A
    # positive entry is a charge, a negative one a debit, and zero a guard.
    def record_source_charge(event)
      capture = @host_batch_source_charges
      previous = capture[0]
      if previous.nil?
        capture[0] = event
      elsif previous.is_a?(Array)
        previous << event
      else
        capture[0] = [previous, event]
      end
    end

    def replay_source_charge(event)
      if event > 0
        charge(event)
      elsif event < 0
        debit(-event)
      else
        guard
      end
    end
  end
end
