# frozen_string_literal: true

module JedNative
  # An equality at the head of the ON clause of a nested loop, such as `lower(a.name) = lower(b.name)` or
  # one between an integer and a decimal, for which the plan has no hash join. Each side reads the columns
  # of one input, so it is evaluated once for each row there, and a Hash finds the pairs that agree. The
  # rest of the clause runs over those. A pair owes what the loop owes for it: the equality, both sides,
  # and the size of the values compared.
  class LoopKeys
    EXACT = %w[i16 i32 i64 decimal].freeze
    TYPES = (EXACT + %w[text uuid boolean date time timestamp timestamptz]).freeze

    # What a row takes up in the table: a key, a position and the place of the next.
    ENTRY = MemorySchedule::ENTRY + 2 * MemorySchedule::VALUE

    # nil where the clause does not begin so. `range` are the slots of the relation that is joined.
    def self.open(engine, clause, range)
      steps = ColumnScans::ScanPlan.steps(clause)
      place = steps.index { |step| step.is_a?(Expression) }
      equality = steps[place]
      return unless equality.kind == :binary && equality.value == '='
      left, right = equality.args
      left, right = right, left if ColumnProgram.columns_read(left).any? { |slot| range.cover?(slot) }
      return unless TYPES.include?(left.type) && TYPES.include?(right.type) && (left.type == right.type || (EXACT.include?(left.type) && EXACT.include?(right.type)))
      return unless ColumnProgram.columns_read(left).then { |slots| !slots.empty? && slots.none? { |slot| range.cover?(slot) } }
      return unless ColumnProgram.columns_read(right).then { |slots| !slots.empty? && slots.all? { |slot| range.cover?(slot) } }
      return unless [left, right].all? { |side| engine.discard_safe?(side, outer: true) && !ColumnProgram.uncalled?(side) && !engine.volatile_expression?(side) }
      new(engine, left, right, range, steps.first(place).sum + CostSchedule::OPERATOR_EVAL, steps.drop(place + 1))
    end

    # The conditions after the equality, as ScanPlan has them.
    attr_reader :rest

    def initialize(engine, left, right, range, units, rest)
      @left, @right, @range, @units, @rest = left, right, range, units, rest
      @sized = left.type == 'text' || left.type == 'decimal' || right.type == 'decimal'
    end

    # The rows of `side`, the relation that is joined, by their value.
    def table(engine, side) = Table.new(evaluated(engine, @right, side, @range.begin), @units, @sized)

    def keys(engine, frame) = evaluated(engine, @left, frame, 0)

    # What one side of the equality has for each of some rows: its `keys`, the size of each value where the
    # comparison pays for it, and what evaluating it owes for all rows together.
    Side = Struct.new(:keys, :sizes, :owed)

    private

    # `source` holds the columns from slot `offset` on.
    def evaluated(engine, expression, source, offset)
      slots = ColumnProgram.columns_read(expression)
      columns = slots.map { |slot| source.values(slot - offset) }
      bare = expression.kind == :column && expression.collation.nil?
      owed = 0
      values = if bare then columns[0]
               else
                 row = Array.new(slots.max + 1)
                 made, owed = engine.evaluate_all_apart(expression, source.length) do |index|
                   slots.each_with_index { |slot, place| row[slot] = columns[place][index] }
                   row
                 end
                 made || JoinFrames.decline
               end
      Side.new(values.map { |value| key(value, expression.type) }, (values.map { |value| LoopKeys.size(value) } if @sized), owed)
    rescue Error
      # The loop may never come to that row.
      JoinFrames.decline
    end

    def key(value, type)
      return value if value.nil?
      case type
      when 'date' then value.days
      when 'time', 'timestamp', 'timestamptz' then value.micros
      when 'text' then value.instance_of?(String) ? value : String.new(value)
      when 'i16', 'i32', 'i64' then @sized ? Rational(value) : value
      when 'decimal' then value.to_r
      else value
      end
    end

    # What ScalarWork measures of a value that is compared.
    def self.size(value)
      case value
      when nil then nil
      when String then value.length
      when Integer then [value.zero? ? 0 : Decimal.digits(value), 0]
      else [value.zero? ? 0 : Decimal.digits(value.coefficient), value.scale]
      end
    end

    # The units a comparison owes beyond its own for two sizes.
    def self.size_units(left, right)
      return [left, right].min.then { |length| length > 1 ? length - 1 : 0 } if left.is_a?(Integer)
      gap = left[1] - right[1]
      first, second = left[0] - [gap, 0].min, right[0] + [gap, 0].max
      ScalarWork.digit_groups([first, second].max) - 1
    end

    # The rows of a relation by the value of its side.
    class Table
      # `rows` is the position of the first row of each value, and `following` that of the next with the same.
      attr_reader :rows, :following

      def initialize(side, units, sized)
        @length, @owed, @units = side.keys.length, side.owed, units
        @rows, @following = {}, Array.new(@length)
        (@length - 1).downto(0) do |position|
          key = side.keys[position]
          next if key.nil?
          @following[position] = @rows[key]
          @rows[key] = position
        end
        @sizes, @extra = side.sizes.compact.tally, {} if sized
      end

      # What the equality owes for some rows on the left, each beside every row here.
      def units(left)
        units = left.keys.length * (@length * @units + @owed) + left.owed * @length
        units += left.sizes.sum { |size| size.nil? ? 0 : @extra[size] ||= @sizes.sum { |other, count| count * LoopKeys.size_units(size, other) } } if @extra
        units
      end
    end
  end
end
