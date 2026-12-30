# frozen_string_literal: true
# Generated from spec/cost/schedule.toml; opt-in experiment snapshot.
module JedNative
  module MemorySchedule
    ROW = 32
    VALUE = 32
    ARRAY_DIM = 16
    DECIMAL_GROUP = 4
    ENTRY = 32
  end

  # Cost-unit weights (spec/cost/schedule.toml [[unit]]).
  module CostSchedule
    STORAGE_ROW_READ = 1
    STATISTICS_VALUE = 1
    PAGE_READ = 1
    CONSTRAINT_CHECK = 1
    VALUE_COMPRESS = 1
    VALUE_DECOMPRESS = 1
    DECIMAL_WORK = 1
    ROW_PRODUCED = 1
    OPERATOR_EVAL = 1
    HASH_BUILD = 6
    HASH_PROBE = 1
    AGGREGATE_ACCUMULATE = 1
    CTE_SCAN_ROW = 3
    GENERATED_ROW = 1
    SEQUENCE_ADVANCE = 1
    GIN_ENTRY = 1
    GIST_DESCENT = 1
    COLLATE = 1
    TIMEZONE = 1
    REGEX_COMPILE = 1
    REGEX_STEP = 1
    WINDOW_RESULT = 1
    VARLEN_COMPARE = 1
    WINDOW_FRAME_STEP = 1
    SCALAR_BYTE = 1
    DECIMAL_TRANSCEND = 1
    JSONPATH_COMPILE = 1
    JSONPATH_STEP = 1
    SORT_KEY = 1
    HASH_KEY = 1
    INDEX_FETCH = 32
    ROW_WRITE = 16
    VALUE_BLOCK = 1
    ORDER_WORK = 1
    STATE_ENTRY = 12
    NESTED_PAIR = 2
    INDEX_COVER = 16
  end

  # Block sizes of character work (spec/cost/schedule.toml [character_work]).
  module CharacterWork
    BYTES_PER_BLOCK = 32
    CONTINUATIONS_PER_BLOCK = 8
  end

  # The backstop rebuild of a free list (spec/cost/schedule.toml [reclamation]).
  module Reclamation
    COMPACT_MIN_PAGES = 16
    LEAK_DEN = 16
  end

  # Integer estimator constants (spec/cost/estimator.toml).
  module EstimatorData
    SCHEMA_VERSION = 1
    MAX_ESTIMATE = 9223372036854775807
    MAX_SELECTIVITY_DENOMINATOR = 1000000
    JOIN_DP_LIMIT = 8
    REPEATED_PROBE_THRESHOLD = 4096
    DEFAULT_DISTINCT_VALUES = 200
    DEFAULT_STORED_ELEMENTS = 3
    WIDE_COLUMN_BYTES = 128
    DEFAULT_PAYLOAD_BYTES = 8
    ADDITIONAL_KEY_BUCKETS = 14
    DEFAULT_SRF_ROWS = 1000
    DEFAULT_VARIABLE_KEY_BYTES = 1
    DEFAULT_ARRAY_ELEMENTS = 10
    DEFAULT_GIST_NODE_ENTRIES = 100
    STATISTICS_TARGET = 100
    STATISTICS_SAMPLE_ROWS = 30000
    STATISTICS_KMV_HASHES = 4096
    STATISTICS_MCV_ENTRIES = 100
    STATISTICS_HISTOGRAM_BOUNDS = 101
    STATISTICS_INTERPOLATION_SCALE = 1000000
    STATISTICS_MAX_VALUE_BYTES = 128
    STATISTICS_NDV_SCALE_NUMERATOR = 1
    STATISTICS_NDV_SCALE_DENOMINATOR = 10
    STATISTICS_TERM_ENTRIES = 100
    STATISTICS_TERM_BUCKET_WIDTH = 10000
  end
end
