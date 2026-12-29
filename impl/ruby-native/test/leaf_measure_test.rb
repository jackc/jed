# frozen_string_literal: true

require 'tmpdir'
require_relative 'leaf_size_assertions'

# Leaf sizes kept through edits (leaf_measure.rb) and commits that read only what they change. The
# corpus pins the resulting tree shapes and bytes; it cannot see how they were computed.
module RubyLeafMeasureTest
  module_function

  def assert(condition, message) = condition || raise(message)

  def big_endian_integers
    codec = JedNative::FileFormat.new
    random = Random.new(7)
    [1, 2, 3, 4, 7, 8, 16, 33].each do |width|
      [0, 1, (1 << (8 * width)) - 1, random.rand(1 << (8 * width))].each do |value|
        bytes = Array.new(width) { |i| (value >> (8 * (width - 1 - i))) & 0xFF }.pack('C*')
        assert(codec.be_bytes(value, width) == bytes, "be_bytes(#{value}, #{width})")
        assert(codec.be_uint(bytes) == value, "be_uint of #{width} bytes")
      end
      assert(codec.be_bytes(1 << (8 * width), width) == "\0".b * width, 'be_bytes keeps only its width')
    end
    assert(codec.be_bytes(5, 0) == '' && codec.be_uint('') == 0, 'zero-width integers')
  end

  COLUMNS = {
    'i32' => ->(r) { r.rand(9).zero? ? r.rand(1 << 30) : r.rand(300) },
    'i64' => ->(r) { 10**12 + r.rand(r.rand(9).zero? ? 1 << 40 : 70_000) },
    'boolean' => ->(r) { r.rand(2).zero? },
    'decimal(10,2)' => ->(r) { "#{r.rand(5000)}.#{10 + r.rand(90)}" },
    'text' => ->(r) { "'#{r.rand(9).zero? ? 'x' * r.rand(700) : %w[alpha beta gamma][r.rand(3)]}'" },
    'i32[]' => ->(r) { "'{#{Array.new(r.rand(r.rand(9).zero? ? 30 : 4)) { r.rand(50) }.join(',')}}'" },
    'f64' => ->(r) { r.rand.round(3) }
  }.freeze

  # Random edits on small pages; LeafSizeAssertions compares every size the edits ask for.
  def random_edits(database, seed)
    random = Random.new(seed)
    value = ->(make) { random.rand(8).zero? ? 'NULL' : make.call(random) }
    names = COLUMNS.keys.each_index.map { |i| "c#{i}" }
    database.execute("CREATE TABLE t (id i64 PRIMARY KEY, #{names.zip(COLUMNS.keys).map { |pair| pair.join(' ') }.join(', ')})")
    ids = []
    60.times do
      case random.rand(4)
      when 0, 1
        fresh = Array.new(12) { random.rand(5000) }.uniq - ids
        ids += fresh
        rows = fresh.map { |id| "(#{id}, #{COLUMNS.values.map { |make| value.call(make) }.join(', ')})" }
        database.execute("INSERT INTO t VALUES #{rows.join(', ')}") unless rows.empty?
      when 2
        column = random.rand(names.length)
        targets = ids.sample(5, random: random)
        database.execute("UPDATE t SET #{names[column]} = #{value.call(COLUMNS.values[column])} WHERE id IN (#{targets.join(',')})") unless targets.empty?
      else
        gone = ids.sample(15, random: random)
        ids -= gone
        database.execute("DELETE FROM t WHERE id IN (#{gone.join(',')})") unless gone.empty?
      end
    end
    found = database.query('SELECT id FROM t ORDER BY id').rows.flatten
    assert(found == ids.sort, 'edited rows differ')
  end

  def measures_follow_edits
    LeafSizeAssertions.checked = 0
    Dir.mktmpdir('jed-ruby-leaf-measure') do |directory|
      3.times do |seed|
        JedNative.memory(page_size: 1024) { |database| random_edits(database, seed) }
        database = JedNative.create(File.join(directory, "#{seed}.jed"), page_size: 1024)
        random_edits(database, seed)
        database.close
      end
    end
    assert(LeafSizeAssertions.checked > 1000, 'the edits asked for no leaf sizes')
  end

  module CountLeaves
    class << self
      attr_accessor :pages
    end
    def leaf(index, *)
      CountLeaves.pages&.add(index)
      super
    end
  end
  JedNative::LeafPool.prepend(CountLeaves)

  # A commit knows its changed tables by their tree roots, so it does not read them to compare them.
  # The few leaves beyond the edited one are the catalog's.
  def a_commit_reads_only_its_change
    Dir.mktmpdir('jed-ruby-leaf-measure') do |directory|
      database = JedNative.create(File.join(directory, 'db.jed'), page_size: 512)
      database.execute('CREATE TABLE t (id i64 PRIMARY KEY, v i64)')
      database.execute('INSERT INTO t SELECT g, g FROM generate_series(1, 2000) g')
      nodes = database.engine.tables['t'][:native_primary_metadata][:node_count]
      CountLeaves.pages = Set.new
      database.execute('UPDATE t SET v = -1 WHERE id = 1000')
      read, CountLeaves.pages = CountLeaves.pages.length, nil
      assert(nodes > 10 && read <= 4, "a one-row update decoded #{read} leaves of #{nodes} nodes")
      # The row store differs although the value does not (change-notifications.md §2.1).
      version = database.data_version('main')
      database.execute('UPDATE t SET v = -1 WHERE id = 1000')
      assert(database.data_version('main') == version + 1, 'an update to the same value did not commit')
      database.execute('UPDATE t SET v = -1 WHERE id = -5')
      assert(database.data_version('main') == version + 1, 'a zero-row update committed')
      database.close
    end
  end

  def run
    big_endian_integers
    measures_follow_edits
    a_commit_reads_only_its_change
    puts "ruby-native leaf measures: #{LeafSizeAssertions.checked} sizes checked"
  end
end

RubyLeafMeasureTest.run
