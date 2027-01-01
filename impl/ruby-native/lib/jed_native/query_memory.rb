# frozen_string_literal: true

module JedNative
  # Logical ownership, deliberately independent of Ruby's allocator and GC.
  # Tokens move with buffers; releasing a token twice is harmless.
  class QueryMemoryAccount
    Owner = Struct.new(:bytes)
    attr_reader :used, :limit
    # A discarded attempt gives its peak back (cost.md §6.1).
    attr_accessor :peak

    def self.exceeded(limit) = Error.new('54P05', "query memory exceeded the limit of #{limit} bytes")

    def initialize(limit, pending = 0)
      @limit, @used, @peak, @pending = limit, pending, 0, pending
    end

    def reserve(bytes)
      # A lane that adds up what a block holds may find nothing, where another reserves nothing at all.
      return true if bytes.zero?
      return false if bytes > @limit - @used
      @used += bytes
      @peak = @used if @used > @peak
      true
    end

    def release(bytes)
      @used = [@used - bytes, @pending].max
    end

    # The pending writes this account holds, after a statement gave some back.
    def pending=(bytes)
      @used += bytes - @pending
      @pending = bytes
    end

    # Holds the pending writes after a write phase: false, and nothing held, when
    # their growth does not fit (memory.md §7.3).
    def sync_pending(bytes)
      return false if bytes > @pending && !reserve(bytes - @pending)
      @used -= @pending - bytes if bytes < @pending
      @pending = bytes
      true
    end

    # Whether the transaction's pending writes alone fit, at the end of a statement.
    def settle(bytes)
      @peak = bytes if bytes > @peak
      bytes <= @limit
    end

    # The bytes reserved beside the pending writes.
    def held = @used - @pending
  end

  module QueryMemory
    TRANSACTION_CONTROL = %i[begin commit rollback savepoint rollback_to release].freeze
    attr_accessor :max_query_memory_bytes

    def initialize(max_query_memory_bytes: 0, **options)
      @max_query_memory_bytes = max_query_memory_bytes
      @query_memory_pending = 0
      @query_memory_versions = {}
      super(**options)
    end

    def run(statement, params = [])
      open_statement_memory
      super
    ensure
      close_statement_memory
      unless @transaction
        @query_memory_pending = 0
        @query_memory_versions = {}
      end
    end

    # The account of the statement that starts, if there is a limit.
    def open_statement_memory
      @query_memory = (QueryMemoryAccount.new(@max_query_memory_bytes, @query_memory_pending) if @max_query_memory_bytes.positive?)
      @query_memory_contexts, @underway.query_memory_retained = @query_memory && [], @query_memory && []
      @query_memory_aggregate_owner = nil
    end

    def close_statement_memory
      @query_memory = @query_memory_contexts = @underway.query_memory_retained = nil
    end

    def snapshot
      super + [{ native_memory_snapshot: true, pending: @query_memory_pending, versions: @query_memory_versions.dup }]
    end

    def restore(state)
      if state.last.is_a?(Hash) && state.last[:native_memory_snapshot]
        memory = state.last
        @query_memory_pending = memory[:pending]
        @query_memory_versions = memory[:versions].dup
        @query_memory.pending = @query_memory_pending if @query_memory
        super(state[0...-1])
      else
        super
      end
    end

    def dispatch(statement)
      result = super
      if %i[savepoint rollback_to release].include?(statement[:kind])
        # A savepoint's older versions remain live even when its current key is replaced.
        versions, @query_memory_versions = @query_memory_versions, {}
        versions.each { |key, bytes| stage_earlier(key, bytes) }
      elsif %i[commit rollback].include?(statement[:kind])
        @query_memory_pending, @query_memory_versions = 0, {}
        @query_memory.pending = 0 if @query_memory
      end
      result
    end

    def insert(statement)
      previous = @underway.query_memory_materialize
      @underway.query_memory_materialize = true if @query_memory && statement[:query]
      super
    ensure
      @underway.query_memory_materialize = previous
    end

    # A query whose rows a write stores is collected before the write begins.
    def collected_source(query)
      previous = @underway.query_memory_materialize
      @underway.query_memory_materialize = true if @query_memory
      select_source(query)
    ensure
      @underway.query_memory_materialize = previous
    end

    # Every write pays row_write and its compression attempts at one point
    # (cost.md §2 "Calibration"): after validation and before RETURNING, except
    # that a DELETE projects RETURNING first.
    def project_mutation(statement, table, operation, changes, scope, expressions, columns, rows_paid: false, &returning)
      written = written_rows(table, changes)
      charge_row_writes(changes, written, rows_paid: rows_paid) unless operation == :delete
      result = super(statement, table, operation, changes, scope, expressions, columns, &returning)
      charge_row_writes(changes, written) if operation == :delete
      if operation == :insert
        operation = :insert_batch if rows_paid
        operation = :upsert if statement[:on_conflict]
      end
      operation = update_operation(table, assigned_ordinals(@plan_run.write.assignments)) if operation == :update
      stage_table_writes(table, written, operation)
      result
    end

    def charge_row_writes(changes, written, rows_paid: false)
      rows = rows_paid ? 0 : changes.length
      debit(rows * CostSchedule::ROW_WRITE + written.sum { |write| write.compress_units } * CostSchedule::VALUE_COMPRESS)
      guard
    end

    def create_table(statement)
      existed = @tables.key?(statement[:name])
      result = super
      stored = @tables[statement[:name]]
      if !existed && stored && !stored[:rows].empty?
        empty = stored.merge(rows: [], rowids: [], next_rowid: 0)
        changes = stored[:rows].map { |row| [nil, row] }
        written = written_rows(empty, changes)
        charge_row_writes(changes, written)
        stage_table_writes(empty, written, :insert)
      end
      result
    end

    def alter_table(statement)
      original = @tables[statement[:name]]
      @underway.rewritten_rows = nil
      result = super
      written, @underway.rewritten_rows = @underway.rewritten_rows, nil
      name = statement[:action] == :rename ? statement[:new_name] : statement[:name]
      stored = @tables[name]
      return result unless original && stored
      constraint = statement.values_at(:column, :new_name) if statement[:action] == :rename_constraint
      if name != original[:name] || constraint
        @query_memory_versions = @query_memory_versions.to_h do |key, bytes|
          next [key, bytes] unless key[0] == original[:name]
          key = [name, *key.drop(1)]
          key[2] = constraint[1] if constraint && key[1] == :index && key[2] == constraint[0]
          [key, bytes]
        end
      end
      return result if statement[:action]
      rebuilt = rebuilt_index_names(stored)
      kept = catalog_indexes(stored).map { |index| index[:name] } - rebuilt
      query_memory_release_records { |key| key[0] == name && (key[1] == :index ? !kept.include?(key[2]) : written) }
      if written && !stored[:temporary]
        codec = statistics_codec
        written.each_with_index do |write, index|
          key = stored[:constraints].any? { |constraint| constraint[:kind] == :primary_key } ? write.new_key : codec.encode_int(8, stored[:rowids][index])
          stage_record([name, :primary, key], write.stored_bytes)
        end
      end
      stage_built_indexes(name, rebuilt) unless rebuilt.empty? || stored[:temporary]
      result
    end

    def create_index(statement)
      original = @tables[statement[:table]]
      result = super
      stored = @tables[statement[:table]]
      stage_added_indexes(original, stored) if original && stored
      result
    end

    # A rebuilt index is written whole.
    def reindex(statement)
      targets = reindex_targets(statement).map { |stored, indexes| [stored[:name], indexes.map { |index| index[:name] }] }
      result = super
      targets.each do |name, indexes|
        next if indexes.empty? || @tables[name][:temporary]
        query_memory_release_records { |key| key[0] == name && key[1] == :index && indexes.include?(key[2]) }
        stage_built_indexes(name, indexes)
      end
      result
    end

    def drop_index(statement)
      before = @tables.dup
      result = super
      before.each do |name, original|
        stored = @tables[name]
        next unless stored
        removed = catalog_indexes(original).map { |index| index[:name] } - catalog_indexes(stored).map { |index| index[:name] }
        query_memory_release_records { |key| key[0] == name && key[1] == :index && removed.include?(key[2]) }
      end
      result
    end

    def truncate(statement)
      names = truncate_tables(statement)
      result = super
      query_memory_forget_tables(names)
      result
    end

    def drop_table(statement)
      names = statement[:names] || [statement[:name]]
      result = super
      query_memory_forget_tables(names)
      result
    end

    # EXPLAIN ANALYZE counts the statement's rows and drops them (memory.md §5.3).
    # A read has given back everything it held by then.
    def drained_result(statement)
      before = @query_memory&.held
      cursor, @native_cursor = @native_cursor, nil
      result = read_result(statement) { yield }
      if @query_memory
        released = if read_statement?(statement) then @query_memory.held - before
                   else result.rows.sum { |row| LogicalMemory.row_bytes(row) }
                   end
        @query_memory.release(released)
      end
      result
    ensure
      @native_cursor = cursor
    end

    def explain_query(statement)
      result = super
      if @query_memory
        owner = query_memory_owner
        columns = result.column_types.map { |type| { type: type } }
        result.rows.each { |row| query_memory_add_row(owner, row, columns) }
      end
      result
    end

    def source_relation(source)
      relation = super
      return relation unless @query_memory
      mask = @underway.relation_mask || query_memory_mask(relation.columns)
      binding = source[:kind] == :table && !source[:database] && @ctes[source[:name]]
      if binding && (!binding.respond_to?(:query) || !binding.query)
        # A materialized CTE owns its body and every reference owns a copy.
        query_memory_relation(relation, mask: mask, copy: true)
      else
        query_memory_relation(relation, mask: mask)
      end
    end

    def query_memory_owner
      owner = QueryMemoryAccount::Owner.new(0)
      @query_memory_contexts&.last&.dig(:owners)&.push(owner)
      owner
    end

    # The rows of a folded subquery or of a write's source stay reserved until the statement ends (memory.md §5.3).
    def retain_for_statement(relation)
      owner = relation.instance_variable_get(:@native_memory_owner)
      if owner && @underway.query_memory_retained
        @query_memory_contexts.last&.dig(:owners)&.delete_if { |held| held.equal?(owner) }
        @underway.query_memory_retained << owner
      end
      relation
    end

    def query_memory_add(owner, bytes)
      return if bytes.zero?
      unless @query_memory.reserve(bytes)
        query_memory_guard
      end
      owner.bytes += bytes
    end

    def query_memory_add_row(owner, row, columns = nil, mask = nil)
      query_memory_add(owner, query_memory_row_bytes(row, columns, mask))
    end

    # `mask` marks the columns whose payload counts. Appended slots lie past it and count.
    def query_memory_row_bytes(row, columns = nil, mask = nil)
      bytes = MemorySchedule::ROW + row.length * MemorySchedule::VALUE
      if row.is_a?(LoadedOnDemand)
        row.length.times do |index|
          next if mask && index < mask.length && !mask[index]
          bytes += row.large_bytes(index) || LogicalMemory.payload(row[index], columns && columns[index]&.dig(:type))
        end
        return bytes
      end
      index, count = 0, row.length
      while index < count
        value = row[index]
        unless value.nil? || value.is_a?(Integer) || mask && index < mask.length && !mask[index]
          bytes += LogicalMemory.payload(value, columns && columns[index]&.dig(:type))
        end
        index += 1
      end
      bytes
    end

    # Reserves rows of one buffer, at once where all of them fit.
    def query_memory_add_rows(owner, rows, columns = nil, mask = nil)
      if columns && rows.first&.length == columns.length
        bytes = query_memory_rows_bytes(rows, columns, mask)
        return query_memory_add(owner, bytes) if query_memory_room?(bytes)
      end
      rows.each { |row| query_memory_add_row(owner, row, columns, mask) }
    end

    # The same for all of `rows` together.
    def query_memory_rows_bytes(rows, columns, mask = nil)
      # Looking at the types pays from a few rows on.
      return rows.sum { |row| query_memory_row_bytes(row, columns, mask) } if rows.length < 8
      types = columns.map { |column| column[:type] }
      sized = types.each_index.reject { |index| mask && index < mask.length && !mask[index] || JoinFootprint::SIZELESS.include?(types[index]) }
      return rows.sum { |row| query_memory_row_bytes(row, columns, mask) } unless sized.empty? || rows.all? { |row| row.instance_of?(Array) }
      rows.length * (MemorySchedule::ROW + types.length * MemorySchedule::VALUE) +
        sized.sum { |index| LogicalMemory.payloads(rows.map { |row| row[index] }, types[index]) }
    end

    # The bytes of the values at some positions of rows, which have these types.
    def query_memory_values_bytes(rows, positions, types)
      rows.length * positions.size * MemorySchedule::VALUE + positions.each_with_index.sum do |position, index|
        next 0 if JoinFootprint::SIZELESS.include?(types[index])
        LogicalMemory.payloads(rows.map { |row| row[position] }, types[index])
      end
    end

    # Reserves a value of one type for each row of a buffer, at once where all of them fit.
    def query_memory_add_values(owner, values, type)
      bytes = values.length * MemorySchedule::VALUE + LogicalMemory.payloads(values, type)
      return query_memory_add(owner, bytes) if query_memory_room?(bytes)
      values.each { |value| query_memory_add(owner, LogicalMemory.value_bytes(value, type)) }
    end

    # Whether an owner could take that many bytes more.
    def query_memory_room = @query_memory.limit - @query_memory.used
    def query_memory_room?(bytes) = bytes <= query_memory_room

    # What could be held for a moment beside what is held now without raising the peak.
    def query_memory_free = @query_memory.peak - @query_memory.used

    def query_memory_key_bytes(values, types = nil)
      values.each_with_index.sum { |value, index| LogicalMemory.value_bytes(value, types && types[index]) }
    end

    # A collated text[] key is one bytea: encoding.md §2.14's element-framed
    # array key over each element's sort key (memory.md §6.8).
    def collated_key_bytes(table, value)
      return table.sort_key(value.is_a?(Bpchar) ? value.stripped : value) unless value.is_a?(ArrayValue)
      stored = { elements: value, dims: value.empty? ? [] : value.dimensions, lbounds: value.lower_bounds }
      statistics_codec.encode_array_key(value.element_type, stored, table.name)
    end

    # The sort keys that decorate one row's collated values (memory.md §6.8).
    def query_memory_collation_bytes(values, labels)
      values.each_with_index.sum do |value, index|
        table = collation_table(value, labels[index])
        table ? MemorySchedule::VALUE + collated_key_bytes(table, value).bytesize : 0
      end
    end

    # An empty array carries no label of its own: its slot names the collation.
    def collation_table(value, label)
      return unless value.is_a?(String) && !value.is_a?(Bytea) || value.is_a?(Bpchar) || value.is_a?(ArrayValue)
      (label || CollationRules.label(value))&.table
    end

    def expression_labels(expressions) = expressions.map { |expression| expression.instance_variable_get(:@native_collation) }

    # Reserves bytes that may be refused without ending the statement.
    def query_memory_try(owner, bytes)
      return true unless owner
      @query_memory.reserve(bytes) && (owner.bytes += bytes)
    end

    def query_memory_release(owner, bytes = nil)
      owner = owner.instance_variable_get(:@native_memory_owner) if owner.is_a?(Relation)
      return unless owner && owner.bytes.positive?
      amount = bytes ? [bytes, owner.bytes].min : owner.bytes
      @query_memory.release(amount)
      owner.bytes -= amount
    end

    def query_memory_attach(relation, owner, mask = nil)
      relation.instance_variable_set(:@native_memory_owner, owner)
      relation.instance_variable_set(:@native_memory_mask, mask)
      relation
    end

    def query_memory_transfer(from, to)
      query_memory_attach(to, from.instance_variable_get(:@native_memory_owner), from.instance_variable_get(:@native_memory_mask))
    end

    def query_memory_relation(relation, mask: nil, copy: false)
      return relation if @query_memory_contexts&.last&.dig(:vector_group)
      existing = relation.instance_variable_get(:@native_memory_owner)
      return relation if existing && !copy
      owner = query_memory_owner
      relation.rows.each { |row| query_memory_add_row(owner, row, relation.columns, mask) }
      query_memory_attach(relation, owner, mask)
    end

    def query_memory_collect_result?
      # A read that writes, through nextval, runs to its end before its first row leaves it.
      @query_memory_contexts.length > 1 || @underway.query_memory_materialize || !@native_root_read || @query_memory_contexts.last&.dig(:statement, :with)
    end

    def query_memory_mask(columns)
      statement = @query_memory_contexts&.last&.dig(:statement)
      return Array.new(columns.length, true) unless statement
      mask = Array.new(columns.length, false)
      visit = lambda do |node|
        case node
        when Array then node.each { |child| visit.call(child) }
        when Hash
          next if node[:kind] == :call && node[:name] == 'count' && node[:args]&.all? { |argument| argument[:kind] == :star }
          if %i[column star].include?(node[:kind])
            columns.each_with_index do |column, index|
              mask[index] = true if (!node[:table] || node[:table] == column[:table]) && (node[:kind] == :star || node[:name] == column[:name])
            end
          else
            node.each_value { |child| visit.call(child) }
          end
        end
      end
      visit.call(statement)
      mask
    end

    def query_memory_guard
      guard
      raise QueryMemoryAccount.exceeded(@query_memory.limit)
    end

    # The check after a write phase of a DML step. The writes of DDL are checked once, with the statement
    # (memory.md §7.3).
    def query_memory_check_pending
      query_memory_guard if @query_memory && !@query_memory.sync_pending(@query_memory_pending)
    end

    # The check after each successful statement but transaction control (memory.md §7.3). A read's
    # reservations have already had to fit beside the pending writes.
    def check_statement_memory(statement)
      return if !@query_memory || @native_root_read || TRANSACTION_CONTROL.include?(statement[:kind])
      query_memory_guard unless @query_memory.settle(@query_memory_pending)
    end

    def query_memory_release_records
      @query_memory_versions.delete_if do |key, bytes|
        released = yield key
        @query_memory_pending -= bytes if released
        released
      end
    end

    def query_memory_forget_tables(names)
      query_memory_release_records { |key| names.include?(key[0]) }
    end

  end
  Engine.prepend(QueryMemory)
end
