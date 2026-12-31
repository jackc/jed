# frozen_string_literal: true

require_relative 'jed_native/error'
require_relative 'jed_native/crypto'
require_relative 'jed_native/types'
require_relative 'jed_native/functions'
require_relative 'jed_native/builtin_functions'
require_relative 'jed_native/jsonpath'
require_relative 'jed_native/parser'
require_relative 'jed_native/definition_text'
require_relative 'jed_native/result'
require_relative 'jed_native/statement_memory'
require_relative 'jed_native/meter'
require_relative 'jed_native/engine_state'
require_relative 'jed_native/statement_tags'
require_relative 'jed_native/engine'
require_relative 'jed_native/order_units'
require_relative 'jed_native/fold_order'
require_relative 'jed_native/expressions'
require_relative 'jed_native/windows'
require_relative 'jed_native/aggregates'
require_relative 'jed_native/aggregate_state'
require_relative 'jed_native/window_results'
require_relative 'jed_native/schema'
require_relative 'jed_native/constraints'
require_relative 'jed_native/prepared_select'
require_relative 'jed_native/query_composition'
require_relative 'jed_native/bindings'
require_relative 'jed_native/bitwise'
require_relative 'jed_native/regex_functions'
require_relative 'jed_native/jsonpath_functions'
require_relative 'jed_native/json_sql'
require_relative 'jed_native/json_operations'
require_relative 'jed_native/json_text'
require_relative 'jed_native/json_relations'
require_relative 'jed_native/json_images'
require_relative 'jed_native/formatting_number'
require_relative 'jed_native/formatting_datetime'
require_relative 'jed_native/formatting_parse'
require_relative 'jed_native/mutations'
require_relative 'jed_native/row_versions'
require_relative 'jed_native/sequences'
require_relative 'jed_native/host_types'
require_relative 'jed_native/environment'
require_relative 'jed_native/session_keys'
require_relative 'jed_native/views'
require_relative 'jed_native/ctes'
require_relative 'jed_native/subqueries'
require_relative 'jed_native/introspection'
require_relative 'jed_native/planner'
require_relative 'jed_native/indexes'
require_relative 'jed_native/resolution'
require_relative 'jed_native/logical_memory'
require_relative 'jed_native/scalar_kernels'
require_relative 'jed_native/scalar_work'
require_relative 'jed_native/scans'
require_relative 'jed_native/interval_scans'
require_relative 'jed_native/auxiliary_scans'
require_relative 'jed_native/hash_joins'
require_relative 'jed_native/record_shapes'
require_relative 'jed_native/record_comparisons'
require_relative 'jed_native/join_pushdown'
require_relative 'jed_native/body_pushdown'
require_relative 'jed_native/timezones'
require_relative 'jed_native/range_constructors'
require_relative 'jed_native/datetime_functions'
require_relative 'jed_native/argument_resolution'
require_relative 'jed_native/collations'
require_relative 'jed_native/key_metering'
require_relative 'jed_native/collation_upgrade'
require_relative 'jed_native/domains'
require_relative 'jed_native/truncate'
require_relative 'jed_native/drop_indexes'
require_relative 'jed_native/queryplan'
require_relative 'jed_native/access_planning'
require_relative 'jed_native/tuple_intervals'
require_relative 'jed_native/subquery_access'
require_relative 'jed_native/statistics_estimates'
require_relative 'jed_native/create_table_as'
require_relative 'jed_native/query_columns'
require_relative 'jed_native/collation_metadata'
require_relative 'jed_native/width_bucket'
require_relative 'jed_native/temporal_modifiers'
require_relative 'jed_native/datetime_arithmetic'
require_relative 'jed_native/date_clock'
require_relative 'jed_native/composite_values'
require_relative 'jed_native/strict_context'
require_relative 'jed_native/array_semantics'
require_relative 'jed_native/function_resolution'
require_relative 'jed_native/arg_coercion'
require_relative 'jed_native/scalar_edges'
require_relative 'jed_native/generate_series'
JedNative::Engine.prepend(JedNative::GenerateSeries)
require_relative 'jed_native/capabilities'
require_relative 'jed_native/filter_predicates'
require_relative 'jed_native/sorted_select'
require_relative 'jed_native/spill_storage'
require_relative 'jed_native/fold_lane'
require_relative 'jed_native/explain_subqueries'
require_relative 'jed_native/query_memory'
require_relative 'jed_native/table_writes'
require_relative 'jed_native/contradictions'
require_relative 'jed_native/opaque_definitions'
require_relative 'jed_native/predicate_implication'
require_relative 'jed_native/schema_resolution'
require_relative 'jed_native/column_defaults'
JedNative::Engine.prepend(JedNative::ColumnDefaults)
require_relative 'jed_native/mutation_resolution'
require_relative 'jed_native/foreign_key_work'
require_relative 'jed_native/write_parts'
require_relative 'jed_native/insert_checks'
require_relative 'jed_native/index_builds'
require_relative 'jed_native/alter_rows'
require_relative 'jed_native/error_details'
require_relative 'jed_native/function_relations'
require_relative 'jed_native/view_mutations'
require_relative 'jed_native/storage_limits'
require_relative 'jed_native/deep_queries'
require_relative 'jed_native/paged_access'
require_relative 'jed_native/entry_list'
require_relative 'jed_native/resident_tables'
require_relative 'jed_native/paged_deltas'
require_relative 'jed_native/gin_queries'
require_relative 'jed_native/constant_folding'
require_relative 'jed_native/generated_columns'
require_relative 'jed_native/array_typmods'
require_relative 'jed_native/time_type'
require_relative 'jed_native/time_engine'
require_relative 'jed_native/bpchar_type'
require_relative 'jed_native/bpchar_engine'

