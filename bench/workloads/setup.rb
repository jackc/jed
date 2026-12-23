# frozen_string_literal: true

require "csv"
require "json"
require_relative "../../scripts/lib/tasks"
require_relative "../../scripts/lib/bundle_setup"
require "toml-rb"

module Workloads
  DATA = "bench/data/workloads"

  def self.lock
    FileUtils.mkdir_p(DATA)
    File.open("#{DATA}/workloads.lock", "a") do |f|
      abort "another application benchmark is active" unless f.flock(File::LOCK_EX | File::LOCK_NB)
      yield
    end
  end
end

require_relative "taxi"
require_relative "issues/generator"
require_relative "datasets"
