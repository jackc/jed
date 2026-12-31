# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# SQL result/cost cases are shared corpus entries. These checks cover the host
# scratch lifetime, accounting ownership, and bounded run/partition invariants.
module NativeSpillTests
  module_function
  def run
    engine = JedNative::Engine.new(work_mem: 96)
    engine.define_singleton_method(:spill_available?) { true }
    account = JedNative::QueryMemoryAccount.new(96)
    engine.instance_variable_set(:@query_memory, account)
    input = 513.times.map { |index| [index % 17, index] }
    spool = JedNative::RowSpool.new(engine)
    input.each { |row| spool.push(row) }
    raise 'row spool did not spill' unless spool.spilled?
    raise 'spool replay changed rows' unless spool.to_a == input && spool.to_a == input
    raise 'spilled rows retained a memory charge' unless account.used.zero?
    spool.close

    sorter = JedNative::ExternalSorter.new(engine) { |left, right| left[0] <=> right[0] }
    input.each { |row| sorter.push(row) }
    raise 'run inventory grew with row count' unless sorter.instance_variable_get(:@runs).compact.length <= input.length.bit_length
    raise 'external merge was not stable' unless sorter.to_a == input.sort_by { |row| [row[0], row[1]] }
    sorter.close
    raise 'sort charge leaked' unless account.used.zero?

    state = JedNative::SpillStateMap.new(engine)
    input.each { |key, ordinal| state.put([key], [ordinal]) }
    17.times do |key|
      found, value = state.get([key])
      raise 'disk map did not return newest state' unless found && value == [input.reverse.find { |row| row[0] == key }[1]]
    end
    state.close
    rows = JedNative::SpillHashRows.new(engine)
    input.each { |key, ordinal| rows.push(key, [ordinal]) }
    17.times do |key|
      raise 'disk hash replay changed fold order' unless rows.each(key).to_a == input.select { |row| row[0] == key }.map { |row| [row[1]] }
    end
    rows.close
    raise 'scratch state charge leaked' unless account.used.zero?
    spilled_nan_groups
    spilled_json
    puts 'ruby-native spill: bounded runs, stable merge, repeatable spools, disk state and memory release passed'
  end

  # A NaN read back from scratch is a new object, which a Ruby hash takes for another key.
  def spilled_nan_groups
    Dir.mktmpdir do |directory|
      JedNative.create(File.join(directory, 'nan.jed'), locking: :exclusive, work_mem: 600) do |database|
        database.execute('create table n (id int primary key, f float8)')
        database.execute("insert into n select i, case when i % 3 = 0 then 'NaN'::float8 else (i % 40)::float8 end from generate_series(1, 400) g(i)")
        rows = database.execute('select f, count(*), count(distinct f) from n group by f order by f').rows
        expected = (1..400).reject { |i| (i % 3).zero? }.group_by { |i| (i % 40).to_f }.sort.map { |key, ids| [key, ids.length, 1] }
        raise 'spilled groups changed' unless rows[0...-1] == expected
        raise 'spilled NaN keys split their group' unless rows.last[0].nan? && rows.last.drop(1) == [133, 1]
      end
    end
  end

  # A json is read only when something asks for its value, also after scratch gives it back.
  def spilled_json
    Dir.mktmpdir do |directory|
      JedNative.create(File.join(directory, 'json.jed'), locking: :exclusive, work_mem: 600) do |database|
        database.execute('create table d (id int primary key, k int)')
        database.execute('insert into d select i, i % 200 from generate_series(1, 400) g(i)')
        lists = database.execute('select json_agg(id order by id) from d group by k order by k').rows.map { |row| row[0].value.map(&:to_s) }
        raise 'a spilled json lost its value' unless lists == [%w[200 400], *(1..199).map { |k| [k.to_s, (k + 200).to_s] }]
      end
    end
  end
end

NativeSpillTests.run