module JedNative
  Engine.prepend(RecordShapes)
  VERSION = '0.0.0.experimental'

  class Statement
    # The parsed tree, for the library's own use.
    attr_reader :tree

    def initialize(sql)
      @tree = Parser.new(sql, places: :own).parse_statement
      @tree[:sql_bytes] = sql.bytesize if sql.bytesize > StatementMemory::LONG_STATEMENT
    end

    # The tree, for a host that may change it.
    def ast
      @lent = true
      @tree
    end

    # Whether running the statement can write. The answer is kept only while no host has had the tree.
    def writes?
      return Session.statement_writes?(@tree) if @lent
      @writes = Session.statement_writes?(@tree) if @writes.nil?
      @writes
    end

    # The same statement held to a plan request (plan-replay.md).
    def requesting(choices)
      dup.tap { |copy| copy.instance_variable_set(:@tree, @tree.merge(plan_request: choices)) }
    end
  end

  class Database
    attr_reader :engine
    attr_reader :max_sql_length

    def initialize(max_sql_length: 1_048_576, **options)
      @max_sql_length = max_sql_length
      @engine = Engine.new(**options)
    end

    def query(sql, *params) = query_prepared(prepare(sql), *params)
    def execute(sql, *params) = query(sql, *params)
    def prepare(sql)
      raise Error.new('54000', 'SQL input exceeds max_sql_length') if @max_sql_length.positive? && sql.bytesize > @max_sql_length
      Statement.new(sql)
    end
    def query_prepared(statement, *params)
      params.map! { |value| HostValues.copy(value) }
      @engine.run(statement.tree, params).detach
    end
    alias execute_prepared query_prepared

    def execute_script(sql)
      raise Error.new('54000', 'SQL input exceeds max_sql_length') if @max_sql_length.positive? && sql.bytesize > @max_sql_length
      statements = Parser.new(sql, places: :own).parse
      if statements.any? { |s| %i[begin commit rollback savepoint release rollback_to].include?(s[:kind]) }
        raise Error.new('0A000', 'transaction control in execute_script')
      end
      raise Error.new('25001', 'execute_script inside a transaction is not implemented') if @engine.transaction_open?
      execute('BEGIN')
      begin
        results = statements.map { |statement| @engine.run(statement).detach }
        execute('COMMIT')
        results
      rescue StandardError
        execute('ROLLBACK')
        raise
      end
    end

    def transaction
      execute('BEGIN')
      value = yield self
      execute('COMMIT')
      value
    rescue Exception
      execute('ROLLBACK')
      raise
    end

    def close = @engine.close
    def upgrade_collations = @engine.upgrade_collations
    def set_max_storage_bytes(bytes, database = 'main') = @engine.set_max_storage_bytes(bytes, database)
    def max_storage_bytes = @engine.instance_variable_get(:@storage_limits).fetch('main', 0)
    def max_storage_bytes=(bytes)
      set_max_storage_bytes(bytes)
    end
    def max_temp_storage_bytes = @engine.max_temp_storage_bytes
    def max_temp_storage_bytes=(bytes)
      configure_session_setting(:max_temp_storage_bytes, bytes)
    end
    def max_sql_length=(bytes)
      configure_session_setting(:max_sql_length, bytes)
    end
    def render(value, type = nil) = @engine.render_value(value, type)
    def timezone = @engine.timezone
    def timezone=(name)
      configure_session_setting(:timezone, name)
    end
    def attach(name, source = :memory, mode = :read_write, **options) = @engine.attach(name, source, mode, **options)
    def detach(name) = @engine.detach(name)
    def grant(privileges, object) = configure_privileges(:grant, privileges, object)
    def revoke(privileges, object) = configure_privileges(:revoke, privileges, object)
    def reset_privileges = configure_privileges(:reset_privileges)
    def default_privileges = @engine.default_privileges.dup
    def default_privileges=(value)
      configure_session_setting(:default_privileges, value)
    end
    def allow_host_kernels = @engine.allow_host_kernels
    def allow_host_kernels=(value)
      configure_session_setting(:allow_host_kernels, value)
    end
    def allow_ddl = @engine.allow_ddl
    def allow_ddl=(value)
      configure_session_setting(:allow_ddl, value)
    end
    def allow_temp_ddl = @engine.allow_temp_ddl
    def allow_temp_ddl=(value)
      configure_session_setting(:allow_temp_ddl, value)
    end
    def max_cost = @engine.max_cost
    def max_cost=(value)
      configure_session_setting(:max_cost, value)
    end
    def lifetime_max_cost = @engine.lifetime_max_cost
    def lifetime_max_cost=(value)
      configure_session_setting(:lifetime_max_cost, value)
    end
    def max_scalar_bytes = @engine.max_scalar_bytes
    def max_scalar_bytes=(value)
      configure_session_setting(:max_scalar_bytes, value)
    end
    def max_query_memory_bytes = @engine.max_query_memory_bytes
    def max_query_memory_bytes=(value)
      configure_session_setting(:max_query_memory_bytes, value)
    end
    def work_mem = @engine.work_mem
    def work_mem=(value)
      configure_session_setting(:work_mem, value)
    end
    def set_work_mem(value) = configure_session_setting(:work_mem, value)

    def path = @engine.instance_variable_get(:@storage)&.path&.dup
    def page_size = @engine.instance_variable_get(:@storage)&.page_size || @engine.instance_variable_get(:@native_page_size)
    def read_only? = !!@engine.instance_variable_get(:@storage)&.read_only?
    def resident_leaves
      if (storage = @engine.instance_variable_get(:@storage))
        storage.instance_variable_get(:@image).decoded_leaf_cache.size
      elsif (domain = @engine.instance_variable_get(:@memory_domains)['main'])
        pages = domain.pages
        domain.live_pages.count { |page| pages[page]&.getbyte(0) == FileFormat::PAGE_LEAF }
      else
        0
      end
    end

    private

    def image_from_engine(engine, page_size, txid)
      return engine.with_host_registry { image_from_engine_body(engine, page_size, txid) } if engine.respond_to?(:with_host_registry)
      image_from_engine_body(engine, page_size, txid)
    end

    def image_from_engine_body(engine, page_size, txid)
      codec = engine.send(:statistics_codec)
      raise Error.new('0A000', 'invalid page size') unless codec.valid_page_size?(page_size)
      unless txid.is_a?(Integer) && txid.between?(0, 0xFFFF_FFFF_FFFF_FFFF)
        raise Error.new('54000', 'transaction id overflow')
      end
      pages = PageBuffer.new(page_size, 3)
      meta = PhysicalImage.new(codec, page_size).write(engine.export_storage, txid) do |page, bytes|
        pages.resize(page + 1) if page >= pages.page_count
        pages[page * page_size, page_size] = bytes
      end
      pages.resize(meta[:page_count])
      pages.to_s
    end

    def apply_session_setting(name, value)
      return @max_sql_length = value if name == :max_sql_length
      @engine.public_send("#{name}=", value)
      @engine.public_send(name)
    end

    def configure_session_setting(name, value) = apply_session_setting(name, value)
    def configure_privileges(operation, *arguments) = @engine.public_send(operation, *arguments)
  end

  def self.memory(**options)
    db = Database.new(**options)
    return db unless block_given?
    begin
      yield db
    ensure
      db.close
    end
  end

  def self.create(path, **options, &block) = file_database(path, true, options, &block)
  def self.open(path, **options, &block) = file_database(path, false, options, &block)

  def self.from_image(bytes, **options)
    require_relative 'jed_native/persistence'
    bytes = String(bytes).b.dup.freeze
    if bytes.bytesize >= 12
      size = bytes.byteslice(8, 4).unpack1('N')
      if size.between?(512, 65_536) && bytes.bytesize >= 2 * size && file_suite(bytes.byteslice(0, size), bytes.byteslice(size, size)) != 0
        raise Error.new('55000', 'an in-memory database cannot be encrypted')
      end
    end
    db = Database.new(**options)
    codec = FileFormat.new(collation_key: ->(name, value) { db.engine.resolve_collation(name).sort_key(value) })
    state = codec.decode_image(bytes, lazy: true)
    db.engine.instance_variable_set(:@native_page_size, bytes.byteslice(8, 4).unpack1('N'))
    db.engine.send(:import_storage, state)
    db.engine.seed_memory_image(bytes, state)
    db.instance_variable_set(:@logical_version, state[:meta][:txid])
    db.instance_variable_set(:@main_publication_tag, db.shared_tag)
    return db unless block_given?
    begin
      yield db
    ensure
      db.close
    end
  rescue Error
    db&.close
    raise
  rescue StandardError => error
    db&.close
    raise Error.new('XX001', error.message)
  end

  def self.file_database(path, create, options)
    require_relative 'jed_native/persistence'
    engine_options = options.select { |key, _| %i[environment max_cost max_scalar_bytes max_sql_length lifetime_max_cost allow_ddl allow_temp_ddl allow_host_kernels default_privileges max_query_memory_bytes work_mem max_temp_storage_bytes scratch_encryption capture_plan capture_paths].include?(key) }
    storage_options = options.reject { |key, _| engine_options.key?(key) }
    db = Database.new(**engine_options)
    db.engine.attach_storage(path: path, create: create, **storage_options)
    db.instance_variable_set(:@logical_version, db.engine.instance_variable_get(:@storage).meta[:txid])
    db.instance_variable_set(:@main_publication_tag, db.shared_tag)
    db.engine.set_max_storage_bytes(storage_options[:max_storage_bytes]) if storage_options.key?(:max_storage_bytes)
    return db unless block_given?
    begin
      yield db
    ensure
      db.close
    end
  end
