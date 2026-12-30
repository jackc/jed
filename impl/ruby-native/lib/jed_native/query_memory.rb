# frozen_string_literal: true

module JedNative
  # Logical ownership, deliberately independent of Ruby's allocator and GC.
  # Tokens move with buffers; releasing a token twice is harmless.
  class QueryMemoryAccount
    Owner = Struct.new(:bytes)
    attr_reader :used, :peak, :limit

    def initialize(limit, pending = 0)
      @limit, @used, @peak, @pending = limit, pending, pending, pending
    end

    def reserve(bytes)
      return false if bytes > @limit - @used
      @used += bytes
      @peak = @used if @used > @peak
      true
    end

    def release(bytes)
      @used = [@used - bytes, @pending].max
    end

    def pending=(bytes)
      @used += bytes - @pending
      @pending = bytes
      @peak = @used if @used > @peak
    end
  end

  module QueryMemory
    attr_accessor :max_query_memory_bytes
    attr_reader :query_memory_peak

    def initialize(max_query_memory_bytes: 0, **options)
      @max_query_memory_bytes = max_query_memory_bytes
      @query_memory_pending = 0
      @query_memory_versions = {}
      super(**options)
    end

    def run(statement, params = [])
      @query_memory = QueryMemoryAccount.new(@max_query_memory_bytes, @query_memory_pending) if @max_query_memory_bytes.positive?
      @query_memory_contexts = [] if @query_memory
      @query_memory_aggregate_owner = nil
      super
    ensure
      @query_memory_peak = @query_memory&.peak || 0
      @query_memory = nil
      @query_memory_contexts = nil
      unless @transaction
        @query_memory_pending = 0
        @query_memory_versions = {}
      end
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
        @query_memory_versions = {}
      elsif %i[commit rollback].include?(statement[:kind])
        @query_memory_pending, @query_memory_versions = 0, {}
        @query_memory.pending = 0 if @query_memory
      end
      query_memory_guard if @query_memory && @query_memory.used > @query_memory.limit
      result
    end

    def insert(statement)
      previous = @query_memory_materialize
      @query_memory_materialize = true if @query_memory && statement[:query]
      super
    ensure
      @query_memory_materialize = previous
    end

    # A query whose rows a write stores is collected before the write begins.
    def collected_source(query)
      previous = @query_memory_materialize
      @query_memory_materialize = true if @query_memory
      nested_execution { select(query) }
    ensure
      @query_memory_materialize = previous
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
      result = super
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
      rewrite = alter_rewrite(original, statement[:actions] || [])
      query_memory_release_records { |key| key[0] == name && (key[1] == :index ? !kept.include?(key[2]) : rewrite) }
      if rewrite
        written = written_rows(stored.merge(rows: [], rowids: [], next_rowid: 0), stored[:rows].map { |row| [nil, row] })
        codec = statistics_codec
        written.each_with_index do |write, index|
          charge_checked(write.compress_units * CostSchedule::VALUE_COMPRESS) if write.compress_units.positive?
          next if stored[:temporary]
          key = stored[:constraints].any? { |constraint| constraint[:kind] == :primary_key } ? write.new_key : codec.encode_int(8, stored[:rowids][index])
          stage_record([name, :primary, key], write.stored_bytes)
        end
      end
      stage_built_indexes(name, rebuilt) unless rebuilt.empty? || stored[:temporary]
      query_memory_check_pending
      result
    end

    def create_index(statement)
      original = @tables[statement[:table]]
      result = super
      stored = @tables[statement[:table]]
      stage_added_indexes(original, stored) if original && stored
      query_memory_check_pending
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
      query_memory_check_pending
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

    def explain_query(statement)
      result = super
      if @query_memory
        owner = query_memory_owner
        columns = result.column_types.map { |type| { type: type } }
        result.rows.each { |row| query_memory_add_row(owner, row, columns) }
      end
      result
    end

    def select(statement)
      return super unless @query_memory
      context = { statement: statement, depth: @query_memory_contexts.length, owners: [] }
      context[:vector_group] = fold_lane?(statement) || index_fold?(statement)
      @query_memory_contexts << context
      if context[:vector_group] && (statement[:group_by] || []).empty?
        # A whole-table lane opens its one group before it reads a row.
        group = query_memory_owner
        query_memory_add(group, MemorySchedule::ENTRY)
        query_memory_release(group)
      end
      result = super
      result
    ensure
      if context
        output = result&.instance_variable_get(:@native_memory_owner)
        context[:owners].each { |owner| query_memory_release(owner) unless owner.equal?(output) }
        @query_memory_contexts.pop
        @query_memory_contexts.last&.dig(:owners)&.push(output) if output
      end
    end

    def source_relation(source)
      relation = super
      return relation unless @query_memory
      mask = query_memory_mask(relation.columns)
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

    def query_memory_row_bytes(row, columns = nil, mask = nil)
      bytes = MemorySchedule::ROW + row.length * MemorySchedule::VALUE
      row.each_with_index do |value, index|
        bytes += LogicalMemory.payload(value, columns && columns[index]&.dig(:type)) if !mask || mask[index]
      end
      bytes
    end

    def query_memory_key_bytes(values, types = nil)
      values.each_with_index.sum { |value, index| LogicalMemory.value_bytes(value, types && types[index]) }
    end

    # A collated text[] key is one bytea: encoding.md §2.14's element-framed
    # array key over each element's sort key (memory.md §6.8).
    def collated_key_bytes(table, value)
      return table.sort_key(value) unless value.is_a?(ArrayValue)
      key = +''.b
      value.each { |item| key << (item.nil? ? "\x02".b : "\x01".b + table.sort_key(item).b) }
      key << "\x00".b
      dimensions = value.empty? ? [] : value.dimensions
      key << [dimensions.length].pack('C')
      dimensions.each_with_index do |length, axis|
        key << [length, (value.lower_bounds[axis] || 1) ^ -0x80000000].pack('NN')
      end
      key
    end

    def query_memory_collation_bytes(values, owner = nil)
      keys = values.filter_map do |value|
        label = CollationRules.label(value)
        Bytea.new(collated_key_bytes(label.table, value)) if !value.nil? && label&.table
      end
      if owner && !keys.empty?
        decorations = owner.instance_variable_get(:@native_collation_decorations) || []
        decorations.concat(keys)
        owner.instance_variable_set(:@native_collation_decorations, decorations)
      end
      keys.sum { |key| LogicalMemory.value_bytes(key, 'bytea') }
    end

    def query_memory_release(owner, bytes = nil)
      owner = owner.instance_variable_get(:@native_memory_owner) if owner.is_a?(Relation)
      return unless owner && owner.bytes.positive?
      amount = bytes ? [bytes, owner.bytes].min : owner.bytes
      @query_memory.release(amount)
      owner.bytes -= amount
      owner.remove_instance_variable(:@native_collation_decorations) if owner.bytes.zero? && owner.instance_variable_defined?(:@native_collation_decorations)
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

    # Releases a buffered relation and reserves the +rows+ of it that are kept.
    def query_memory_readmit(relation, rows)
      owner = relation.instance_variable_get(:@native_memory_owner) or return
      mask = relation.instance_variable_get(:@native_memory_mask)
      query_memory_release(owner)
      rows.each { |row| query_memory_add_row(owner, row, relation.columns, mask) }
    end

    def query_memory_filter(relation)
      owner = relation.instance_variable_get(:@native_memory_owner)
      mask = relation.instance_variable_get(:@native_memory_mask)
      rows = relation.rows.select do |row|
        accepted = yield row
        query_memory_release(owner, query_memory_row_bytes(row, relation.columns, mask)) unless accepted
        accepted
      end
      query_memory_transfer(relation, Relation.new(columns: relation.columns, rows: rows))
    end

    def query_memory_collect_result?
      @query_memory_contexts.length > 1 || @query_memory_materialize || @query_memory_contexts.last&.dig(:statement, :with)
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
      raise Error.new('54P05', "query memory exceeded the limit of #{@query_memory.limit} bytes")
    end

    def query_memory_check_pending
      if @query_memory
        @query_memory.pending = @query_memory_pending
        query_memory_guard if @query_memory.used > @query_memory.limit
      end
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
      query_memory_check_pending
    end

    def query_memory_storage_key(table, row, rowid, codec)
      statistics_storage_rows(table.merge(rows: [row], rowids: [rowid]), codec).first.first
    end

  end
  Engine.prepend(QueryMemory)
end
