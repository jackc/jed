#!/usr/bin/env ruby
# frozen_string_literal: true

# Run the shared corpus or the host tests across JED_JOBS processes (default: up to 8).
# Every corpus file and host test keeps its own bounded worker; this only divides the list.
#
#   run_parallel.rb conformance [filter]
#   run_parallel.rb tests

require 'English'
require 'etc'
require 'fileutils'
require 'json'
require 'rbconfig'
require 'tmpdir'

ROOT = File.expand_path('..', __dir__)
jobs = Integer(ENV.fetch('JED_JOBS', [Etc.nprocessors, 8].min.to_s))
abort 'JED_JOBS must be positive' unless jobs.positive?
kind = ARGV.shift

def run_all(commands)
  children = commands.map do |environment, command, log|
    [Process.spawn(environment, *command, %i[out err] => log), log]
  end
  children.map { |pid, log| [Process.wait2(pid).last.success?, log] }
ensure
  (children || []).each { |pid, _| Process.kill(:TERM, pid) rescue nil } if $ERROR_INFO
end

Dir.mktmpdir('jed-ruby-parallel') do |directory|
  case kind
  when 'conformance'
    filter = ARGV.shift || ''
    corpus = ENV.fetch('JED_NATIVE_CORPUS_ROOT', File.join(ROOT, '../../spec/conformance/suites'))
    count = Dir[File.join(corpus, '**/*.test')].count { |path| path.include?(filter) }
    abort "no corpus paths match #{filter.inspect}" if count.zero?
    shards = [jobs, count].min
    results = run_all(Array.new(shards) do |index|
      environment = { 'JED_NATIVE_SHARD' => "#{index}/#{shards}", 'JED_NATIVE_REPORT' => File.join(directory, "#{index}.json") }
      if (transcript = ENV['JED_CONFORMANCE_TRANSCRIPT'])
        environment['JED_CONFORMANCE_TRANSCRIPT'] = "#{transcript}.#{index}"
      end
      [environment, [RbConfig.ruby, File.join(ROOT, 'bin/conformance.rb'), filter], File.join(directory, "#{index}.log")]
    end)
    merged = {}
    results.each_with_index do |(_, log), index|
      report = File.join(directory, "#{index}.json")
      abort "shard #{index} wrote no report:\n#{File.read(log)}" unless File.exist?(report)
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
    if (transcript = ENV['JED_CONFORMANCE_TRANSCRIPT'])
      parts = Array.new(shards) { |index| "#{transcript}.#{index}" }
      lines = parts.flat_map { |path| File.exist?(path) ? File.readlines(path) : [] }
      # A file's lines stay in order; files return to the unsharded runner's path order.
      File.write(transcript, lines.group_by { |line| line[/\A[^\t]*/] }.sort_by(&:first).flat_map(&:last).join)
      FileUtils.rm_f(parts)
    end
    merged['shards'] = shards
    File.write(ENV['JED_NATIVE_REPORT'], "#{JSON.pretty_generate(merged)}\n") if ENV['JED_NATIVE_REPORT']
    puts JSON.generate(merged.except('failures'))
    exit(results.all?(&:first) ? 0 : 1)
  when 'tests'
    names = ENV['JED_NATIVE_TEST_FILES']&.split(',') || Dir[File.join(ROOT, 'test/*_test.rb')].map { |path| File.basename(path) }.sort
    queue = Queue.new
    names.each { |name| queue << name }
    queue.close
    failures = Queue.new
    output = Mutex.new
    Array.new([jobs, names.length].min) do
      Thread.new do
        while (name = queue.pop)
          log = File.join(directory, "#{name}.log")
          pid = Process.spawn({ 'JED_NATIVE_TEST_FILES' => name }, RbConfig.ruby, File.join(__dir__, 'run_tests.rb'), %i[out err] => log)
          success = Process.wait2(pid).last.success?
          failures << name unless success
          output.synchronize { puts File.read(log) } unless success
        end
      end
    end.each(&:join)
    failed = Array.new(failures.size) { failures.pop }.sort
    puts "ruby-native host tests: #{names.length - failed.length}/#{names.length} files passed"
    abort "failed: #{failed.join(', ')}" unless failed.empty?
  else
    abort 'usage: run_parallel.rb conformance [filter] | tests'
  end
end
