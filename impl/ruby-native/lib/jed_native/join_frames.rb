# frozen_string_literal: true

module JedNative
  # A join by column (ruby-runtime-compilation.md "Joins by column"). A frame is a run of joined rows that
  # holds the positions of its parts rather than their values: a column of it is gathered from the
  # relations when a program or a later step first reads it.
  module JoinFrames
    # The column lane cannot go on: a value would raise a SQL error, has no typed form or was left in
    # storage, or the rows would not fit. The row lanes then run the join.
    DECLINED = :jed_join_declined

    # A column gathered for one frame.
    class Gathered < BatchColumn
      def initialize(column, values, dense)
        @form, @scale, @widest, @values, @dense = column.form, column.scale, column.widest, values, dense
      end

      def stored? = false
      def bytes = 0
    end

    module_function

    def decline = throw(DECLINED)

    # The typed column of a batch, whose values must all be at hand.
    def typed(batch, ordinal)
      column = batch.column(ordinal)
      decline if column.nil? || column.stored?
      column
    end

    # Rows of a scan: `slots` of a batch or of a Side, or `count` of them from `first`.
    class ScanFrame
      attr_reader :length

      def initialize(batch, first, count, slots, offset)
        @batch, @first, @slots, @offset = batch, first, slots, offset
        @length = slots ? slots.length : count
        @columns = {}
      end

      def column(slot)
        @columns[slot] ||= begin
          column = JoinFrames.typed(@batch, slot - @offset)
          Gathered.new(column, part(column.values), column.dense)
        end
      end

      # What the values of a text or decimal column hold beside their slots, of all rows or those `at` some
      # positions. Every frame tells, and every side for all of its rows.
      def sizes(slot, at = nil)
        sizes = part(JoinFrames.typed(@batch, slot - @offset).sizes)
        at ? sizes.values_at(*at) : sizes
      end

      # The engine's values of a column, of all rows or those `at` some positions.
      def values(slot, at = nil)
        ordinal = slot - @offset
        JoinFrames.decline if @batch.stored?(ordinal)
        # Positions in a whole batch are its slots.
        return @batch.values(ordinal, at) if at && @slots.nil? && @first.zero?
        slots = @slots || (@first...@first + @length).to_a
        @batch.values(ordinal, at ? slots.values_at(*at) : slots)
      end

      private

      def part(values)
        return values.values_at(*@slots) if @slots
        @length == values.length ? values : values[@first, @length]
      end
    end

    # Rows of `base` beside rows of `side`. `picks` are the positions in `base`, nil for each of its rows
    # once, and `positions` those in `side`, whose own length stands for a row of NULLs. `extended` says
    # that there may be such rows.
    class JoinedFrame
      attr_reader :length, :picks, :positions

      def initialize(base, picks, side, positions, range, extended: false)
        @base, @picks, @side, @positions, @range, @extended = base, picks, side, positions, range, extended
        @length = positions.length
        @columns = {}
      end

      def column(slot) = @columns[slot] ||= @range.cover?(slot) ? side_column(slot) : base_column(slot)

      def sizes(slot, at = nil)
        return @base.sizes(slot, at && @picks ? @picks.values_at(*at) : at || @picks) unless @range.cover?(slot)
        sizes = @side.sizes(slot - @range.begin).values_at(*(at ? @positions.values_at(*at) : @positions))
        @extended ? sizes.map { |size| size || 0 } : sizes
      end

      def values(slot, at = nil)
        if @range.cover?(slot)
          return @side.values(slot - @range.begin, @positions.values_at(*at)) if at && !@extended
          values = @side.values(slot - @range.begin)
          return values.values_at(*(at ? @positions.values_at(*at) : @positions))
        end
        @base.values(slot, at && @picks ? @picks.values_at(*at) : at || @picks)
      end

      private

      # Array#values_at answers nil past the end, which is where the row of NULLs is.
      def side_column(slot)
        column = @side.column(slot - @range.begin)
        values = column.values.values_at(*@positions)
        Gathered.new(column, values, @extended ? !values.include?(nil) : column.dense)
      end

      def base_column(slot)
        column = @base.column(slot)
        return column unless @picks
        values = column.values.values_at(*@picks)
        Gathered.new(column, values, column.dense)
      end
    end

    # The rows of `side` that no row matched, beside NULLs.
    class UnmatchedFrame
      attr_reader :length

      def initialize(definitions, side, positions, range)
        @definitions, @side, @positions, @range = definitions, side, positions, range
        @length = positions.length
        @columns = {}
      end

      def column(slot)
        @columns[slot] ||= if @range.cover?(slot)
                             column = @side.column(slot - @range.begin)
                             Gathered.new(column, column.values.values_at(*@positions), column.dense)
                           else
                             definition = @definitions[slot]
                             form = ColumnForms.of(definition) || (:engine if ColumnForms.engine_values?(definition)) or JoinFrames.decline
                             BatchColumn.new(form, Array.new(@length), dense: false, scale: ColumnForms.fixed_scale(definition))
                           end
      end

      def sizes(slot, at = nil)
        return Array.new(at ? at.length : @length, 0) unless @range.cover?(slot)
        @side.sizes(slot - @range.begin).values_at(*(at ? @positions.values_at(*at) : @positions))
      end

      def values(slot, at = nil)
        return Array.new(at ? at.length : @length) unless @range.cover?(slot)
        @side.values(slot - @range.begin).values_at(*(at ? @positions.values_at(*at) : @positions))
      end
    end

    # Rows that a step looks up again and again: parts of the batches of a scan, one after another.
    class Side
      attr_reader :length

      def initialize
        @parts = []
        @length = 0
        @columns, @values, @sizes = {}, {}, {}
      end

      # Takes `slots` of a batch, or `count` of them from `first`.
      def add(batch, first, count, slots)
        return if (slots ? slots.length : count).zero?
        part = ScanFrame.new(batch, first, count, slots, 0)
        @parts << part
        @length += part.length
      end

      def append(parts)
        @parts.concat(parts)
        parts.each { |part| @length += part.length }
      end

      def column(ordinal)
        @columns[ordinal] ||= begin
          parts = @parts.map { |part| part.column(ordinal) }
          gathered = parts.length == 1 ? parts[0].values : parts.flat_map(&:values)
          parts.empty? ? EMPTY_COLUMN : Gathered.new(parts.max_by(&:widest), gathered, parts.all?(&:dense))
        end
      end

      def stored?(_ordinal) = false
      def sizes(ordinal) = @sizes[ordinal] ||= @parts.length == 1 ? @parts[0].sizes(ordinal) : @parts.flat_map { |part| part.sizes(ordinal) }

      # The engine's values of a column, of all rows or those at `slots`.
      def values(ordinal, slots = nil)
        return values(ordinal).values_at(*slots) if slots
        @values[ordinal] ||= @parts.length == 1 ? @parts[0].values(ordinal) : @parts.flat_map { |part| part.values(ordinal) }
      end
    end

    # The rows one frame looked up, each by its batch and slot. All are added before the first is read.
    class FoundRows
      attr_reader :batches, :slots

      def initialize(batches, slots)
        @batches, @slots = batches, slots
        @columns, @values, @sizes = {}, {}, {}
      end

      def add(batch, slot)
        @batches << batch
        @slots << slot
      end

      def length = @slots.length
      # A value left in storage is read when it is asked for.
      def stored?(_ordinal) = false
      def row(index) = @batches[index].row(@slots[index])
      def column(ordinal) = @columns[ordinal] ||= gather(ordinal)
      def values(ordinal, slots = nil)
        slots ? found_values(ordinal, slots) : @values[ordinal] ||= found_values(ordinal, (0...length))
      end

      def sizes(ordinal) = @sizes[ordinal] ||= found_sizes(ordinal)

      private

      def found_sizes(ordinal)
        batch = column = values = nil
        Array.new(length) do |index|
          unless @batches[index].equal?(batch)
            batch = @batches[index]
            column = batch.column(ordinal) or JoinFrames.decline
            values = column.values
          end
          column.size(values[@slots[index]])
        end
      end

      # The engine's values of the rows `slots`. Those in a row from one leaf are read together.
      def found_values(ordinal, slots)
        return slots.map { |slot| row(slot)[ordinal] } unless @batches[0].is_a?(LeafBatch)
        slots.chunk_while { |left, right| @batches[left].equal?(@batches[right]) }.flat_map { |run| @batches[run[0]].values(ordinal, @slots.values_at(*run)) }
      end

      # Lookups in a row mostly find the same batch, whose column is asked for once.
      def gather(ordinal)
        length = self.length
        values = Array.new(length)
        batch = source = widest = nil
        dense, index = true, 0
        while index < length
          unless @batches[index].equal?(batch)
            batch = @batches[index]
            column = JoinFrames.typed(batch, ordinal)
            widest = column if widest.nil? || column.widest > widest.widest
            dense &&= column.dense
            source = column.values
          end
          values[index] = source[@slots[index]]
          index += 1
        end
        widest ? Gathered.new(widest, values, dense) : EMPTY_COLUMN
      end
    end

    # The same where the rows themselves are at hand.
    class ListedRows
      attr_reader :rows

      def initialize(definitions, rows)
        @definitions, @rows = definitions, rows
        @columns = {}
      end

      def length = @rows.length
      def stored?(_ordinal) = false
      def row(index) = @rows[index]
      def sizes(ordinal) = column(ordinal).sizes

      def column(ordinal)
        @columns[ordinal] ||= begin
          column = ColumnForms.typed(@definitions[ordinal], values(ordinal))
          JoinFrames.decline if column.nil? || column.stored?
          column
        end
      end

      def values(ordinal, slots = nil) = slots ? slots.map { |slot| @rows[slot][ordinal] } : @rows.map { |row| row[ordinal] }
    end

    # Not frozen itself, since a column notes what it finds out about its values.
    EMPTY_COLUMN = BatchColumn.new(:integer, [].freeze, dense: true)
  end
end
