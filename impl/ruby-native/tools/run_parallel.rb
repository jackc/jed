#!/usr/bin/env ruby
# frozen_string_literal: true

# Run the shared corpus or the host tests across JED_JOBS processes (default: up to 8).
# Every corpus file and host test keeps its own bounded worker; this only divides the list.
#
#   run_parallel.rb conformance [filter]
#   run_parallel.rb tests
#
# JED_NATIVE_FILE_LIST names a file of corpus paths (relative to the suites directory, one per
# line) to run instead of the whole corpus.

require 'English'
require 'etc'
require 'fileutils'
require 'json'
require 'rbconfig'
require 'tmpdir'

ROOT = File.expand_path('..', __dir__)
# What each shard writes beside its report, for comparison with the supported cores.
SIDE_FILES = %w[JED_CONFORMANCE_TRANSCRIPT JED_CONFORMANCE_QUERY_MEMORY_PEAKS].freeze
jobs = Integer(ENV.fetch('JED_JOBS', [Etc.nprocessors, 8].min.to_s))
abort 'JED_JOBS must be positive' unless jobs.positive?
kind = ARGV.shift

# Run every job, at most `limit` at a time; yields each index and whether it succeeded.
def run_queue(count, limit)
  queue = Queue.new
  count.times { |index| queue << index }
  queue.close
  results = Array.new(count)
  Array.new([limit, count].min) do
    Thread.new do
      while (index = queue.pop)
        results[index] = Process.wait2(yield(index)).last.success?
      end
    end
  end.each(&:join)
  results
end

Dir.mktmpdir('jed-ruby-parallel') do |directory|
  case kind
  when 'conformance'
    filter = ARGV.shift || ''
    corpus = ENV.fetch('JED_NATIVE_CORPUS_ROOT', File.join(ROOT, '../../spec/conformance/suites'))
    paths = Dir[File.join(corpus, '**/*.test')].select { |path| path.include?(filter) }
    if (list = ENV['JED_NATIVE_FILE_LIST'])
      wanted = File.readlines(list, chomp: true)
      paths.select! { |path| wanted.include?(path.delete_prefix("#{corpus}/")) }
    end
    count = paths.length
    abort "no corpus paths match #{filter.inspect}" if count.zero?
    # More shards than jobs, so one slow file does not leave the other workers idle.
    shards = [jobs * 8, count].min
    results = run_queue(shards, jobs) do |index|
      environment = { 'JED_NATIVE_SHARD' => "#{index}/#{shards}", 'JED_NATIVE_REPORT' => File.join(directory, "#{index}.json") }
      SIDE_FILES.each { |name| environment[name] = "#{ENV[name]}.#{index}" if ENV[name] }
      Process.spawn(environment, RbConfig.ruby, File.join(ROOT, 'bin/conformance.rb'), filter,
                    %i[out err] => File.join(directory, "#{index}.log"))
    end
    merged = {}
    shards.times do |index|
      report = File.join(directory, "#{index}.json")
      abort "shard #{index} wrote no report:\n#{File.read(File.join(directory, "#{index}.log"))}" unless File.exist?(report)
      JSON.parse(File.read(report)).each do |key, value|
        merged[key] = case value
                      when Array then (merged[key] || []) + value
                      when Integer
                        if key.start_with?('worker_') then value
                        elsif key.start_with?('peak_') then [merged[key] || 0, value].max
                        else (merged[key] || 0) + value
                        end
                      else merged[key] || value
                      end
      end
    end
    ENV.values_at(*SIDE_FILES).compact.each do |target|
      parts = Array.new(shards) { |index| "#{target}.#{index}" }
      lines = parts.flat_map { |path| File.exist?(path) ? File.readlines(path) : [] }
      # A file's lines stay in order; files return to the unsharded runner's path order.
      File.write(target, lines.group_by { |line| line[/\A[^\t]*/] }.sort_by(&:first).flat_map(&:last).join)
      FileUtils.rm_f(parts)
    end
    merged['shards'] = shards
    File.write(ENV['JED_NATIVE_REPORT'], "#{JSON.pretty_generate(merged)}\n") if ENV['JED_NATIVE_REPORT']
    puts JSON.generate(merged.except('failures'))
    exit(results.all? ? 0 : 1)
  when 'tests'
    names = ENV['JED_NATIVE_TEST_FILES']&.split(',') || Dir[File.join(ROOT, 'test/*_test.rb')].map { |path| File.basename(path) }.sort
    results = run_queue(names.length, jobs) do |index|
      Process.spawn({ 'JED_NATIVE_TEST_FILES' => names[index] }, RbConfig.ruby, File.join(__dir__, 'run_tests.rb'),
                    %i[out err] => File.join(directory, "#{index}.log"))
    end
    failed = names.each_index.reject { |index| results[index] }
    failed.each { |index| puts File.read(File.join(directory, "#{index}.log")) }
    failed.map! { |index| names[index] }
    puts "ruby-native host tests: #{names.length - failed.length}/#{names.length} files passed"
    abort "failed: #{failed.join(', ')}" unless failed.empty?
  else
    abort 'usage: run_parallel.rb conformance [filter] | tests'
  end
end
