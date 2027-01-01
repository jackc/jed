# frozen_string_literal: true

module JedNative
  # The parts of an engine's state that are read less than once for each row. Ruby finds the instance
  # variables of an object with more than 126 of them through a hash table, and no JIT compiles that, so
  # these are kept out of the engine. A copy of an engine has its own.
  module EngineState
    # What an engine has worked out from its catalog and its statements and keeps for later ones.
    Kept = Struct.new(
      :aggregate_defs, :aggregate_parent, :aggregate_registry, :operator_defs, :operator_env, :operator_registry,
      :bound_definitions, :bound_environment, :bound_functions, :bound_views, :kernel_expressions, :codec,
      :codec_domains, :codec_enums, :codec_list, :codec_list_used, :codec_types, :registry, :registry_enums,
      :registry_types, :refreshed_environment, :refreshed_tables, :refreshed_types, :host_functions,
      :host_environment, :domain_plan_key, :domain_plans, :domain_types_cache, :domain_types_key,
      :relation_field_plans, :scope_columns, :classes, :with_bodies, :query_shape_cache, :cursor_metadata,
      :point_cursor_plans, :scalar_cursor_plans, :tables_seen, :references
    )

    # What the current statement, or a part of it, is in the middle of.
    Underway = Struct.new(
      :capability_preflight, :cte_structure_active, :definition_depth, :domain_checks_deferred,
      :host_alter_checks, :host_typmod_deferred, :jsonpath_source_compile, :regex_source_compile, :compile_depth,
      :compile_nested, :deep_compilation, :constant_depth, :domain_plan_depth, :estimate_membership, :expression_work_depth,
      :fold_depth, :matview_filling, :nested_with, :planning_expression, :pushdown_depth,
      :query_metadata_depth, :subquery_plan_frame, :part_errors, :values_order_subquery, :opaque_replacement_name,
      :opaque_replacement_schema, :reference_action_depth, :session_reads, :zone_metered,
      :view_conflict_visibility, :view_stars, :view_write_checks, :stored_binding_scope, :dml_scan,
      :scan_statement, :scan_columns, :source_order_filter, :storage_collations, :growth_mode, :cte_mutation, :cte_read_tables,
      :cte_working_tables, :executing_set, :admitted_insert, :carried_values, :staged_tables, :written_keys,
      :rewritten_rows, :durable_writer, :queued_references, :running_statement, :applied_casts,
      :cursor_buffered_output, :select_depth, :root_buffered, :taken_aggregate_inputs, :direct_argument_meter,
      :cursor_statement_clock, :tx_clock, :tx_clock_owner, :cast_members, :converted_members, :hoisted_spent,
      :held_inputs, :changed_domains, :redefined_domains, :query_memory_materialize,
      :regex_charged, :regex_programs, :regex_dispatch_active, :scratch_stream, :host_prepared,
      :member_positions, :listed_members, :group_row, :query_memory_retained, :query_memory_window_partition_owner,
      :relation_mask
    )
  end
end