end

require_relative 'jed_native/sessions'
# Cursor depth must enclose spill preflight too: shape planning can evaluate
# independent subqueries, whose rows belong to the enclosing query.
require_relative 'jed_native/plan_profile'
require_relative 'jed_native/execution_paths'
require_relative 'jed_native/nested_checkpoints'
require_relative 'jed_native/plan_execution'
require_relative 'jed_native/plan_renewal'
require_relative 'jed_native/statement_sources'
require_relative 'jed_native/cursors'
require_relative 'jed_native/page_service_database'
require_relative 'jed_native/deep_expressions'
require_relative 'jed_native/host_functions'
JedNative::Engine.prepend(JedNative::IndexTimeZones)

require_relative 'jed_native/paged_constraints'
require_relative 'jed_native/storage_rewrite'
require_relative 'jed_native/integrity'

require_relative 'jed_native/host_batches'
require_relative 'jed_native/storage_operations'
require_relative 'jed_native/stored_metadata'
require_relative 'jed_native/statement_cache'
require_relative 'jed_native/compiled_expression'
require_relative 'jed_native/compiled_pipeline'
require_relative 'jed_native/compiled_ordering'
require_relative 'jed_native/compiled_aggregate'
require_relative 'jed_native/compiled_relation'
require_relative 'jed_native/compiled_plans'
require_relative 'jed_native/query_walks'
require_relative 'jed_native/expression_walks'
require_relative 'jed_native/expression_identity'
require_relative 'jed_native/merge'
require_relative 'jed_native/encryption_operations'
require_relative 'jed_native/whole_rows'
require_relative 'jed_native/serialization'
require_relative 'jed_native/virtual_columns'
module JedNative
  Engine.prepend(VirtualColumns)
