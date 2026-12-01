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
    HASH_BUILD = 1
    HASH_PROBE = 1
    AGGREGATE_ACCUMULATE = 1
    CTE_SCAN_ROW = 1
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
  end
end
