# frozen_string_literal: true

require_relative '../lib/jed_native'

# The structured fields of an error (error-fields.md), which the corpus cannot see.
module RubyErrorFieldsTest
  FIXTURES = File.expand_path('../../../spec/errors', __dir__)
  Case = Struct.new(:name, :setup, :attach, :default_privileges, :privileges, :run, :script, :unicode, :code, :message, :fields)

  # The code, the SQL that raises it after the setup, and the fields it sets.
  NAMED = [
    ['23505', 'INSERT INTO t (id, n) VALUES (1, 1)', { constraint_name: 't_pkey', table_name: 't' }],
    ['23505', "INSERT INTO t (id, email) VALUES (3, 'a@x')", { constraint_name: 't_email_key', table_name: 't' }],
    ['23514', 'INSERT INTO t (id, n) VALUES (3, -1)', { constraint_name: 'n_pos', table_name: 't' }],
    ['23503', 'INSERT INTO c VALUES (2, 99)', { constraint_name: 'c_pid_fk', table_name: 'c' }],
    ['23503', 'DELETE FROM t WHERE id = 1', { constraint_name: 'c_pid_fk', table_name: 't' }],
    ['23P01', "INSERT INTO e VALUES (2, '[3,8)')", { constraint_name: 'e_r_excl', table_name: 'e' }],
    ['23502', 'INSERT INTO t (id, n) VALUES (NULL, 1)', { column_name: 'id', table_name: 't' }],
    ['22003', 'INSERT INTO t (id, n) VALUES (3, 99999)', { data_type_name: 'i16', table_name: 't' }],
    ['22001', "INSERT INTO t (id, s) VALUES (3, 'abcd')", { data_type_name: 'varchar(3)', column_name: 's', table_name: 't' }],
    ['42703', 'SELECT nonesuch FROM t', {}]
  ].freeze

  NAMED_SETUP = [
    'CREATE TABLE t (id i32 PRIMARY KEY, n i16 CONSTRAINT n_pos CHECK (n > 0), email text UNIQUE, s varchar(3))',
    'CREATE TABLE c (id i32 PRIMARY KEY, pid i32 CONSTRAINT c_pid_fk REFERENCES t)',
    'CREATE TABLE e (id i32 PRIMARY KEY, r i32range, CONSTRAINT e_r_excl EXCLUDE USING gist (r WITH &&))',
    "INSERT INTO t VALUES (1, 1, 'a@x', 'a')", 'INSERT INTO c VALUES (1, 1)', "INSERT INTO e VALUES (1, '[1,5)')"
  ].freeze

  # A type that has no such operator is refused before a row is read, so over an empty table too
  # (host-types.md §2.3).
  UNORDERED = %w[json json[]].flat_map do |type|
    { 'SELECT DISTINCT a FROM none' => 'equality', 'SELECT count(DISTINCT a) FROM none' => 'equality',
      'SELECT a FROM none UNION SELECT a FROM none' => 'equality', 'SELECT count(*) OVER (PARTITION BY a) FROM none' => 'equality',
      'SELECT a FROM none ORDER BY a' => 'ordering', 'SELECT array_agg(id ORDER BY a) FROM none' => 'ordering' }.map do |sql, operator|
      article = operator == 'equality' ? 'an equality' : 'an ordering'
      Case.new(sql, ["CREATE TABLE none (id i32 PRIMARY KEY, a #{type})"], [], nil, [], sql, nil, nil, '42883',
               "could not identify #{article} operator for type #{type}", {})
    end
  end.freeze

  # Only the WITH of a whole statement precedes a write (grammar.md §48). PostgreSQL also takes one that
  # opens the body of a common table.
  NESTED_WRITES = ['INSERT INTO none VALUES (1) RETURNING id', 'DELETE FROM none RETURNING id'].map do |write|
    sql = "WITH v AS (WITH k AS (SELECT 5) #{write}) SELECT * FROM v"
    Case.new(sql, ['CREATE TABLE none (id i32 PRIMARY KEY)'], [], nil, [], sql, nil, nil, '42601', nil, { position: sql.index(write) + 1 })
  end.freeze

  # Every 22003 of these; the type is nil where the error keeps it unset (§5).
  RANGE_TYPES = {
    "SELECT '3e38'::f32 + '3e38'::f32" => 'f32', "SELECT '1e308'::f64 + '1e308'::f64" => 'f64',
    "SELECT '3e38'::f32 * 2::f32" => 'f32', "SELECT '1e308'::f64 * 2::f64" => 'f64',
    'SELECT exp(710::f32)' => 'f64', 'SELECT exp(710::f64)' => 'f64',
    'SELECT power(10::f32, 400::f32)' => 'f64', 'SELECT power(10::f64, 400::f64)' => 'f64',
    "SELECT degrees('1e308'::f64)" => 'f64',
    "SELECT sum(x) FROM (VALUES ('3e38'::f32), ('3e38'::f32)) AS v(x)" => 'f32',
    "SELECT sum(x) FROM (VALUES ('1e308'::f64), ('1e308'::f64)) AS v(x)" => 'f64',
    "SELECT avg(x) FROM (VALUES ('3e38'::f32), ('3e38'::f32)) AS v(x)" => 'f32',
    "SELECT avg(x) FROM (VALUES ('1e308'::f64), ('1e308'::f64)) AS v(x)" => 'f64',
    "SELECT var_pop(x) FROM (VALUES ('1e200'::f64), ('-1e200'::f64)) AS v(x)" => 'f64',
    "SELECT covar_pop(x,y) FROM (VALUES ('1e200'::f64,'1e200'::f64), ('-1e200'::f64,'-1e200'::f64)) AS v(x,y)" => 'f64',
    "SELECT '1e100'::f64::f32" => 'f32', "SELECT '1e100'::decimal::f32" => 'f32', "SELECT '1e400'::decimal::f64" => 'f64',
    "SELECT 'Infinity'::f64::decimal" => 'decimal', "SELECT '1e100'::f32" => 'f32', "SELECT '1e400'::f64" => 'f64',
    "SELECT '1e-30'::f32 * '1e-30'::f32" => nil, "SELECT '1e-200'::f64 * '1e-200'::f64" => nil,
    "SELECT '1e-100'::f64::f32" => nil, "SELECT '1e-400'::decimal::f64" => nil,
    "SELECT '1e-100'::f32" => 'f32', "SELECT '1e-400'::f64" => 'f64',
    'SELECT asin(2::f64)' => nil, 'SELECT factorial(-1)' => nil,
    "SELECT format('%2147483648s', 'x')" => nil, "SELECT format('%*s', 2147483648::i64, 'x')" => 'i32'
  }.freeze

  module_function

  def cases(file)
    File.read(File.join(FIXTURES, file), encoding: 'UTF-8').lines(chomp: true).each_with_object([]) do |line, found|
      next if line.strip.empty? || line.start_with?('#')
      name, value = line.split(': ', 2)
      next found << Case.new(value, [], [], nil, [], nil, nil, nil, nil, nil, {}) if name == 'case'
      entry = found.last
      case name
      when 'setup' then entry.setup << value
      when 'attach' then entry.attach << value
      when 'default_privileges' then entry.default_privileges = value == '-' ? [] : value.split(',').map { |item| item.downcase.to_sym }
      when 'grant', 'revoke' then entry.privileges << [name, *value.split(' ', 2)]
      when 'run' then entry.run = value
      when 'script' then entry.script = value
      when 'load-unicode' then entry.unicode = true
      when 'code' then entry.code = value
      when 'message' then entry.message = value
      when 'position' then entry.fields[:position] = Integer(value)
      when 'detail+' then entry.fields[:detail] += "\n#{value}"
      when 'database' then entry.fields[:database_name] = value
      when 'detail', 'hint' then entry.fields[name.to_sym] = value
      when 'no-detail', 'no-position' then nil
      else raise "unknown directive #{line.inspect}"
      end
    end
  end

  def failure(entry, fields)
    options = entry.unicode ? { environment: unicode_environment } : {}
    JedNative.memory(**options) do |database|
      entry.attach.each { |name| database.attach(name) }
      session = database.session
      entry.setup.each { |sql| session.execute(sql) }
      database.default_privileges = entry.default_privileges if entry.default_privileges
      entry.privileges.each { |change, privilege, object| database.public_send(change, privilege.downcase.to_sym, object) }
      session = database.session if entry.default_privileges || !entry.privileges.empty?
      begin
        entry.script ? session.execute_script(entry.script) : session.execute(entry.run)
      rescue JedNative::Error => error
        got = fields.to_h { |field| [field, error.public_send(field)] }.compact
        wrong = error.sqlstate != entry.code || got != entry.fields
        wrong ||= entry.message && error.message != "#{entry.code}: #{entry.message}"
        return wrong ? "#{entry.name}: #{error.message} #{got.inspect}, expected #{entry.code} #{entry.message} #{entry.fields.inspect}" : nil
      end
      "#{entry.name}: expected #{entry.code}, but it ran"
    end
  end

  def unicode_environment
    @unicode_environment ||= JedNative::Environment.new.load_unicode_data(File.binread(File.expand_path('../../../spec/collation/fixtures/unicode.jucd', __dir__)))
  end

  def named
    names = %i[constraint_name table_name column_name data_type_name]
    NAMED.map { |code, sql, fields| Case.new(sql, NAMED_SETUP, [], nil, [], sql, nil, nil, code, nil, fields) }.map { |entry| failure(entry, names) } +
      RANGE_TYPES.map do |sql, type|
        failure(Case.new(sql, [], [], nil, [], sql, nil, nil, '22003', nil, { data_type_name: type }.compact), names)
      end
  end

  def run
    failures = named
    failures += UNORDERED.map { |entry| failure(entry, []) }
    failures += NESTED_WRITES.map { |entry| failure(entry, [:position]) }
    failures += cases('detail_cases.txt').map { |entry| failure(entry, [:detail]) }
    failures += cases('position_cases.txt').map { |entry| failure(entry, %i[position hint detail database_name]) }
    failures.compact!
    raise "#{failures.length} error field cases failed:\n#{failures.join("\n")}" unless failures.empty?
    puts 'ruby-native error fields: names, details, hints and positions'
  end
end

RubyErrorFieldsTest.run