end
require_relative 'jed_native/materialized_views'
require_relative 'jed_native/change_notifications'
require_relative 'jed_native/durable_commits'
require_relative 'jed_native/user_type_syntax'
require_relative 'jed_native/enum_types'
JedNative::Engine.prepend(JedNative::EnumTypes)
JedNative::ParameterBindings.prepend(JedNative::EnumBindings)
require_relative 'jed_native/domain_types'
JedNative::Engine.prepend(JedNative::DomainTypes)
require_relative 'jed_native/host_registration'
require_relative 'jed_native/host_engine'
require_relative 'jed_native/hostext'
require_relative 'jed_native/function_definitions'
require_relative 'jed_native/definition_dependents'
JedNative::Engine.prepend(JedNative::FunctionDefinitions)
require_relative 'jed_native/operator_definitions'
JedNative::Engine.prepend(JedNative::OperatorDefinitions)
require_relative 'jed_native/aggregate_definitions'
JedNative::Engine.prepend(JedNative::AggregateDefinitions)
require_relative 'jed_native/host_calls'
JedNative::Engine.prepend(JedNative::HostCallResolution)
JedNative::ParameterBindings.prepend(JedNative::HostCallBindings)
JedNative::Engine.prepend(JedNative::StarArguments)
require_relative 'jed_native/host_windows'
JedNative::Engine.prepend(JedNative::HostWindows)
JedNative::ParameterBindings.prepend(JedNative::WindowBindings)
require_relative 'jed_native/host_sets'
JedNative::Engine.prepend(JedNative::HostSets)
JedNative::ParameterBindings.prepend(JedNative::SetBindings)
require_relative 'jed_native/cast_definitions'
JedNative::Engine.prepend(JedNative::CastDefinitions)
require_relative 'jed_native/stored_bindings'
JedNative::Engine.prepend(JedNative::StoredBindings)
require_relative 'jed_native/transition_aggregates'
JedNative::Engine.prepend(JedNative::TransitionAggregates)
require_relative 'jed_native/host_aggregate_calls'
JedNative::Engine.prepend(JedNative::HostAggregateCalls)
JedNative::Engine.prepend(JedNative::CallClauses)
JedNative::ParameterBindings.prepend(JedNative::HostAggregateBindings)

