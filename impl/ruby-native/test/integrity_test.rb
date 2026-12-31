# frozen_string_literal: true

# The integrity check (spec/design/integrity-check.md). The damaged fixtures pin the cross-core
# report (spec/fileformat/integrity/*.json); every clean golden checks clean; the rest is host-API
# surface the fixtures cannot express: 42704, truncation, in-memory and attached databases, a check
# beside an open writer, and the live-only kinds that need damage done after open.
require 'json'
require 'tmpdir'
require 'fileutils'
require_relative '../lib/jed_native'

module RubyIntegrityTest
  ROOT = File.expand_path('../../../spec', __dir__)
  FIXTURES = File.join(ROOT, 'fileformat', 'integrity')
  GOLDENS = File.join(ROOT, 'fileformat', 'fixtures')

  def self.assert(value, message = 'assertion failed')
    raise message unless value
  end

  def self.error(code)
    yield
  rescue JedNative::Error => exception
    assert(exception.sqlstate == code, "expected #{code}, got #{exception.sqlstate}: #{exception.message}")
  else
    raise "expected #{code}"
  end

  def self.contract(report)
    { 'findings' => report.findings.map do |f|
        { 'kind' => f.kind, 'database' => f.database, 'object' => f.object, 'page' => f.page,
          'key' => f.key&.unpack1('H*') }
      end,
      'truncated' => report.truncated,
      'skipped' => report.skipped.map { |s| { 'object' => s.object, 'reason' => s.reason } },
      'pages' => report.pages, 'rows' => report.rows }
  end

  def self.golden_environment
    environment = JedNative::Environment.new
                                         .load_unicode_data(File.binread(File.join(ROOT, 'collation', 'fixtures', 'unicode.jucd')))
                                         .load_time_zone_data(File.binread(File.join(ROOT, 'tz', 'fixtures', 'tzdata.jtz')))
    environment.register_function(name: 'geo_hash', args: ['i64'], returns: 'i64', volatility: :immutable,
                                  component_id: 'com.example/geo_hash', semantic_version: 1) { |value| value * 10 }
  end

  def self.with_copy(source, dir, **options)
    path = File.join(dir, File.basename(source))
    FileUtils.cp(source, path)
    database = JedNative.open(path, read_only: true, **options)
    yield database
  ensure
    database&.close
    FileUtils.rm_f(path)
    FileUtils.rm_rf("#{path}.lock")
  end

  def self.registry
    text = File.read(File.join(ROOT, 'integrity', 'findings.toml'))
    kinds = text.scan(/^kind = "([a-z_]+)"/).flatten
    reasons = text.scan(/^reason = "([a-z_]+)"/).flatten
    assert(kinds.sort == JedNative::INTEGRITY_KINDS.sort, "finding kinds differ from the registry: #{kinds - JedNative::INTEGRITY_KINDS} / #{JedNative::INTEGRITY_KINDS - kinds}")
    assert(reasons.sort == JedNative::INTEGRITY_SKIP_REASONS.sort, 'skip reasons differ from the registry')
  end

  def self.fixtures
    count = 0
    Dir.mktmpdir('jed-ruby-integrity') do |dir|
      Dir[File.join(FIXTURES, '*.json')].sort.each do |spec|
        fixture = JSON.parse(File.read(spec))
        with_copy(File.join(FIXTURES, fixture['fixture']), dir) do |database|
          fixture['runs'].each do |run|
            report = database.integrity_check('main', level: run['level'], max_findings: run['max_findings'],
                                                      constraints: run.fetch('constraints', false))
            label = "#{fixture['fixture']} #{run['level']} #{run['max_findings']} #{run.fetch('constraints', false)}"
            actual = contract(report)
            assert(actual == run['report'], "#{label}:\nexpected #{JSON.generate(run['report'])}\n     got #{JSON.generate(actual)}")
            assert(report.ok? == (run['report']['findings'].empty? && !run['report']['truncated']), label)
            count += 1
          end
        end
      end
    end
    assert(count.positive?)
    count
  end

  NOT_CLEAN = ->(name) { name.start_with?('malformed_') || %w[cow_invalid_free_list.jed collation_skew_corrupt.jed].include?(name) }

  def self.clean_goldens
    environment = golden_environment
    checked = 0
    Dir.mktmpdir('jed-ruby-integrity-goldens') do |dir|
      Dir[File.join(GOLDENS, '*.jed')].sort.each do |path|
        name = File.basename(path)
        next if NOT_CLEAN.call(name)

        credential = name.start_with?('encrypted_') ? JedNative::Credential.key("\x4A".b * 32) : nil
        # host_inet_table checks under the inet extension; host_layouts_table opens without the
        # layouts extension, so icase's custom key is unknown (host-types.md §2.3).
        golden_env = %w[host_inet_table.jed host_exclude_table.jed].include?(name) ? JedNative::HostExt.load('inet', environment) : environment
        expected_skips = case name
                         when 'host_layouts_table.jed' then [%w[s_v missing_host_type]]
                         when 'host_gin_table.jed' then [%w[t_s missing_host_type]]
                         when 'hostfunc_generic_index_table.jed' then [%w[t_gen_idx missing_host_function], %w[t_mix_idx missing_host_function]]
                         when 'unparsable_gist_expression.jed' then [%w[addr_g unparsable_definition]]
                         else []
                         end.map { |object, reason| { 'object' => object, 'reason' => reason } }
        with_copy(path, dir, environment: golden_env, credential: credential) do |database|
          %i[quick full].each do |level|
            report = database.integrity_check(level: level, max_findings: 0)
            assert(report.findings.empty?, "#{name} #{level}: #{contract(report)['findings']}")
            next if name == 'unparsable_definitions.jed' && level == :full

            skips = contract(report)['skipped']
            assert(skips == (level == :full ? expected_skips : []), "#{name} #{level} skipped #{skips}")
          end
          report = database.integrity_check(max_findings: 0, constraints: true)
          assert(report.findings.empty?, "#{name} constraints: #{contract(report)['findings']}")
          next if name == 'unparsable_definitions.jed'

          assert(contract(report)['skipped'] == expected_skips, "#{name} constraints skipped #{contract(report)['skipped']}")
        end
        checked += 1
      end
    end
    checked
  end

  # The open-time SQL cases exercise catalog/root failures. Leaves are
  # demand-read, and an integrity walk must report any damage there.
  def self.malformed_goldens
    rejected = checked = 0
    environment = JedNative::HostExt.load('layouts', golden_environment)
    Dir.mktmpdir('jed-ruby-malformed') do |dir|
      Dir[File.join(GOLDENS, '*.jed')].sort.each do |path|
        name = File.basename(path)
        next unless name.start_with?('malformed_') || name == 'cow_invalid_free_list.jed'

        if name.start_with?('malformed_binding_', 'malformed_gist_expression_') ||
           %w[cow_invalid_free_list.jed malformed_decimal_scale.jed malformed_fk_type.jed malformed_generated_flags.jed
              malformed_interior_cycle.jed malformed_missing_type.jed malformed_virtual_flags.jed].include?(name)
          error('XX001') { with_copy(path, dir, environment: environment) { raise "opened damaged catalog #{name}" } }
          rejected += 1
          next
        end

        with_copy(path, dir, environment: environment) do |database|
          %i[quick full].each do |level|
            report = database.integrity_check(level: level, max_findings: 0)
            assert(!report.ok? && report.findings.any?, "undetected #{name} damage at #{level}")
          end
          checked += 1
        end
      end
    end
    [rejected, checked]
  end

  # The definition-level skips (§3.5) need this binary's parser and an environment, which the
  # reference lacks, so no shared fixture expresses them.
  def self.definition_skips
    Dir.mktmpdir('jed-ruby-integrity-skips') do |dir|
      skips = ->(report) { report.skipped.map { |s| [s.object, s.reason] } }
      with_copy(File.join(GOLDENS, 'unparsable_definitions.jed'), dir, environment: golden_environment) do |database|
        assert(database.integrity_check(level: :quick).skipped.empty?)
        full = database.integrity_check
        assert(full.findings.empty?)
        expected = [%w[e_r_excl unparsable_definition], %w[p_future_idx unparsable_definition], %w[x_future_idx unparsable_definition]]
        assert(skips.call(full) == expected, "unparsable full: #{skips.call(full)}")
        constrained = database.integrity_check(constraints: true)
        assert(skips.call(constrained) == expected + [%w[c_v_check unparsable_definition], %w[e_r_excl unparsable_definition]], "unparsable constraints: #{skips.call(constrained)}")
      end
      geo = lambda do |version|
        JedNative::Environment.new.register_function(name: 'geo_hash', args: ['i64'], returns: 'i64', volatility: :immutable,
                                                     component_id: 'com.example/geo_hash', semantic_version: version) { |value| value }
      end
      [JedNative::Environment.new, geo.call(2)].each do |environment|
        with_copy(File.join(GOLDENS, 'hostfunc_index_table.jed'), dir, environment: environment) do |database|
          report = database.integrity_check
          assert(report.findings.empty? && skips.call(report) == [%w[t_geo_idx missing_host_function]], "hostfunc: #{skips.call(report)}")
        end
      end
      layouts = JedNative::HostExt.load('layouts', golden_environment)
      %w[host_class_lanes_table.jed host_layouts_table.jed host_gin_table.jed].each do |name|
        with_copy(File.join(GOLDENS, name), dir, environment: layouts) do |database|
          full = database.integrity_check(constraints: true)
          assert(full.ok? && full.skipped.empty?, "#{name} with layouts: #{contract(full)}")
        end
      end
      with_copy(File.join(GOLDENS, 'collation_skew_corrupt.jed'), dir, environment: golden_environment) do |database|
        assert(database.integrity_check(level: :quick).ok?)
        full = database.integrity_check
        assert(full.findings.empty? && skips.call(full) == [%w[t_name_idx missing_loaded_data]], "skew: #{contract(full)}")
      end
    end
  end

  def self.host_surface
    Dir.mktmpdir('jed-ruby-integrity-host') do |dir|
      path = File.join(dir, 'host.jed')
      database = JedNative.create(path, page_size: 512)
      database.execute('CREATE TABLE t (id i32 PRIMARY KEY, v text, n i32)')
      database.execute('CREATE INDEX t_v ON t (v)')
      database.execute('CREATE INDEX t_n2 ON t ((n * 2)) WHERE n > 3')
      database.execute_script((1..60).map { |i| "INSERT INTO t VALUES (#{i}, 'value #{i}', #{i % 7});" }.join)
      error('42704') { database.integrity_check('nope') }
      %i[quick full].each { |level| assert(database.integrity_check(level: level).ok?, "fresh file #{level}") }
      assert(database.integrity_check(constraints: true).ok?)

      # A check beside an open writer sees the committed generation and does not wait.
      writer = database.write_session
      writer.execute("INSERT INTO t VALUES (100, 'pending', 1)")
      report = database.integrity_check
      assert(report.ok? && report.rows == 60, "beside a writer: #{contract(report)}")
      writer.commit
      writer.close
      assert(database.integrity_check.rows == 61)

      # In-memory attachment and in-memory main.
      database.attach('mem')
      database.execute('CREATE TABLE mem.m (id i32 PRIMARY KEY, a i32[])')
      database.execute('CREATE INDEX m_a ON mem.m (a)')
      database.execute_script((1..30).map { |i| "INSERT INTO mem.m VALUES (#{i}, ARRAY[#{i}, #{i + 1}]);" }.join)
      report = database.integrity_check('mem')
      assert(report.ok? && report.rows == 30 && report.findings.all? { |f| f.database == 'mem' }, "memory attachment: #{contract(report)}")
      database.close

      JedNative.memory do |memory|
        assert(memory.integrity_check.ok?, 'empty memory database')
        memory.execute('CREATE TABLE r (id i64 PRIMARY KEY, s text UNIQUE)')
        memory.execute_script((1..50).map { |i| "INSERT INTO r VALUES (#{i}, '#{'x' * 40}#{i}');" }.join)
        report = memory.integrity_check(constraints: true)
        assert(report.ok? && report.rows == 50, "memory main: #{contract(report)}")
      end

      # max_findings truncation, and live damage after open: a flipped leaf byte, then a damaged meta.
      database = JedNative.open(path)
      storage = database.engine.instance_variable_get(:@storage)
      meta = storage.meta
      leaf = (2...meta[:page_count]).find do |page|
        bytes = File.binread(path, 512, page * 512)
        bytes.getbyte(0) == JedNative::FileFormat::PAGE_LEAF && !(meta[:protected] || []).include?(page)
      end
      File.open(path, 'r+b') do |file|
        byte = file.pread(1, leaf * 512 + 40).getbyte(0)
        file.pwrite([byte ^ 0xFF].pack('C'), leaf * 512 + 40)
      end
      storage.instance_variable_get(:@image).invalidate([leaf])
      report = database.integrity_check
      assert(report.findings.map(&:kind).include?('page_corrupt') && report.findings.any? { |f| f.page == leaf }, "live leaf damage: #{contract(report)}")
      one = database.integrity_check(max_findings: 1)
      assert(one.truncated == (report.findings.length > 1) && one.findings.length == 1)
      File.open(path, 'r+b') do |file|
        slot = meta[:slot]
        byte = file.pread(1, slot * 512 + 20).getbyte(0)
        file.pwrite([byte ^ 1].pack('C'), slot * 512 + 20)
      end
      storage.instance_variable_get(:@image).invalidate([meta[:slot]])
      report = database.integrity_check
      assert(report.findings.first&.kind == 'meta_invalid' && report.findings.first.page == meta[:slot], "live meta damage: #{contract(report)}")
      database.close
    end
  end

  # The passes after the walk read the trees again and probe them in groups, so every kind of index
  # has several levels here and more entries than one group.
  def self.several_groups
    database = JedNative.memory(page_size: 512)
    ['create table p (id i32 primary key, u text unique, r i32range, tags text[], exclude using gist (r with &&))',
     'create index p_t on p using gin (tags)', 'create index p_e on p ((id % 7), u desc) where id > 10',
     'create table c (pid i32 references p(id), pu text references p(u), x i32, exclude (x with =))',
     "insert into p select g, 'user ' || g, i32range(g * 10, g * 10 + 9), array['a' || g % 13, 'b' || g % 5, 'c' || g] from generate_series(1, 1500) g",
     "insert into c select g, 'user ' || g, 1000 - g from generate_series(1, 300) g"].each { |sql| database.execute(sql) }
    report = database.integrity_check(constraints: true)
    assert(report.ok? && report.skipped.empty? && report.rows == 1800, "several groups: #{contract(report)}")
    database.close
  end

  def self.run
    registry
    puts 'ruby-native integrity: registry passed'
    runs = fixtures
    puts "ruby-native integrity: #{runs} fixture runs passed"
    clean = clean_goldens
    rejected, damaged = malformed_goldens
    # collation_skew_corrupt is exercised separately in definition_skips.
    assert(clean + rejected + damaged + 1 == Dir[File.join(GOLDENS, '*.jed')].length, 'missing golden coverage')
    puts "ruby-native integrity: #{clean} clean goldens, #{rejected} rejected at open, #{damaged} detected by integrity"
    definition_skips
    puts 'ruby-native integrity: definition skips passed'
    host_surface
    several_groups
    puts 'ruby-native integrity: host surface passed'
  end
end

RubyIntegrityTest.run
