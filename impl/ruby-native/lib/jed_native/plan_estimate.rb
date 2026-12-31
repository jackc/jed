# frozen_string_literal: true

module JedNative
  # Work estimates (planner.md §4). An estimate counts cost units, not cost: the
  # schedule's weights apply once, when a caller compares or prints a total.
  # Every operation saturates at MAX, so plan choice never depends on overflow.
  module PlanUnits
    NAMES = CostSchedule.constants(false).freeze
    WEIGHTS = NAMES.map { |name| CostSchedule.const_get(name) }.freeze
    COUNT = NAMES.length
    NAMES.each_with_index { |name, index| const_set(name, index) }
  end

  module EstimateMath
    MAX = EstimatorData::MAX_ESTIMATE

    module_function

    def clamp(value)
      return 0 if value.negative?

      value > MAX ? MAX : value
    end

    def add(left, right)
      total = left + right
      total > MAX ? MAX : total
    end

    def mul(left, right)
      total = left * right
      total > MAX ? MAX : total
    end

    def ceil_mul_div(left, right, divisor)
      return 0 if left <= 0 || right <= 0 || divisor <= 0

      clamp((left * right + divisor - 1) / divisor)
    end

    # A part of a total scaled from one population to another, rounded up.
    def scale(count, numerator, denominator)
      return 0 if count <= 0 || numerator <= 0 || denominator <= 0
      return numerator if count == denominator

      clamp((count * numerator + denominator - 1) / denominator)
    end

    # Go truncates integer division toward zero.
    def quotient(left, right)
      result = left.abs / right.abs
      left.negative? == right.negative? ? result : -result
    end
  end

  # The fraction of an input a predicate keeps, kept symbolic so one expression
  # applies to a row count, a page count, or another selectivity's result.
  class Selectivity
    attr_reader :kind, :left, :right

    def initialize(kind, left = nil, right = nil)
      @kind = kind
      @left = left
      @right = right
    end

    ALL = new(:all)
    ZERO = new(:zero)
    UNIQUE = new(:unique)

    def self.fraction(numerator, denominator) = new(:fraction, numerator, denominator)

    CLASSES = {
      equality: fraction(1, 200), inequality: fraction(1, 3), paired_range: fraction(1, 200),
      null_test: fraction(1, 200), match: fraction(1, 200), matching: fraction(1, 100),
      boolean: fraction(1, 2), opaque: fraction(1, 3)
    }.freeze

    def self.of(name) = CLASSES[name] || CLASSES[:opaque]

    # A selectivity that keeps `rows` of a population of `population`.
    def self.measured(rows, population)
      return ZERO if rows <= 0
      return ALL if rows >= population

      fraction(rows, population)
    end

    def self.any(parts)
      return ZERO if parts.empty?
      return parts.first if parts.length == 1

      new(:any, parts)
    end

    def &(other) = Selectivity.new(:and, self, other)
    def |(other) = Selectivity.any([self, other])
    def invert = Selectivity.new(:not, self)
    def ==(other)
      equal?(other) || other.is_a?(Selectivity) && @kind == other.kind && @left == other.left && @right == other.right
    end

    def zero? = @kind == :zero
    def unique? = @kind == :unique

    def rows(input)
      input = EstimateMath.clamp(input)
      case @kind
      when :all then input
      when :zero then 0
      when :unique then input.positive? ? 1 : 0
      when :fraction then EstimateMath.ceil_mul_div(input, @left, @right)
      when :not then input - @left.rows(input)
      when :and then @right.rows(@left.rows(input))
      when :any
        total = 0
        @left.each do |part|
          total += part.rows(input)
          return input if total >= input
        end
        total
      end
    end
  end

  # One node's cumulative work. `rows` is what execution pulls; `logical` is what
  # the node would produce if nothing above it stopped early.
  class PlanEstimate
    attr_accessor :rows, :logical
    attr_reader :units

    def initialize(rows = 0, logical = rows, units = nil)
      @rows = rows
      @logical = logical
      @units = units || Array.new(PlanUnits::COUNT, 0)
    end

    def initialize_copy(source)
      super
      @units = source.units.dup
    end

    def cost
      total = 0
      @units.each_with_index { |count, index| total += count * PlanUnits::WEIGHTS[index] unless count.zero? }
      EstimateMath.clamp(total)
    end

    def [](unit) = @units[unit]

    def add_unit(unit, count)
      @units[unit] = EstimateMath.add(@units[unit], EstimateMath.clamp(count))
      self
    end

    def add_units(other)
      other.units.each_with_index { |count, index| @units[index] = EstimateMath.add(@units[index], count) unless count.zero? }
      self
    end

    def +(other) = dup.add_units(other)

    def repeat(count)
      count = EstimateMath.clamp(count)
      PlanEstimate.new(EstimateMath.mul(@rows, count), EstimateMath.mul(@logical, count),
                       @units.map { |units| EstimateMath.mul(units, count) })
    end
  end

  # A subtree's estimates in the renderer's pre-order. `nodes.first` is the root.
  class EstimatedTree
    attr_reader :nodes

    def initialize(root, children = [])
      @nodes = [root]
      children.each { |child| @nodes.concat(child.nodes) }
    end

    def root = @nodes.first

    # A parent that does `local` work of its own over this child.
    def wrap(rows, logical, local = {})
      estimate = root.dup
      estimate.rows = EstimateMath.clamp(rows)
      estimate.logical = EstimateMath.clamp(logical)
      local.each { |unit, count| estimate.add_unit(unit, count) }
      EstimatedTree.new(estimate, [self])
    end

    def add_unit(unit, count)
      root.add_unit(unit, count)
      self
    end
  end
end