# Host resolution can compile operands before delegating to the built-in
# resolver. Count those calls too, so the complete tree gets sliced evaluation.
require_relative 'jed_native/plan_estimate'
require_relative 'jed_native/plan_shape'
require_relative 'jed_native/plan_statistics'
require_relative 'jed_native/query_plan'
require_relative 'jed_native/plan_facts'
require_relative 'jed_native/plan_selectivity'
require_relative 'jed_native/plan_gin'
require_relative 'jed_native/plan_access'
require_relative 'jed_native/plan_scan'
require_relative 'jed_native/plan_cardinality'
require_relative 'jed_native/plan_joins'
require_relative 'jed_native/plan_order'
require_relative 'jed_native/plan_pipeline'
require_relative 'jed_native/plan_existence'
require_relative 'jed_native/plan_selection'
require_relative 'jed_native/plan_join_search'
require_relative 'jed_native/plan_replay'
require_relative 'jed_native/plan_group_before_join'
require_relative 'jed_native/plan_rewrite'
require_relative 'jed_native/plan_builder'
require_relative 'jed_native/plan_mutation'
require_relative 'jed_native/plan_render'
require_relative 'jed_native/query_planner'
require_relative 'jed_native/execution_stats'
require_relative 'jed_native/key_order'
require_relative 'jed_native/plan_rows'
require_relative 'jed_native/plan_kernels'
require_relative 'jed_native/stored_jsonb'
require_relative 'jed_native/column_batch'
require_relative 'jed_native/spilled_groups'
require_relative 'jed_native/plan_spill'
require_relative 'jed_native/scan_bounds'
require_relative 'jed_native/plan_scans'
require_relative 'jed_native/plan_relations'
require_relative 'jed_native/typed_windows'
require_relative 'jed_native/plan_groups'
require_relative 'jed_native/grouped_columns'
require_relative 'jed_native/group_footprint'
require_relative 'jed_native/plan_streams'
require_relative 'jed_native/column_program'
require_relative 'jed_native/column_datetimes'
require_relative 'jed_native/plan_columns'
require_relative 'jed_native/column_scans'
require_relative 'jed_native/column_sort'
require_relative 'jed_native/column_distinct'
require_relative 'jed_native/column_stream'
require_relative 'jed_native/plan_pipelines'
require_relative 'jed_native/column_pipelines'
require_relative 'jed_native/row_programs'
require_relative 'jed_native/plan_aggregates'
require_relative 'jed_native/plan_grouped_join'
require_relative 'jed_native/join_frames'
require_relative 'jed_native/index_reader'
require_relative 'jed_native/loop_keys'
require_relative 'jed_native/join_steps'
require_relative 'jed_native/join_columns'
require_relative 'jed_native/kept_joins'
require_relative 'jed_native/join_footprint'
require_relative 'jed_native/input_footprint'
require_relative 'jed_native/grouped_join_footprint'
require_relative 'jed_native/column_lookups'
require_relative 'jed_native/correlated_bodies'
require_relative 'jed_native/existence_probes'
require_relative 'jed_native/relation_fields'
require_relative 'jed_native/dependent_objects'
require_relative 'jed_native/statement_walk'
require_relative 'jed_native/name_hints'
require_relative 'jed_native/key_location'
require_relative 'jed_native/error_positions'
require_relative 'jed_native/shadowed_types'
require_relative 'jed_native/deep_stack'
require_relative 'jed_native/value_lists'
require_relative 'jed_native/plain_expressions'
require_relative 'jed_native/evaluation'
require_relative 'jed_native/direct_casts'
