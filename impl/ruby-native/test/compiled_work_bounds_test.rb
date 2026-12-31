# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# A compiled run takes many rows at once and pays for them together. These tests pin that it still looks at
# the limits while it builds values: neither a ceiling nor the memory account shows what a run built and gave
# back, so the bytes that the process took are measured.
module NativeCompiledWorkBoundsTests
  module_function

  ROWS = 600
  TEXT = ('x' * 1_000_000).freeze
  # What a statement here may allocate, far under the 600 MB of all its values.
  BOUND = 60 << 20

  # Each builds a text of a megabyte for every row.
  BUILT = [
    'SELECT id, name || $1 FROM u',
    'SELECT name || $1, count(*) FROM u GROUP BY 1',
    'SELECT DISTINCT name || $1 FROM u',
    'SELECT id FROM u ORDER BY name || $1 DESC',
    'SELECT id FROM u ORDER BY name || $1 LIMIT 5',
    'SELECT id, lag(name || $1) OVER (ORDER BY id) FROM u',
    "SELECT string_agg(name || $1, ',' ORDER BY id DESC) FROM u",
    'SELECT name || $1 FROM u UNION SELECT name FROM u',
    'WITH q AS MATERIALIZED (SELECT id, name || $1 AS z FROM u) SELECT id FROM q',
    'SELECT x.id, x.z FROM (SELECT id, name || $1 AS z FROM u ORDER BY g, id) x WHERE x.id > 0',
    'SELECT a.id, a.name || $1 FROM u a JOIN u b ON a.id = b.id',
    'SELECT a.id FROM u a JOIN u b ON a.id = b.id ORDER BY a.name || $1',
    'SELECT a.name || $1, count(*) FROM u a JOIN u b ON a.id = b.id GROUP BY 1',
    'SELECT count(*) FROM u a JOIN u b ON a.name || $1 = b.name || $1'
  ].freeze

  def database
    JedNative.memory do |database|
      session = database.session
      session.execute('CREATE TABLE u (id i32 PRIMARY KEY, g i32, name text, f f64)')
      session.execute("INSERT INTO u SELECT g, g % 50, 'u' || g, g + 0.5 FROM generate_series(1, #{ROWS}) AS s(g)")
      session.close
      yield database
    end
  end

  def session(database, options)
    session = database.session
    session.engine.instance_variable_set(:@native_compilation_immediate, true)
    options.each { |name, value| session.public_send(:"#{name}=", value) }
    yield session
  ensure
    session&.close
  end

  # The bytes allocated in the block, with nothing collected meanwhile.
  def allocated
    GC.start
    GC.disable
    before = GC.stat(:malloc_increase_bytes)
    yield
    GC.stat(:malloc_increase_bytes) - before
  ensure
    GC.enable
  end

  def outcome(session, sql, *parameters)
    cursor = session.query(sql, *parameters)
    count = 0
    cursor.each { count += 1 }
    [count, cursor.cost]
  rescue JedNative::Error => error
    error.sqlstate
  end

  def bounded(sql, options)
    result = nil
    bytes = database { |database| break session(database, options) { |session| allocated { result = yield session } } }
    raise "#{sql} with #{options} allocated #{bytes >> 20} MB: #{result.inspect}" if bytes > BOUND
    result
  end

  def a_ceiling_ends_a_run
    BUILT.each do |sql|
      result = bounded(sql, max_cost: 5_000_000) { |session| outcome(session, sql, TEXT) }
      raise "#{sql}: #{result.inspect}" unless result == '54P01'
    end
  end

  # The ceiling is far away, or there is none.
  def an_account_without_room_ends_a_run
    BUILT.each do |sql|
      next if sql == BUILT.first || sql == BUILT.last || sql.include?('a.id, a.name')
      [{ max_query_memory_bytes: 8 << 20 }, { max_query_memory_bytes: 8 << 20, max_cost: 1 << 40 }].each do |options|
        result = bounded(sql, options) { |session| outcome(session, sql, TEXT) }
        raise "#{sql} with #{options}: #{result.inspect}" unless result == '54P05'
      end
    end
  end

  # No account holds the rows of a cursor, so the ones built ahead of it stay few.
  def a_cursor_builds_few_values_ahead
    [BUILT.first, "SELECT id, string_to_array(name || $1, 'x') FROM u WHERE id < 300", 'SELECT x.name || $1 FROM (SELECT name FROM u ORDER BY g, id LIMIT 500) x'].each do |sql|
      text = sql.include?('array') ? TEXT[0, 20_000] : TEXT
      bounded(sql, {}) do |session|
        cursor = session.query(sql, text)
        3.times { cursor.next }
        cursor.close
      end
    end
  end

  # A value kept outside its leaf is read where a row needs it, not for a whole run.
  def stored_values_are_read_late
    Dir.mktmpdir do |directory|
      path, random = File.join(directory, 'large.jed'), Random.new(1)
      JedNative.create(path, synchronous: :off) do |database|
        session = database.session
        session.execute('CREATE TABLE large (id i32 PRIMARY KEY, g i32, c text)')
        200.times { |id| session.execute('INSERT INTO large VALUES ($1, $2, $3)', id, id % 7, random.bytes(100_000).unpack1('H*')) }
        session.close
        ['SELECT id, c FROM large', 'SELECT id, c FROM large WHERE g < 6', 'SELECT id, length(c) FROM large', 'SELECT id, upper(c) FROM large WHERE g > 0',
         'SELECT id, c FROM large ORDER BY g, id LIMIT 3', 'SELECT id, length(c) FROM large ORDER BY g DESC, id LIMIT 3'].each do |sql|
          [{}, { max_cost: 1 << 40 }].each do |options|
            session(database, options) do |session|
              bytes = allocated do
                cursor = session.query(sql)
                3.times { cursor.next }
                cursor.close
              end
              raise "#{sql} with #{options} allocated #{bytes >> 20} MB" if bytes > 35 << 20
            end
          end
        end
      end
    end
  end

  # Frames that start anew at each row go through rows again, which costs far more than reading them.
  module MovingSums
    CALLS = []
    def float_sums(...) = (CALLS << :float; super)
    def sums(...) = (CALLS << :sum; super)
    def extremes(...) = (CALLS << :extreme; super)
  end
  JedNative::MovingFrames.singleton_class.prepend(MovingSums)

  def moving_frames_look_at_the_ceiling_first
    frame = 'OVER (ORDER BY id ROWS BETWEEN CURRENT ROW AND 400 FOLLOWING)'
    ["sum(f) #{frame}", "max(id) #{frame}", "avg(f) #{frame}"].each do |call|
      sql = "SELECT id, #{call} FROM u"
      database do |database|
        MovingSums::CALLS.clear
        session(database, max_cost: 1 << 40) { |session| outcome(session, sql) }
        raise "#{sql} no longer runs by pass" if MovingSums::CALLS.empty?
        MovingSums::CALLS.clear
        result = session(database, max_cost: 20_000) { |session| outcome(session, sql) }
        raise "#{sql}: #{result.inspect}, #{MovingSums::CALLS.inspect}" unless result == '54P01' && MovingSums::CALLS.empty?
      end
    end
  end

  # Counts the grouping sets that were folded.
  module FoldedSets
    TALLY = Hash.new(0)
    def set_rows(...) = super.tap { TALLY[:sets] += 1 }
  end
  JedNative::GroupedColumns::Grouping.prepend(FoldedSets)

  def grouping_sets_look_at_the_limits
    sql = 'SELECT count(*), sum(f) FROM u GROUP BY CUBE (id, g, name, id + 1, id + 2, g + 1, g + 2, g + 3)'
    [[{ max_cost: 40_000 }, '54P01'], [{ max_query_memory_bytes: 2_000_000 }, '54P05']].each do |limits, state|
      FoldedSets::TALLY.clear
      result = database { |database| break session(database, limits) { |session| outcome(session, sql) } }
      raise "#{limits}: #{result.inspect}, #{FoldedSets::TALLY}" unless result == state && FoldedSets::TALLY[:sets] < 60
    end
  end

  # Rows in scratch are small in the account whatever their size.
  def rows_leave_scratch_in_short_runs
    file = JedNative::ScratchFile.new
    300.times { |number| file.append([number, number < 200 ? 'a' : TEXT]) }
    slices = file.each_slice(256).to_a
    raise slices.map(&:length).inspect unless slices.first.length.between?(201, 206) && slices.drop(1).all? { |slice| slice.length <= 6 } && slices.flatten(1).map(&:first) == (0...300).to_a
  ensure
    file&.close
  end

  def run
    a_ceiling_ends_a_run
    an_account_without_room_ends_a_run
    a_cursor_builds_few_values_ahead
    stored_values_are_read_late
    moving_frames_look_at_the_ceiling_first
    grouping_sets_look_at_the_limits
    rows_leave_scratch_in_short_runs
    puts 'ruby-native compiled work: bounds passed'
  end
end

NativeCompiledWorkBoundsTests.run if $PROGRAM_NAME == __FILE__
