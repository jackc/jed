# frozen_string_literal: true
require_relative '../lib/jed_native'

# The meter's invariants (spec/design/cost.md §6) that no corpus record can
# isolate: clamping, saturation, tie order and the shared session total.
module RubyMeterTest
  MAX = JedNative::Meter::MAX_COST

  module_function
  def assert(value, message) = (raise message unless value)

  def engine(max_cost: 0, lifetime: 0) = JedNative::Engine.new(max_cost: max_cost, lifetime_max_cost: lifetime)

  def state(meter)
    yield meter
    [meter.cost, meter.lifetime_cost]
  rescue JedNative::Error => error
    [meter.cost, meter.lifetime_cost, error.sqlstate]
  end

  def clamping
    assert(state(engine(max_cost: 5)) { |m| m.debit(9); m.debit(3) } == [5, 5], 'debit passed its statement ceiling')
    assert(state(engine(lifetime: 5)) { |m| m.debit(9) } == [5, 5], 'debit passed its lifetime ceiling')
    assert(state(engine(max_cost: 9, lifetime: 5)) { |m| m.charge_checked(20) } == [5, 5, '54P02'], 'smaller lifetime room lost')
    assert(state(engine(max_cost: 5, lifetime: 5)) { |m| m.charge_checked(20) } == [5, 5, '54P01'], 'statement did not win a tie')
    assert(state(engine(max_cost: 5)) { |m| m.charge(5) } == [5, 5], 'a finished statement was guarded')
    assert(state(engine(max_cost: 5)) { |m| m.charge(5); m.charge(0) } == [5, 5, '54P01'], 'guard missed an exhausted ceiling')
  end

  def saturation
    assert(state(engine) { |m| m.debit(MAX - 1); m.debit(MAX) } == [MAX, MAX], 'unlimited counters did not saturate')
    assert(state(engine(max_cost: MAX)) { |m| m.debit(MAX); m.debit(MAX); m.guard } == [MAX, MAX, '54P01'], 'the largest ceiling did not trip')
  end

  def repeated_charges
    0.upto(5) do |count|
      [1, 3].each do |units|
        0.upto(17) do |spent|
          loop_meter, bulk_meter = Array.new(2) { engine(max_cost: 16) }
          expected = state(loop_meter) { |m| m.debit(spent); count.times { m.charge(units) } }
          actual = state(bulk_meter) { |m| m.debit(spent); m.charge_each(count, units) }
          assert(actual == expected, "charge_each(#{count}, #{units}) after #{spent}: #{actual} != #{expected}")
        end
      end
    end
  end

  def shared_session
    meter = engine(lifetime: 10)
    cursor = meter.dup
    meter.debit(4)
    cursor.debit(3)
    assert([meter.cost, cursor.cost, meter.lifetime_cost] == [4, 3, 7], 'a cursor kept its own session total')
    assert(state(meter) { |m| m.charge_checked(5) } == [7, 10, '54P02'], 'a sibling did not see the spent session budget')
  end

  clamping
  saturation
  repeated_charges
  shared_session
  puts 'ruby-native meter: clamping, ties, saturation, repeated charges and session sharing passed'
end
