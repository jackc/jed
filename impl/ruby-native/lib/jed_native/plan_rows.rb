# frozen_string_literal: true

module JedNative
  # The rows one stage of a plan hands to the next (memory.md §5). A resident
  # buffer accounts for its rows under the columns the plan reads; when the
  # statement may spill, a spool takes its place.
  class RowBuffer
    include Enumerable

    attr_reader :rows, :owner, :mask

    # `mask` marks the columns whose payload counts; slots past it always do.
    def initialize(engine, columns: nil, mask: nil, rows: [], owner: engine.accounts_memory? ? engine.query_memory_owner : nil)
      @engine, @columns, @mask, @rows, @owner = engine, columns, mask, rows, owner
    end

    # Takes over rows whose reservation `owner` already holds, or rows that
    # hold none.
    def self.adopt(engine, rows, owner, columns: nil, mask: nil)
      new(engine, columns: columns, mask: mask, rows: rows, owner: owner)
    end

    def push(row)
      @engine.query_memory_add_row(@owner, row, @columns, @mask) if @owner
      @rows << row
      self
    end
    alias << push

    # Takes rows that measure `bytes` together.
    def append(rows, bytes)
      @engine.query_memory_add(@owner, bytes) if @owner
      @rows.concat(rows)
      self
    end

    def length = @rows.length
    def empty? = @rows.empty?
    def resident = @rows
    def each(&) = @rows.each(&)

    # The rows the block accepts; the others give up their reservation.
    def keep
      @rows = @rows.select do |row|
        accepted = yield row
        drop(row) unless accepted
        accepted
      end
      self
    end

    # Gives up the rows at the front that the block answers true for.
    def drop_while
      count = @rows.index do |row|
        next true unless yield row
        drop(row)
        false
      end
      @rows = @rows.drop(count || @rows.length) unless count == 0
      self
    end

    # The same for the rows at these places, which are in their order.
    def pick(places)
      return self if places.length == @rows.length
      kept = @rows.values_at(*places)
      if @owner
        following = 0
        @rows.each_with_index { |row, index| places[following] == index ? following += 1 : drop(row) }
      end
      @rows = kept
      self
    end

    # Appends each row's values to it, on the row's reservation.
    def extend_rows
      @rows = @rows.map do |row|
        values = yield row
        @engine.query_memory_add(@owner, values.sum { |value| LogicalMemory.value_bytes(value) }) if @owner
        row + values
      end
      self
    end

    # Appends the values of expressions over each row, each reserved before the
    # next is evaluated. `places` is where the plan keeps the programs that compute them together.
    def append_values(expressions, places = nil)
      return self if expressions.empty?
      if places && (columns = @engine.computed_columns(places, expressions, @rows, @owner))
        index = -1
        appended = columns.transpose
        @rows = @rows.map { |row| row + appended[index += 1] }
        return self
      end
      @rows = @rows.map do |row|
        values = expressions.map do |expression|
          value = @engine.evaluate(expression, row)
          @engine.query_memory_add(@owner, LogicalMemory.value_bytes(value, expression.type)) if @owner
          value
        end
        row + values
      end
      self
    end

    # Replaces the rows with a selection of them.
    def replace(rows, columns = @columns)
      if @owner
        @engine.query_memory_release(@owner)
        @engine.query_memory_add_rows(@owner, rows, columns, @mask)
      end
      @rows = rows
      self
    end

    # Rearranges or thins the rows without releasing what is dropped first.
    def arrange(rows)
      @rows = rows
      self
    end

    # Reserves the rows again under this buffer's own mask. Their `columns` tell which hold nothing beside their value.
    def remeasure(columns) = replace(@rows, columns)

    def drop(row)
      @engine.query_memory_release(@owner, @engine.query_memory_row_bytes(row, @columns, @mask)) if @owner
    end

    # The bytes that are held for its rows.
    def reserved = @owner ? @owner.bytes : 0

    def close
      @engine.query_memory_release(@owner) if @owner
    end
  end

  # A stage's rows in a file database: within work_mem they stay resident, and
  # past it, or past the statement's memory limit, they move to scratch. The
  # columns the plan never reads hold nothing.
  class SpooledRows
    include Enumerable

    def initialize(engine, mask: nil)
      @engine = engine
      @mask = mask unless mask.nil? || mask.all?
      @unread = mask.each_index.reject { |index| mask[index] } if @mask
      @spool = RowSpool.new(engine)
    end

    def push(row)
      @spool.push(pruned(row))
      self
    end
    alias << push

    # Takes rows that measure `bytes` together, or answers nil where they do not all stay in memory.
    def append(rows, bytes) = @spool.append(@mask ? rows.map { |row| pruned(row) } : rows, bytes)

    def rows = self
    def length = @spool.length
    def empty? = @spool.empty?
    def spilled? = @spool.spilled?
    def resident = @spool.resident
    def each(&) = @spool.each(&)
    def each_slice(count, &) = @spool.each_slice(count, &)

    # The rows the block accepts.
    def keep
      transform { |row, output| output.push(row) if yield row }
    end

    # Appends each row's values to it.
    def extend_rows
      transform { |row, output| output.push(row + yield(row)) }
    end

    # Takes rows that measure `bytes`, less than it may keep in memory.
    def hold(rows, bytes)
      @spool.hold(rows, bytes)
      self
    end

    # Takes over the rows of a resident buffer, which gives up its reservation
    # first.
    def take(buffer)
      buffer.close
      buffer.each { |row| push(row) }
      self
    end

    def reserved = @spool.resident_bytes
    def close = @spool.close

    private

    def transform
      output = RowSpool.new(@engine)
      @spool.each { |row| yield row, output }
      @spool.close
      @spool = output
      self
    rescue StandardError
      output&.close
      raise
    end

    def pruned(row)
      return row.to_a unless @mask
      return row if row.instance_of?(Array) && @unread.all? { |index| row[index].nil? }
      Array.new(row.length) { |index| row[index] if index >= @mask.length || @mask[index] }
    end
  end
end
