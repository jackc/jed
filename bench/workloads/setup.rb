# frozen_string_literal: true

require "csv"
require "json"
require_relative "../../scripts/lib/bench_run"
require_relative "../../scripts/lib/bundle_setup"
require "toml-rb"

module Workloads
  DATA = "bench/data/workloads"

  def self.lock(&block)
    FileUtils.mkdir_p(DATA)
    BenchRun.lock(&block)
  end
end

require_relative "taxi"
require_relative "issues/generator"
require_relative "datasets"
