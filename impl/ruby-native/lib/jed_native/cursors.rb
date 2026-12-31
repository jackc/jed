# frozen_string_literal: true

module JedNative
  # Fiber suspension preserves the executor's ensure scopes, spill files and
  # live memory account between pulls. It does not run SQL on another thread.
  class CursorClosed < Exception; end

  class CursorOutput < Array
    def initialize(engine, columns)
      @engine, @columns, @count = engine, columns, 0
    end
    def <<(row)
      @count += 1
      @engine.cursor_yield(row, @columns)
      self
    end
    # Takes rows that are already projected. Each is paid for as it is delivered: one unit when `priced`,
    # which stops before the row a ceiling refuses, or what `prices` says, which are known to fit. A row
    # leaves only while `spare` units are left after it. `release` gives up what the statement holds for some.
    def append(rows, priced: false, prices: nil, spare: 1, release: nil)
      index = 0
      while index < rows.length
        taken = [rows.length - index, BATCH].min
        if priced
          taken = [taken, @engine.cost_headroom - spare].min
          next @engine.charge_checked if taken < 1
        end
        @count += taken
        @engine.cursor_yield_all(rows[index, taken], @columns, prices ? prices[index, taken] : priced && ONE_EACH, spare, release)
        index += taken
      end
    end
    BATCH = 256
    ONE_EACH = Array.new(BATCH, 1).freeze

    def length = @count
    alias size length
    def empty? = @count.zero?
  end

  module CursorExecution
    CURSOR_KINDS = %i[select values setop set_operation with].freeze

    # A statement the query API would read through a cursor: its root SELECT
    # keeps the cursor's projection schedule under every API (root_output?).
    def run(statement, params = [])
      read_result(statement) { super(statement, params) }
    end

    def read_result(statement)
      previous = @native_root_read
      @native_root_read = read_statement?(statement)
      yield
    ensure
      @native_root_read = previous
    end

    def read_statement?(statement)
      statement.is_a?(Hash) && CURSOR_KINDS.include?(statement[:kind]) &&
        !Session.statement_writes?(statement) && !writes_through_view?(statement)
    end

    # Runs a cursor's statement. One that has run before under the same catalog, and whose kept plan serves
    # these parameters, has passed every check `run` and `dispatch` make of it, so its plan runs directly.
    # Its parameters are bound and its privileges checked by the time a cursor calls this.
    def read(statement, params)
      kept = current_plans(statement) if @native_execution_plans[statement]&.admitted && plain_read?
      custom = kept&.serving(params)
      return read_kept(statement, params, custom.plan) if custom
      run(statement, params)
    end

    # Host functions and a captured plan take the whole way.
    def plain_read?
      @captured_read.nil? && host_registry.empty? && HostRegistry.current.empty?
    end

    KeptRead = Struct.new(:plan, :profile)

    def read_kept(statement, params, plan)
      check_service_roles
      cost_exhausted if @lifetime_max_cost.positive? && @session_cost.total >= @lifetime_max_cost
      @cost, @scalar_bytes, @params = 0, 0, params
      open_statement_memory
      @underway.cursor_statement_clock, @native_cursor_tx_clock = @statement_clock, false
      @statement_clock, @uuid_counter = nil, 0
      @underway.running_statement = statement
      @subquery_hoists, @initplan_values = {}.compare_by_identity, {}.compare_by_identity
      @underway.regex_charged, @underway.regex_programs, @underway.regex_dispatch_active = {}.compare_by_identity, {}.compare_by_identity, true
      @native_root_read = true
      @captured_read = KeptRead.new(plan)
      select(statement)
    ensure
      close_statement_memory
      @subquery_hoists = @initplan_values = @underway.converted_members = @underway.member_positions = @underway.listed_members = nil
      @underway.regex_dispatch_active = @native_root_read = false
    end

    # The body of a view a query reads may advance a sequence (views.md §4.1).
    def writes_through_view?(statement)
      return false if @views.empty?
      statement = statement[:statement] if statement[:kind] == :explain && statement[:analyze]
      return false unless CURSOR_KINDS.include?(statement[:kind])
      pending, seen = [statement], {}
      while (query = pending.pop)
        view_references(query).each do |source|
          next if seen[source[:name]] || (view = @views[source[:name]]).nil?
          seen[source[:name]] = true
          return true if Session.statement_writes?(view[:query])
          pending << view[:query]
        end
      end
      false
    end

    def cursor_metadata(statement)
      ast = bind_relation_fields(route_domains(statement))
      validate_cte_structure(ast, true)
      @kept.cursor_metadata ||= {}.compare_by_identity
      entry = @kept.cursor_metadata[ast]
      unless entry && parameter_binding_schema_current?(entry[0]) &&
             entry[1][0] == @environment && entry[1][1] == timezone && entry[1][2] == default_collation
        binding = ParameterBindings.new(self, ast)
        binding.resolve
        previous, resolving = @native_binding_types, @resolving_cursor_columns
        # A literal converted while typing the columns is charged when the cursor runs.
        cost, lifetime = @cost, @session_cost.total
        begin
          @native_binding_types = binding.types
          @resolving_cursor_columns = true
          columns = (planned_columns(ast) if binding.count.zero?) || query_metadata(ast)[:columns]
        ensure
          @cost, @session_cost.total = cost, lifetime
          @resolving_cursor_columns = resolving
          @native_binding_types = previous
        end
        StatementMemory.make_room(@kept.cursor_metadata, ast)
        entry = @kept.cursor_metadata[ast] = [parameter_binding_schema,
          [@environment, timezone, default_collation], [ast, binding, columns].freeze]
      end
      entry[2]
    end

    # The columns of a query that no parameter waits for, from the plan it will run with. A query that does
    # not plan leaves its error to the ways that report it in order.
    def planned_columns(statement)
      return if statement[:kind] != :select || (statement[:from] || []).empty? || statement[:into] || statement[:plan_request]
      return if labeled_collations? || !@outer.empty? || !@ctes.empty? || !host_registry.empty? || !HostRegistry.current.empty?
      params, @params = @params, []
      plan = with_query_shapes { execution_plan(statement) }
      plan = plan.body while plan.is_a?(QueryPlan::WithPlan)
      plan.columns
    rescue Error
      nil
    ensure
      @params = params if params
    end

    def select(statement)
      @cursor_select_depth = (@cursor_select_depth || 0) + 1 if @native_cursor
      root = @native_cursor && @cursor_select_depth == 1
      # The same root/WITH tracking without a cursor, so the statement's
      # projection schedule does not depend on the host API (root_output?).
      @underway.select_depth = (@underway.select_depth || 0) + 1
      previous_root_buffered = @underway.root_buffered
      @underway.root_buffered = true if @underway.select_depth == 1 && statement[:with]
      previous_buffered = @underway.cursor_buffered_output
      # WITH owns its final result until the body has completed. Preserve that
      # buffered drive, including its output reservations, before yielding it.
      @underway.cursor_buffered_output = true if root && statement[:with]
      result = super
      if root && !result.rows.is_a?(CursorOutput)
        cursor_buffered_result(result)
      else
        result
      end
    ensure
      @underway.cursor_buffered_output = previous_buffered
      @cursor_select_depth -= 1 if @native_cursor
      @underway.root_buffered = previous_root_buffered
      @underway.select_depth -= 1
    end
    def cursor_output? = @native_cursor && @cursor_select_depth == 1 && !@underway.cursor_buffered_output
    def root_output? = cursor_output? || !@native_cursor && @native_root_read && @underway.select_depth == 1 && !@underway.root_buffered
    def cursor_output(columns) = cursor_output? ? CursorOutput.new(self, columns) : []
    def cursor_yield(row, columns)
      @native_cursor_emitted = true
      @native_cursor.accept_row(row, columns)
    end
    def cursor_yield_all(rows, columns, prices, spare, release)
      @native_cursor_emitted = true
      @native_cursor.accept_rows(rows, columns, prices, spare, release)
    end
    def cursor_buffered_result(relation)
      rows = relation.rows
      owner = relation.instance_variable_get(:@native_memory_owner)
      mask = relation.instance_variable_get(:@native_memory_mask)
      relation.rows = output = CursorOutput.new(self, relation.columns)
      # A buffered row transfers out of the engine before a collecting host admits its copy.
      if @query_memory && owner
        even = MemorySchedule::ROW + relation.columns.length * MemorySchedule::VALUE if relation.columns.all? { |column| JoinFootprint::SIZELESS.include?(column[:type]) }
        release = ->(taken) { query_memory_release(owner, even ? taken.length * even : taken.sum { |row| query_memory_row_bytes(row, relation.columns, mask) }) }
      end
      return relation.tap { output.append(rows) } unless release
      output.append(rows.shift(CursorOutput::BATCH), release: release) until rows.empty?
      relation
    ensure
      query_memory_release(owner) if @query_memory && owner
    end
    def query_memory_collect_result?
      return false if cursor_output? && @native_root_read
      super
    end
  end
  Engine.prepend(CursorExecution)

  class Rows
    include Enumerable
    attr_reader :columns, :column_types
    alias column_names columns
    SHARED_CACHES = %i[@native_execution_plans @native_lasting_writes @native_select_plans @native_compiled_arguments @native_compiled_aggregates @native_compiled_relations @native_compiled_join_predicates
                       @native_cte_validation @native_table_parts @native_insert_parts].freeze
    # What a statement or a session setting changes in place. A cursor's engine has its own copy of these and
    # of the catalogs. Every other value is only ever replaced, or is a cache that both may fill.
    COPIED_STATE = %i[@attachments @memory_domains @storage_limits @ctes @outer @privilege_grants @privilege_revokes
                      @query_memory_versions @host_batch_stack @sequence_session].freeze

    def initialize(session, statement, params)
      @session, @database = session, session.database
      # The statement clock starts here: a clock read while typing the cursor
      # (a clock literal an arm adopts) is the statement's read, carried into the copy.
      session.engine.native_statement_clock
      ast, binding, metadata = session.engine.cursor_metadata(statement.tree)
      bound = binding.admit(params)
      prebound_types = binding.types if binding.reusable_bound_values?(params)
      params = bound if prebound_types && bound
      SHARED_CACHES.each do |name|
        next if session.engine.instance_variable_defined?(name)
        cache = %i[@native_table_parts @native_compiled_arguments @native_compiled_aggregates @native_compiled_relations @native_compiled_join_predicates].include?(name) ? {} : {}.compare_by_identity
        session.engine.instance_variable_set(name, cache)
      end
      @engine = session.engine.dup
      COPIED_STATE.each do |name|
        value = @engine.instance_variable_get(name)
        @engine.instance_variable_set(name, value.dup) if value
      end
      SharedDatabase::CATALOGS.each do |name|
        values = session.engine.instance_variable_get(name)
        # Reads never mutate published table/view descriptors. Their containers
        # remain private, while unchanged descriptors retain plan identity.
        @engine.instance_variable_set(name, name == :@sequences ? values.transform_values(&:dup) : values.dup)
      end
      # A cursor opened in a block shares the block's transaction clock.
      @engine.instance_variable_set(:@native_cursor_tx_clock, true)
      @engine.instance_variable_set(:@transaction, nil)
      @engine.instance_variable_set(:@savepoints, [])
      @engine.instance_variable_set(:@dirty, false)
      @engine.instance_variable_set(:@closed, false)
      @engine.instance_variable_set(:@native_cursor, self)
      @engine.instance_variable_set(:@cost, 0)
      @engine.instance_variable_set(:@native_cursor_emitted, false)
      @engine.instance_variable_set(:@cursor_select_depth, 0)
      unless prebound_types
        binding = binding.dup
        binding.instance_variable_set(:@engine, @engine)
        @engine.instance_variable_set(:@native_binding_plans, { ast => [@engine.parameter_binding_schema, binding] }.compare_by_identity)
      end
      @columns = metadata.map { |column| column[:name].dup }
      @column_types = metadata.map { |column| Types.result_name(column[:type]) }
      @engine.send(:authorize_node, ast, {}, true, []) unless @engine.unrestricted_capabilities?
      @closed, @collecting, @cached_rows = false, false, nil
      @block_bound = session.engine.transaction_open?
      @database.shared_cursor_pin(self, session)
      session.register_cursor(self)
      @fiber = Fiber.new do
        begin
          if prebound_types
            @engine.instance_variable_set(:@native_binding_types, prebound_types)
            @engine.instance_variable_set(:@native_binding_active, true)
          end
          result = prebound_types ? @engine.read(ast, params) : @engine.run(ast, params)
          unless @engine.instance_variable_get(:@native_cursor_emitted)
            result.rows.each { |row| accept_row(row, result.columns.zip(result.column_types).map { |name, type| { name: name, type: type } }) }
          end
        rescue CursorClosed
          # Closing a read cursor discards unread output without failing its block.
        rescue Exception => error
          fail_block
          @engine.complete_error(error, ast) if error.is_a?(Error)
          raise
        ensure
          if prebound_types
            @engine.instance_variable_set(:@native_binding_types, nil)
            @engine.instance_variable_set(:@native_binding_active, false)
          end
          finish
        end
        nil
      end
    end

    def own_session! = (@owns_session = true; self)
    def collecting? = @collecting
    def block_bound? = @block_bound

    # An error while a cursor of a block runs aborts that block.
    def fail_block
      @session.engine.instance_variable_set(:@failed, true) if @block_bound && @session&.engine&.transaction_open?
    end

    def closed? = @closed
    def cost
      settle
      @engine ? @engine.cost : @final_cost
    end

    # Pays for the rows taken since the last payment, and gives up what the statement held for them. Whoever
    # reads the meter of the cursor or its session calls this first.
    def settle
      ready = @ready
      return unless ready&.paid && ready.paid < ready.position
      taken = ready.position - ready.paid
      @engine.debit(ready.prices.equal?(CursorOutput::ONE_EACH) ? taken : ready.prices[ready.paid, taken].sum) if ready.prices
      ready.release&.call(ready.rows[ready.paid, taken])
      ready.paid = ready.position
    end

    def rows_affected = nil
    def accept_row(row, columns)
      collect(row, columns) if @collecting
      describe(columns) unless @row_type
      delivered = detach(row)
      @captured_plan ? @captured_plan.profile.suspend { Fiber.yield(delivered) } : Fiber.yield(delivered)
    end

    # A host that drains the cursor at once holds its rows within the statement's memory limit.
    def collect(row, columns)
      return unless @engine.instance_variable_get(:@query_memory)
      @collection_owner ||= @engine.query_memory_owner
      @engine.query_memory_add_row(@collection_owner, row, columns)
    end

    # Rows that are ready together wait here while the host takes them one by one, so the executor is not
    # resumed for each. What `prices` says is owed for a row once it is taken: under a lifetime ceiling, whose
    # rest other statements of the session may spend meanwhile, it is paid at once. Otherwise the rows are
    # known to fit, and it is paid with the other rows taken since, of which the first `paid` have been.
    # `held`: a host that keeps the rows pays memory for them. `release` gives up the statement's own hold.
    ReadyRows = Struct.new(:rows, :columns, :prices, :spare, :position, :paid, :held, :release)

    def accept_rows(rows, columns, prices, spare, release)
      held = @engine.instance_variable_get(:@query_memory) ? true : false
      if @collecting && held && !@captured_plan && (bytes = @engine.query_memory_rows_bytes(rows, columns)) <= @engine.query_memory_room
        # All of them are taken before the executor goes on.
        release&.call(rows)
        @engine.query_memory_add(@collection_owner ||= @engine.query_memory_owner, bytes)
        held = release = nil
      elsif @captured_plan || @collecting && held
        return rows.each_with_index do |row, index|
          @engine.debit(prices[index]) if prices
          release&.call([row])
          accept_row(row, columns)
        end
      end
      describe(columns) unless @row_type
      Fiber.yield(ReadyRows.new(rows, columns, prices || nil, spare, 0, (0 if release || prices && !@engine.lifetime_max_cost.positive?), held, release))
    end

    def describe(columns)
      @columns = columns.map { |column| column[:name].dup }
      @row_type = Row.of(@columns)
      @column_types = columns.map { |column| Types.result_name(column[:type]) }
      copied = HostValues.copied_columns(columns.map { |column| column[:type] })
      @copied_columns = (copied unless copied.empty?)
    end

    # The host's own copy of a row.
    def detach(row)
      own = @row_type[*row]
      @copied_columns ? HostValues.own_values!(own, @copied_columns) : own
    end

    def take_ready
      ready = @ready
      position = ready.position
      ready.position = position + 1
      if ready.position == ready.rows.length
        settle
        @ready = nil
      end
      @engine.pay_delivered(ready.prices[position], ready.spare) if ready.prices && !ready.paid
      row = ready.rows[position]
      if @collecting && ready.held
        settle
        collect(row, ready.columns)
      end
      detach(row)
    rescue Error
      close
      raise
    end
    private :collect, :describe, :detach, :take_ready
    def next
      row = deliver
      raise StopIteration unless row
      row
    end
    # Enumerable drains use an ordinary sentinel at EOF. Only the public next
    # method needs an exception (and its backtrace) to report exhaustion.
    def pull
      return nil if @closed
      return take_ready if @ready
      @started = true
      row = @fiber.resume
      return row unless row.is_a?(ReadyRows)
      @ready = row
      take_ready
    rescue Exception
      finish unless @fiber&.alive?
      raise
    end
    private :pull
    def each
      return enum_for(:each) unless block_given?
      begin
        while (row = deliver)
          yield row
          while @ready
            row = take_ready
            @delivered += 1
            yield row
          end
        end
      ensure
        close
      end
      self
    end
    def rows
      return @cached_rows if @cached_rows
      @collecting = true
      @cached_rows = each.to_a
    end
    def empty? = rows.empty?
    def size = rows.size
    def close
      return if @closed
      if @started && @fiber&.alive? && @fiber.respond_to?(:raise)
        @fiber.raise(CursorClosed)
      else
        finish
      end
      nil
    end
    def finish
      return if @closed
      settle
      @closed = true
      @final_cost = @engine.cost
      begin
        @database.shared_unpin(self)
      ensure
        @session.unregister_cursor(self)
        @session.close if @owns_session
      end
    ensure
      if @closed
        # Collected rows and their metadata belong to the caller. Keeping that
        # result must not retain a closed cursor's old catalog/pager generation.
        @engine = @fiber = @session = @database = @ready = nil
      end
    end
  end

  module CursorDatabase
    def query(sql, *params)
      child = session
      result = child.query(sql, *params)
      result.is_a?(Rows) ? result.own_session! : (child.close; result)
    rescue Exception
      child&.close
      raise
    end
    def query_prepared(statement, *params)
      child = session
      result = child.query_prepared(statement, *params)
      result.is_a?(Rows) ? result.own_session! : (child.close; result)
    rescue Exception
      child&.close
      raise
    end
    def shared_cursor_pin(cursor, session)
      @shared_mutex.synchronize do
        @pins[cursor.object_id] = (@pins[session.object_id] || [@logical_version, shared_file_txid]).dup
      end
    end
  end
  Database.prepend(CursorDatabase)

  module SessionCursors
    def register_cursor(cursor) = ((@cursors ||= {})[cursor.object_id] = cursor)
    def unregister_cursor(cursor) = @cursors&.delete(cursor.object_id)
    def open_cursors? = !(@cursors.nil? || @cursors.empty?)

    # The session's meter counts every row that a host has taken by now.
    def settle_cursors = @cursors&.each_value(&:settle)

    def lifetime_cost
      settle_cursors
      super
    end

    def query_prepared(statement, *params)
      settle_cursors
      ast = statement.tree
      return execute_prepared(statement, *params) if statement.writes? || !%i[select values setop set_operation with].include?(ast[:kind])
      raise Error.new('55000', 'session is closed') if @session_closed
      raise Error.new('25P02', 'transaction is aborted') if @engine.instance_variable_get(:@failed)
      @database.shared_open!
      transient_pin = !@engine.transaction_open? && !@pinned
      @database.shared_capture(self, pin: true, read: true) if transient_pin
      return execute_prepared(statement, *params) if @engine.writes_through_view?(ast)
      params = params.map { |value| HostValues.copy(value) }
      captured = @engine.cursor_plan(ast, params) if @engine.capture_plan || ast[:plan_request]
      rows = ScalarRows.build(self, statement, params) || PointRows.build(self, statement, params) unless ast[:plan_request]
      rows ||= KeyedRows.build(self, statement, params) unless captured || @engine.capture_paths
      rows ||= Rows.new(self, statement, params)
      paths = PathCapture.new if @engine.capture_paths
      rows.observe(captured, paths) if captured || paths
      rows
    rescue Error
      @engine.instance_variable_set(:@failed, true) if @engine.transaction_open? && $!.sqlstate != '25001'
      raise
    ensure
      @database.shared_unpin(self) if transient_pin
    end
    def execute(sql, *params)
      execute_prepared(cached_statement(sql), *params)
    rescue Error
      @engine.instance_variable_set(:@failed, true) if @engine.transaction_open? && $!.sqlstate != '25001'
      raise
    end
    def close
      @cursors&.values&.dup&.each(&:close)
      @native_eager_cursor_seen&.clear
      super
    end
  end
  # Capture the eager method before prepending; bind_call then cannot recurse
  # through the lazy public dispatch.
  SessionCursors::EAGER_QUERY = Session.instance_method(:query_prepared)
  module SessionCursors
    def execute_prepared(statement, *params)
      settle_cursors
      ended = @engine.transaction_open? && %i[commit rollback].include?(statement.tree[:kind])
      if (cursor = eager_cursor(statement, params))
        execution = cursor.instance_variable_get(:@engine)
        begin
          # Fast cursors already detach values and metadata. Keep Result#rows
          # as ordinary arrays, matching the eager host API.
          rows = cursor.map(&:to_a)
          return Result.new(columns: cursor.columns, column_types: cursor.column_types,
            rows: rows, cost: cursor.cost)
        ensure
          cursor.close
          @engine.instance_variable_set(:@cost, cursor.cost)
          @engine.instance_variable_set(:@scalar_bytes, execution ? execution.instance_variable_get(:@scalar_bytes) : 0)
        end
      end
      EAGER_QUERY.bind_call(self, statement, *params)
    ensure
      @cursors&.values&.dup&.each { |cursor| cursor.close if cursor.block_bound? } if ended && !@engine.transaction_open?
    end

    private

    def eager_cursor(statement, params)
      ast = statement.tree
      return unless ast[:kind] == :select
      return if ast[:plan_request]
      return if @session_closed || @engine.instance_variable_get(:@failed)
      # Fresh SQL already resolves once in the eager executor. Only repeat
      # uses can repay a cursor plan's additional metadata admission work.
      # This bounded session-local hint owns no bindings or catalog state.
      seen = (@native_eager_cursor_seen ||= {}.compare_by_identity)
      unless seen[ast]
        StatementMemory.make_room(seen, ast)
        seen[ast] = true
        return
      end
      # Preserve Engine#run's admission error and its unchanged prior meter
      # when the session has exhausted its lifetime allowance.
      return if @engine.lifetime_max_cost.positive? && @engine.lifetime_cost >= @engine.lifetime_max_cost
      if (ast[:from] || []).empty?
        # Synchronous host callbacks can inspect the live eager meter and
        # change session budgets. Their original executor keeps those effects;
        # the lazy API independently retains its captured cursor semantics.
        return unless @engine.send(:scalar_cursor_syntax?, ast, host: false)
      else
        point, keyed = @engine.send(:point_cursor_syntax?, ast), !@engine.capture_plan && !@engine.capture_paths
        return unless point || keyed && @engine.keyed_statement?(ast)
      end
      @database.shared_open!
      transient_pin = !@engine.transaction_open? && !@pinned
      @database.shared_capture(self, pin: true, read: true) if transient_pin
      # The ordinary eager entry checks service health before resetting cost or
      # binding parameters. Keep that order ahead of cursor construction too.
      @engine.check_service_roles
      copied = params.map { |value| HostValues.copy(value) }
      begin
        if point.nil? then ScalarRows.build(self, statement, copied)
        else (PointRows.build(self, statement, copied) if point) || (KeyedRows.build(self, statement, copied) if keyed)
        end
      rescue Error
        # No kernel or SQL work has run. The eager path owns the precedence of
        # metadata, binding and capability failures and resets its own meter.
        nil
      end
    ensure
      @database.shared_unpin(self) if transient_pin
    end
  end
  Session.prepend(SessionCursors)
end

require_relative 'point_cursor'
require_relative 'scalar_cursor'
require_relative 'keyed_footprint'
require_relative 'keyed_rows'
