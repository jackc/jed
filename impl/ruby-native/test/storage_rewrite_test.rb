# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

module RubyRewriteTest
  def self.assert(condition, message)
    raise message unless condition
  end

  # A leaf that stores a column as a dictionary keeps the pointers to its large values there.
  def self.dictionary_chains(directory)
    texts = (1..3).map { |seed| Random.new(seed).bytes(5000).unpack1('H*') }
    rows = [['x'], [texts[0]], ['x'], [texts[1]], ['x'], [nil], ['x'], [texts[2]], ['x'], ['x'], ['x']]
    { 'plain' => nil, 'encrypted' => JedNative::Credential.key("\x4A".b * 32) }.each do |name, credential|
      path, copy = File.join(directory, "#{name}.jed"), File.join(directory, "#{name}-copy.jed")
      JedNative.create(path, fsync: false, credential: credential) do |database|
        session = database.session
        session.execute('CREATE TABLE t (id i32 PRIMARY KEY, v text)')
        rows.each_with_index { |(text), id| session.execute('INSERT INTO t VALUES ($1, $2)', id, text) }
        leaf = database.engine.instance_variable_get(:@tables)['t'][:rows].tree
        regions = leaf.pool.page(leaf.page)[:payload]
        assert(regions.include?([JedNative::FileFormat::REGION_DICT, 5].pack('Cn')), 'the leaf has no dictionary of five entries')
        database.backup(copy, form: :compacted)
        database.compact
        assert(session.query('SELECT v FROM t ORDER BY id').rows == rows, "compaction changed the large values of a dictionary (#{name})")
        assert(database.integrity_check.findings.empty?, "compaction damaged a dictionary's chains (#{name})")
      end
      [path, copy].each do |file|
        JedNative.open(file, credential: credential) do |database|
          assert(database.query('SELECT v FROM t ORDER BY id').rows == rows, "a rewritten file lost a large value (#{name})")
          assert(database.integrity_check.findings.empty?, "a rewritten file is damaged (#{name})")
        end
      end
    end
  end

  def self.run
    fixtures = File.expand_path('../../../spec/fileformat/fixtures', __dir__)
    count = 0
    images = Dir[File.join(fixtures, '*_table.jed')] +
             %w[empty_db.jed one_table_empty.jed tall_tree.jed collation_skew_twin.jed encrypted_empty_db.jed
                encrypted_catalog.jed multiway_split.jed].map { |name| File.join(fixtures, name) }
    images.sort.each do |path|
      name = File.basename(path)
      # Rekey uses the operation-specific stream in encryption_test.rb.
      next if name == 'encrypted_rekey_index_table.jed'
      bytes = File.binread(path)
      page_size = bytes.byteslice(8, 4).unpack1('N') # the header's page size (format.md)
      codec = JedNative::FileFormat.new
      if name.start_with?('encrypted_')
        # The golden is its own from-scratch image: rewriting it node for node under a fresh stream
        # from the goldens' seed (after their key-block draws) reproduces it (encrypted.md §7–§8).
        page_size = 1024
        key = JedNative::Credential.key("\x4A".b * 32)
        random = JedNative::SeededRandom.new(0x4A454442)
        random.bytes(32)
        random.bytes(32)
        random.bytes(12)
        unlocked = JedNative::PageCodec.unlock(bytes.byteslice(2048, 1024), bytes.byteslice(3072, 1024), key, random)
        codec = JedNative::FileFormat.new(crypto: unlocked)
      end
      state = codec.decode_image(bytes, lazy: true)
      writer = codec.encrypted? ? codec.reader(crypto: codec.crypto.fork) : codec
      output = JedNative::PageBuffer.new(page_size, bytes.bytesize / page_size)
      JedNative::PhysicalImage.new(writer, page_size, source_image: bytes, source_codec: codec).write(state, state[:meta][:txid]) do |page, block|
        output[page * page_size, page_size] = block
      end
      assert(bytes == output.to_s, "physical rewrite differs from shared fixture #{File.basename(path)}")
      count += 1
    end
    puts "ruby-native rewrite: #{count} shared byte fixtures passed"
    Dir.mktmpdir('jed-ruby-rewrite') do |directory|
      path = File.join(directory, 'source.jed')
      database = JedNative.create(path, page_size: 512, fsync: false)
      session = database.session
      session.execute('CREATE TABLE t(id i32 PRIMARY KEY, v text, r int4range)')
      session.execute("INSERT INTO t SELECT i, 'abcdefghij' || i::text, int4range(i,i+2) FROM generate_series(1,80) i")
      session.execute('CREATE INDEX ti ON t((id % 3))')
      session.execute('CREATE INDEX tr ON t USING gist(r)')
      # Incompressible payload forces an overflow chain on these small pages.
      text = (0...3200).map { |i| ((i * 113 + i * i / 7) % 90 + 33).chr }.join
      session.execute('UPDATE t SET v=$1 WHERE id=1', text)
      session.execute('DELETE FROM t WHERE id>20')
      storage = session.engine.instance_variable_get(:@storage)
      original = storage.meta.dup
      compacted = File.join(directory, 'compacted.jed')
      identical = File.join(directory, 'identical.jed')
      storage.backup(compacted, form: :compacted)
      storage.backup(identical, form: :page_identical)
      codec = JedNative::FileFormat.new
      compact_state = codec.decode_image(File.binread(compacted))
      identical_state = codec.decode_image(File.binread(identical))
      assert(compact_state[:tables].first[:rows] == identical_state[:tables].first[:rows], 'backup rows differ')
      assert(compact_state[:meta][:txid] == original[:txid] + 1, 'compacted version')
      assert(identical_state[:meta][:txid] == original[:txid], 'identical version')
      assert(identical_state[:meta][:page_count] == original[:page_count], 'identical page count')
      session.close
      storage.compact
      assert(File.binread(path) == File.binread(compacted), 'compaction and backup differ byte-for-byte')
      first = File.binread(path)
      storage.compact
      second = File.binread(path)
      normalize = lambda do |image|
        body = image.byteslice(1024..).dup
        (0...body.bytesize).step(512) do |offset|
          body[offset + 2, 2] = "\0" * 2
          body[offset + 12, 4] = "\0" * 4
        end
        body
      end
      assert(normalize.call(first) == normalize.call(second), 'second compaction changed body beyond stamps/checksums')
      database.close
      reopened = JedNative.open(path)
      assert(reopened.execute('SELECT v FROM t WHERE id=1').rows == [[text]], 'compaction changed overflow text')
      reopened.close
      dictionary_chains(directory)
      puts 'ruby-native rewrite: backup forms, compaction, overflow and fixed point passed'
    ensure
      session&.close
      database&.close
      reopened&.close
    end
  end
end

RubyRewriteTest.run
