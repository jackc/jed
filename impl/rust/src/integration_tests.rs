//! The former external integration tests (tests/*.rs), included as in-crate #[cfg(test)] modules
//! so they keep their `jed::…` paths (via `extern crate self as jed`) while reaching the now-
//! private internal modules. Cargo's auto-discovery is off (autotests = false); this is the seam.
#![cfg(test)]

// Opt-in durability research runs against real engine page writes without a production API.
#[path = "../../../bench/durability/experiment.rs"]
mod durability_experiment;

#[path = "../tests/alter_table.rs"]
mod alter_table;
#[path = "../tests/api.rs"]
mod api;
#[path = "../tests/array.rs"]
mod array;
#[path = "../tests/array_composite_functions.rs"]
mod array_composite_functions;
#[path = "../tests/array_concat_search.rs"]
mod array_concat_search;
#[path = "../tests/array_containment.rs"]
mod array_containment;
#[path = "../tests/array_functions.rs"]
mod array_functions;
#[path = "../tests/array_key.rs"]
mod array_key;
#[path = "../tests/array_quantified.rs"]
mod array_quantified;
#[path = "../tests/attach.rs"]
mod attach;
#[path = "../tests/backup.rs"]
mod backup;
#[path = "../tests/boolean_key.rs"]
mod boolean_key;
#[path = "../tests/buffered_large_values.rs"]
mod buffered_large_values;
#[path = "../tests/cancellation.rs"]
mod cancellation;
#[path = "../tests/cast_array_runtime.rs"]
mod cast_array_runtime;
#[path = "../tests/cast_bool_int.rs"]
mod cast_bool_int;
#[path = "../tests/cast_registry.rs"]
mod cast_registry;
#[path = "../tests/cast_scalar_text.rs"]
mod cast_scalar_text;
#[path = "../tests/cast_text_date.rs"]
mod cast_text_date;
#[path = "../tests/cast_text_runtime.rs"]
mod cast_text_runtime;
#[path = "../tests/cast_text_string_native.rs"]
mod cast_text_string_native;
#[path = "../tests/cast_uuid.rs"]
mod cast_uuid;
#[path = "../tests/chain_sharing.rs"]
mod chain_sharing;
#[path = "../tests/change_notifications.rs"]
mod change_notifications;
#[path = "../tests/check_constraint.rs"]
mod check_constraint;
#[path = "../tests/checksum.rs"]
mod checksum;
#[path = "../tests/closure_txn.rs"]
mod closure_txn;
#[path = "../tests/collation.rs"]
mod collation;
#[path = "../tests/collation_host.rs"]
mod collation_host;
#[path = "../tests/comments.rs"]
mod comments;
#[path = "../tests/compact.rs"]
mod compact;
#[path = "../tests/component_order.rs"]
mod component_order;
#[path = "../tests/composite.rs"]
mod composite;
#[path = "../tests/composite_key.rs"]
mod composite_key;
#[path = "../tests/composite_pk.rs"]
mod composite_pk;
#[path = "../tests/compressed_cost.rs"]
mod compressed_cost;
#[path = "../tests/correlated_pushdown.rs"]
mod correlated_pushdown;
#[path = "../tests/cost_limit.rs"]
mod cost_limit;
#[path = "../tests/create_table.rs"]
mod create_table;
#[path = "../tests/cte.rs"]
mod cte;
#[path = "../tests/custom_plans.rs"]
mod custom_plans;
#[path = "../tests/date.rs"]
mod date;
#[path = "../tests/date_clock.rs"]
mod date_clock;
#[path = "../tests/datetime_conversions.rs"]
mod datetime_conversions;
#[path = "../tests/decimal.rs"]
mod decimal;
#[path = "../tests/decimal_fixed_width.rs"]
mod decimal_fixed_width;
#[path = "../tests/delete.rs"]
mod delete;
#[path = "../tests/depth_limit.rs"]
mod depth_limit;
#[path = "../tests/drop_table.rs"]
mod drop_table;
#[path = "../tests/encoding.rs"]
mod encoding;
#[path = "../tests/encrypted_golden.rs"]
mod encrypted_golden;
#[path = "../tests/encryption.rs"]
mod encryption;
#[path = "../tests/enum_type.rs"]
mod enum_type;
#[path = "../tests/environment.rs"]
mod environment;
#[path = "../tests/ergonomic.rs"]
mod ergonomic;
#[path = "../tests/error_fields.rs"]
mod error_fields;
#[path = "../tests/execute_script.rs"]
mod execute_script;
#[path = "../tests/explain.rs"]
mod explain;
#[path = "../tests/expr.rs"]
mod expr;
#[path = "../tests/file_sessions.rs"]
mod file_sessions;
#[path = "../tests/fileformat_golden.rs"]
mod fileformat_golden;
#[path = "../tests/float.rs"]
mod float;
#[path = "../tests/foreign_key.rs"]
mod foreign_key;
#[path = "../tests/funcdef.rs"]
mod funcdef;
#[path = "../tests/generate_series.rs"]
mod generate_series;
#[path = "../tests/gist_index.rs"]
mod gist_index;
#[path = "../tests/host_aggregate.rs"]
mod host_aggregate;
#[path = "../tests/host_batch_sites.rs"]
mod host_batch_sites;
#[path = "../tests/host_call_notation.rs"]
mod host_call_notation;
#[path = "../tests/host_class_lanes.rs"]
mod host_class_lanes;
#[path = "../tests/host_context.rs"]
mod host_context;
#[path = "../tests/host_decimal_slot.rs"]
mod host_decimal_slot;
#[path = "../tests/host_engine_aggregates.rs"]
mod host_engine_aggregates;
#[path = "../tests/host_engine_kernels.rs"]
mod host_engine_kernels;
#[path = "../tests/host_exclude.rs"]
mod host_exclude;
#[path = "../tests/host_functions.rs"]
pub(crate) mod host_functions;
#[path = "../tests/host_generic_deps.rs"]
pub(crate) mod host_generic_deps;
#[path = "../tests/host_gin.rs"]
mod host_gin;
#[path = "../tests/host_input_forms.rs"]
mod host_input_forms;
#[path = "../tests/host_json_input.rs"]
mod host_json_input;
#[path = "../tests/host_lane.rs"]
mod host_lane;
#[path = "../tests/host_opclass_deps.rs"]
mod host_opclass_deps;
#[path = "../tests/host_operator_facts.rs"]
mod host_operator_facts;
#[path = "../tests/host_operator_slot.rs"]
pub(crate) mod host_operator_slot;
#[path = "../tests/host_ordered_set.rs"]
mod host_ordered_set;
#[path = "../tests/host_persisted_deps.rs"]
mod host_persisted_deps;
#[path = "../tests/host_planner_facts.rs"]
mod host_planner_facts;
#[path = "../tests/host_prefix_operator.rs"]
mod host_prefix_operator;
#[path = "../tests/host_registration.rs"]
mod host_registration;
#[path = "../tests/host_signature.rs"]
mod host_signature;
#[path = "../tests/host_srf.rs"]
mod host_srf;
#[path = "../tests/host_step0.rs"]
mod host_step0;
#[path = "../tests/host_typed_kernel.rs"]
mod host_typed_kernel;
#[path = "../tests/host_types.rs"]
mod host_types;
#[path = "../tests/host_window.rs"]
mod host_window;
#[path = "../tests/identity.rs"]
mod identity;
#[path = "../tests/incremental.rs"]
mod incremental;
#[path = "../tests/insert.rs"]
mod insert;
#[path = "../tests/integrity_check.rs"]
mod integrity_check;
#[path = "../tests/interval.rs"]
mod interval;
#[path = "../tests/join_pushdown.rs"]
mod join_pushdown;
#[path = "../tests/json.rs"]
mod json;
#[path = "../tests/jsonpath.rs"]
mod jsonpath;
#[path = "../tests/lazy_inline_values.rs"]
mod lazy_inline_values;
#[path = "../tests/lazy_large_values.rs"]
mod lazy_large_values;
#[path = "../tests/lifetime_cost.rs"]
mod lifetime_cost;
#[path = "../tests/lz4_vectors.rs"]
mod lz4_vectors;
#[path = "../tests/masked_scan.rs"]
mod masked_scan;
#[path = "../tests/nosync.rs"]
mod nosync;
#[path = "../tests/on_conflict.rs"]
mod on_conflict;
#[path = "../tests/overflow_cost.rs"]
mod overflow_cost;
#[path = "../tests/pageservice_codec.rs"]
mod pageservice_codec;
#[path = "../tests/params.rs"]
mod params;
#[path = "../tests/plan_cache.rs"]
mod plan_cache;
#[path = "../tests/plan_replay.rs"]
mod plan_replay;
#[path = "../tests/point_lookup.rs"]
mod point_lookup;
#[path = "../tests/privileges.rs"]
mod privileges;
#[path = "../tests/range_key.rs"]
mod range_key;
#[path = "../tests/range_storage.rs"]
mod range_storage;
#[path = "../tests/reclamation.rs"]
mod reclamation;
#[path = "../tests/regex_vectors.rs"]
mod regex_vectors;
#[path = "../tests/remote_stream.rs"]
mod remote_stream;
#[path = "../tests/resealed_corruption.rs"]
mod resealed_corruption;
#[path = "../tests/returning.rs"]
mod returning;
#[path = "../tests/secondary_index.rs"]
mod secondary_index;
#[path = "../tests/select.rs"]
mod select;
#[path = "../tests/select_no_from.rs"]
mod select_no_from;
#[path = "../tests/sequence.rs"]
mod sequence;
#[path = "../tests/serialize.rs"]
mod serialize;
#[path = "../tests/session.rs"]
mod session;
#[path = "../tests/session_bindings.rs"]
mod session_bindings;
#[path = "../tests/shared.rs"]
mod shared;
#[path = "../tests/spec_constants.rs"]
mod spec_constants;
#[path = "../tests/spill.rs"]
mod spill;
#[path = "../tests/split_shape.rs"]
mod split_shape;
#[path = "../tests/streaming.rs"]
mod streaming;
#[path = "../tests/subquery.rs"]
mod subquery;
#[path = "../tests/time.rs"]
mod time;
#[path = "../tests/timestamp.rs"]
mod timestamp;
#[path = "../tests/timestamptz_session_input.rs"]
mod timestamptz_session_input;
#[path = "../tests/timestamptz_session_render.rs"]
mod timestamptz_session_render;
#[path = "../tests/timezone.rs"]
mod timezone;
#[path = "../tests/transactions.rs"]
mod transactions;
#[path = "../tests/truncate.rs"]
mod truncate;
#[path = "../tests/unique.rs"]
mod unique;
#[path = "../tests/unnest.rs"]
mod unnest;
#[path = "../tests/update.rs"]
mod update;
#[path = "../tests/values_body.rs"]
mod values_body;
#[path = "../tests/varwidth_lanes.rs"]
mod varwidth_lanes;
#[path = "../tests/views.rs"]
mod views;
#[path = "../tests/where_rewrite.rs"]
mod where_rewrite;
#[path = "../tests/window_persisted.rs"]
mod window_persisted;
#[path = "../tests/work_mem_options.rs"]
mod work_mem_options;
#[path = "../tests/writable_cte.rs"]
mod writable_cte;
#[path = "../tests/zone_shift_range.rs"]
mod zone_shift_range;

#[path = "../tests/gist_load_memory.rs"]
mod gist_load_memory;
#[path = "../tests/index_dependencies.rs"]
mod index_dependencies;
#[path = "../tests/memory_sizes.rs"]
mod memory_sizes;
#[path = "../tests/query_memory.rs"]
mod query_memory;
#[path = "../tests/storage_memory.rs"]
mod storage_memory;

#[path = "../tests/scalar_memory.rs"]
mod scalar_memory;
