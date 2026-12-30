# frozen_string_literal: true

# Which reads fetch a large value (large-values.md §14, §16 and §20). Every
# overflow payload of the file is corrupt behind a good checksum, so a query
# raises XX001 exactly when it reads one. Mirrors lazy_large_values and
# buffered_large_values of the native cores.
require 'tmpdir'
require_relative '../lib/jed_native'

module LazyValuesTest
  PAGE_SIZE = 256

  # The rows, or nil where the query reads a corrupt body.
  METADATA = {
    'SELECT id FROM t' => [[1], [2], [3], [4]],
    'SELECT count(*) FROM t' => [[4]],
    'SELECT id FROM t ORDER BY id + 0 DESC' => [[4], [3], [2], [1]],
    'SELECT sum(octet_length(body)), sum(bit_length(body)), count(body) FROM t' => [[1604, 12_832, 4]],
    'SELECT id, octet_length(body), bit_length(body), body IS NOT NULL FROM t ORDER BY id' =>
      [[1, 600, 4800, true], [2, 400, 3200, true], [3, 600, 4800, true], [4, 4, 32, true]],
    'SELECT count(*) FROM t WHERE octet_length(body) >= 600' => [[2]],
    'SELECT count(*), count(body) FROM t WHERE 100 < octet_length(body) AND bit_length(body) < 4800' => [[1, 1]],
    'SELECT sum(length(body)) FROM t WHERE octet_length(body) < 100' => [[4]],
    'SELECT octet_length(body) FROM t WHERE id = 1' => [[600]],
    'SELECT octet_length(body), sum(bit_length(body)) FROM t GROUP BY octet_length(body) ORDER BY 1' => [[4, 32], [400, 3200], [600, 9600]],
    'SELECT bytes_of(body) FROM t WHERE id = 1' => [[600]],
    'SELECT octet_length(body) FROM t ORDER BY id + 0' => [[600], [400], [600], [4]],
    'SELECT body FROM t WHERE octet_length(body) < 0' => [],
    'SELECT body FROM t WHERE id = 3' => [['x' * 600]],
    'SELECT sum(octet_length(body)), sum(length(body)) FROM t' => nil,
    'SELECT sum(length(body)) FROM t WHERE id = 1' => nil,
    'SELECT sum(length(body)) FROM t WHERE id = 2' => nil,
    "SELECT octet_length(body || 'x') FROM t WHERE id = 1" => nil,
    'SELECT body FROM t WHERE id = 1' => nil,
    'SELECT body FROM t WHERE id = 2' => nil
  }.freeze

  BUFFERED = {
    'SELECT sum(CASE WHEN id > 2 THEN length(body) ELSE 0 END) FROM t' => [[604]],
    'SELECT count(body) FILTER (WHERE id > 2) FROM t' => [[2]],
    'SELECT sum(length(body)) FROM t' => nil,
    'SELECT sum(octet_length(body)) FILTER (WHERE body IS NOT NULL) FROM t' => [[1604]],
    'SELECT a.id, CASE WHEN a.id > 2 THEN length(b.body) END FROM t a JOIN t b ON a.id + 1 = b.id + 1' => [[1, nil], [2, nil], [3, 600], [4, 4]],
    'SELECT a.id, octet_length(b.body) FROM t a LEFT JOIN t b ON a.id < b.id AND b.id = 2 ORDER BY a.id' => [[1, 400], [2, nil], [3, nil], [4, nil]],
    'SELECT a.id, b.body FROM t a JOIN t b ON a.id + 1 = b.id + 1 WHERE a.id = 4' => [[4, 'tiny']],
    'SELECT a.id, length(b.body) FROM t a JOIN t b ON a.id + 1 = b.id + 1' => nil,
    'SELECT id, CASE WHEN id > 2 THEN length(body) END, row_number() OVER (ORDER BY id) FROM t' =>
      [[1, nil, 1], [2, nil, 2], [3, 600, 3], [4, 4, 4]],
    'SELECT id, lag(length(body)) OVER (ORDER BY id) FROM t' => nil,
    'SELECT id, (SELECT count(*) FROM u WHERE u.k = o.body), row_number() OVER (ORDER BY id) FROM t o' => nil
  }.freeze

  class << self
    def run
      Dir.mktmpdir('ruby-lazy-values') do |directory|
        damaged, intact = File.join(directory, 'damaged'), File.join(directory, 'intact')
        [damaged, intact].each { |path| create(path) }
        corrupt_overflow(damaged)
        # Under a ceiling and without one, compiled or evaluated.
        [[METADATA, nil, nil], [METADATA, 1_000_000, nil], [BUFFERED, nil, 0]].each do |cases, ceiling, work_mem|
          expect_outcomes(damaged, cases, ceiling, work_mem)
          same_as_resident(directory, intact, cases, work_mem)
        end
      end
    end

    private

    def filler(size) = Random.new(size).then { |random| Array.new(size) { random.rand(33..126).chr }.join.tr("'", '"') }

    def seed(session)
      session.execute('CREATE TABLE t (id i32 PRIMARY KEY, body text)')
      session.execute("INSERT INTO t VALUES (1, '#{filler(600)}'), (2, '#{filler(200)}#{'y' * 200}'), (3, '#{'x' * 600}'), (4, 'tiny')")
      session.execute('CREATE TABLE u (k text PRIMARY KEY)')
      session.execute("INSERT INTO u VALUES ('tiny')")
      session.execute("CREATE FUNCTION bytes_of(text) RETURNS i32 LANGUAGE internal AS 'text_octet_length'")
    end

    def create(path)
      database = JedNative.create(path, page_size: PAGE_SIZE, locking: :exclusive)
      database.session.tap { |session| seed(session) }.close
      database.close
    end

    def corrupt_overflow(path)
      codec = JedNative::FileFormat.new
      bytes = File.binread(path)
      # Without a manifest, recovery cannot fall back to an earlier commit.
      JedNative::PhysicalImage.meta_pages(codec, PAGE_SIZE, codec.decode_image(bytes, lazy: true)[:meta]).each do |page, raw|
        bytes[page * PAGE_SIZE, PAGE_SIZE] = raw
      end
      damaged = (2...bytes.bytesize / PAGE_SIZE).count do |page|
        raw = bytes.byteslice(page * PAGE_SIZE, PAGE_SIZE)
        next unless raw.getbyte(0) == JedNative::FileFormat::PAGE_OVERFLOW
        raw[16..] = "\xff".b * (PAGE_SIZE - 16)
        raw[12, 4] = [codec.page_crc(raw)].pack('N')
        bytes[page * PAGE_SIZE, PAGE_SIZE] = raw
      end
      raise 'expected overflow pages to corrupt' if damaged < 4
      File.binwrite(path, bytes)
    end

    def with_session(path, ceiling, work_mem)
      database = JedNative.open(path, locking: :exclusive)
      session = database.session
      session.max_cost = ceiling if ceiling
      session.work_mem = work_mem if work_mem
      yield session
    ensure
      session&.close
      database&.close
    end

    def outcome(session, sql)
      result = session.query(sql)
      [result.to_a, result.cost]
    rescue JedNative::Error => error
      raise "#{sql}: #{error.message}" unless error.sqlstate == 'XX001'
      nil
    end

    def expect_outcomes(path, cases, ceiling, work_mem)
      with_session(path, ceiling, work_mem) do |session|
        cases.each do |sql, rows|
          3.times do
            actual = outcome(session, sql)&.first
            raise "#{sql}: #{actual.inspect}, expected #{rows.inspect}" unless actual == rows
          end
        end
      end
    end

    def same_as_resident(directory, path, cases, work_mem)
      resident = JedNative::Database.new(page_size: PAGE_SIZE).session
      seed(resident)
      with_session(path, nil, work_mem) do |session|
        cases.each_key do |sql|
          stored, held = outcome(session, sql), outcome(resident, sql)
          raise "#{sql}: disk #{stored.inspect}, memory #{held.inspect}" unless stored && stored == held
        end
      end
    end
  end
end

LazyValuesTest.run
puts 'lazy values: metadata reads, buffered references and untouched columns ok'
