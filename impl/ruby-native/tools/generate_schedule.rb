#!/usr/bin/env ruby
# frozen_string_literal: true
require_relative '../../../scripts/lib/bundle_setup'
require 'toml-rb'
root = File.expand_path('../../..', __dir__)
data = TomlRB.load_file(File.join(root, 'spec/cost/schedule.toml'))
lines = ["# frozen_string_literal: true", "# Generated from spec/cost/schedule.toml; opt-in experiment snapshot.", "module JedNative", "  module MemorySchedule"]
data.fetch('memory').each { |key, value| lines << "    #{key.upcase} = #{value}" }
lines.concat(["  end", "", "  # Cost-unit weights (spec/cost/schedule.toml [[unit]]).", "  module CostSchedule"])
data.fetch('unit').each { |unit| lines << "    #{unit.fetch('id').upcase} = #{unit.fetch('weight')}" }
lines.concat(["  end", "", "  # Block sizes of character work (spec/cost/schedule.toml [character_work]).", "  module CharacterWork"])
data.fetch('character_work').each { |key, value| lines << "    #{key.upcase} = #{value}" }
# compact_growth is retired from the supported cores, and this core follows them (incremental-reclaim.md §10).
lines.concat(["  end", "", "  # The backstop rebuild of a free list (spec/cost/schedule.toml [reclamation]).", "  module Reclamation"])
data.fetch('reclamation').each { |key, value| lines << "    #{key.upcase} = #{value}" unless key == 'compact_growth' }
estimator = TomlRB.load_file(File.join(root, 'spec/cost/estimator.toml'))
lines.concat(["  end", "", "  # Integer estimator constants (spec/cost/estimator.toml).", "  module EstimatorData"])
estimator.each { |key, value| lines << "    #{key.upcase} = #{value}" if value.is_a?(Integer) }
lines.concat(["  end", "end", ""])
File.write(File.join(root, 'impl/ruby-native/lib/jed_native/memory_schedule.rb'), lines.join("\n"))
