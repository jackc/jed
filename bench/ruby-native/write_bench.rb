#!/usr/bin/env ruby
# frozen_string_literal: true

# Explicit write benchmark of the Ruby core: one-row and bulk writes of a plain table and of one with a
# secondary index, a unique key and a foreign key, in memory and on a file. The file commits with
# synchronous = off, so the disk's barrier is left out. Compare runs at several row counts: a one-row
# write must not grow with its table.
# usage: write_bench.rb [ROWS] [NAME-REGEX] [SECONDS]
require 'json'
require 'tmpdir'
require_relative '../../impl/ruby-native/lib/jed_native'

module RubyWriteBench
  COLUMNS = '(id i32 PRIMARY KEY, a i32, b i64, c text, d numeric(12,2))'
  SOURCE = "SELECT i, (i*7919)%%1000, (i::i64*104729)%%1000003, 'name' || (i%%500)::text, (i%%10000)+0.25 FROM generate_series(0, %d) g(i)"

  module_function

  def setup(session, rows)
    session.execute("CREATE TABLE t #{COLUMNS}")
    session.execute("INSERT INTO t #{format(SOURCE, rows - 1)}")
    session.execute("CREATE TABLE source #{COLUMNS}")
    session.execute("INSERT INTO source #{format(SOURCE, 999)}")
    session.execute("CREATE TABLE loaded #{COLUMNS}")
    session.execute('CREATE TABLE parent (id i32 PRIMARY KEY)')
    session.execute('INSERT INTO parent SELECT i FROM generate_series(0, 9) g(i)')
    session.execute('CREATE TABLE ti (id i32 PRIMARY KEY, a i32, k i64 UNIQUE, p i32 REFERENCES parent, c text)')
    session.execute('CREATE INDEX ON ti (a)')
    session.execute("INSERT INTO ti SELECT i, i%1000, i, i%10, 'name' || (i%500)::text FROM generate_series(0, #{rows - 1}) g(i)")
  end

  # Name => what one run does, given its number.
  def cases(database, session, rows)
    prepared = lambda do |sql, &arguments|
      statement = database.prepare(sql)
      ->(run) { session.execute_prepared(statement, *arguments.call(run)) }
    end
    range = ->(run) { [(run * 7) % (rows - 100), (run * 7) % (rows - 100) + 99] }
    one = database.prepare("INSERT INTO loaded VALUES ($1, 1, 2, 'x', 1.5)")
    delete = database.prepare('DELETE FROM t WHERE id = $1')
    insert = database.prepare("INSERT INTO t VALUES ($1, 1, 2, 'x', 1.5)")
    {
      update_1: prepared.call('UPDATE t SET a = a + 1 WHERE id = $1') { |run| [run * 7 % rows] },
      insert_1: prepared.call("INSERT INTO t VALUES ($1, 1, 2, 'x', 1.5)") { |run| [rows + run] },
      delete_1_insert_1: ->(run) { [delete, insert].each { |statement| session.execute_prepared(statement, run * 7 % rows) } },
      update_100: prepared.call('UPDATE t SET a = a + 1 WHERE id BETWEEN $1 AND $2', &range),
      transaction_insert_100: lambda do |run|
        session.execute('BEGIN')
        100.times { |row| session.execute_prepared(one, 1_000_000_000 + run * 100 + row) }
        session.execute('COMMIT')
      end,
      indexed_update_key: prepared.call('UPDATE ti SET a = a + 1 WHERE id = $1') { |run| [run * 7 % rows] },
      indexed_update_other: prepared.call('UPDATE ti SET p = (p + 1) % 10 WHERE id = $1') { |run| [run * 7 % rows] },
      indexed_insert_1: prepared.call("INSERT INTO ti VALUES ($1, 5, $1, 1, 'x')") { |run| [rows + run] },
      indexed_update_100: prepared.call('UPDATE ti SET a = a + 1 WHERE id BETWEEN $1 AND $2', &range),
      indexed_insert_100: prepared.call("INSERT INTO ti SELECT i, i%7, i, i%10, 'z' FROM generate_series($1::i32, $2::i32) g(i)") do |run|
        [rows * 10 + run * 100, rows * 10 + run * 100 + 99]
      end,
      load_values_1000: lambda do |run|
        first = 1_100_000_000 + run * 1000
        values = (first...first + 1000).map { |id| "(#{id},#{id * 7919 % 1000},#{id * 104_729 % 1_000_003},'name#{id * 31 % 500}',#{id * 37 % 10_000}.25)" }
        session.execute("INSERT INTO loaded VALUES #{values.join(',')}")
      end,
      load_select_1000: prepared.call('INSERT INTO loaded SELECT id + $1::i32, a, b, c, d FROM source') { |run| [1_500_000_000 + run * 1000] }
    }
  end

  # The median time of a run in microseconds, after a first tenth that is left out.
  def measure(work, seconds)
    times = []
    stop = clock + seconds
    while clock < stop || times.length < 5
      start = clock
      work.call(times.length)
      times << clock - start
    end
    kept = times.drop(times.length / 10).sort
    { runs: times.length, median_us: (kept[kept.length / 2] * 1e6).round(1) }
  end

  def clock = Process.clock_gettime(Process::CLOCK_MONOTONIC)

  def run(database, rows, wanted, seconds)
    session = database.session
    start = clock
    setup(session, rows)
    results = { setup: { runs: 1, median_us: ((clock - start) * 1e6).round(1) } }
    cases(database, session, rows).each { |name, work| results[name] = measure(work, seconds) if wanted.match?(name.to_s) }
    session.close
    results
  end

  def main(rows, wanted, seconds)
    results = { memory: JedNative.memory { |database| run(database, rows, wanted, seconds) } }
    Dir.mktmpdir('jed-write-bench') do |directory|
      path = File.join(directory, 'bench.jed')
      results[:file] = JedNative.create(path, locking: :exclusive, synchronous: :off) { |database| run(database, rows, wanted, seconds) }
    end
    puts JSON.pretty_generate(rows: rows, ruby: RUBY_DESCRIPTION, results: results)
  end
end

RubyWriteBench.main(Integer(ARGV[0] || 10_000), Regexp.new(ARGV[1] || ''), Float(ARGV[2] || 1)) if $PROGRAM_NAME == __FILE__
