# frozen_string_literal: true

require_relative '../lib/jed_native'

# Reusing host statement objects and mutating their owning database cannot be
# expressed by a sqllogictest transcript (each transcript record prepares anew).
module NativeApiTests
  module_function

  def assert(condition, message)
    raise message unless condition
  end

  def error(code)
    begin
      yield
    rescue JedNative::Error => exception
      assert(exception.sqlstate == code, "expected #{code}, got #{exception.sqlstate}")
      return
    end
    raise "expected #{code}, got success"
  end

  # A value that a statement returns can be given back, whatever the engine attached to it.
  # Which index an ON CONFLICT goes by, and whether a materialized view is filled, comes before a value of the wrong type.
  def statement_errors_come_before_values(db)
    db.execute('CREATE TABLE unkeyed (id i32, v i32)')
    ['INSERT INTO unkeyed (id, v) VALUES ($1, 1) ON CONFLICT (id) DO NOTHING',
     'WITH q AS (INSERT INTO unkeyed (id, v) VALUES ($1, 1) ON CONFLICT (id) DO NOTHING RETURNING id) SELECT id FROM q'].each do |sql|
      error('42P10') { db.query(sql, 'x').to_a }
    end
    db.execute('CREATE MATERIALIZED VIEW unfilled AS SELECT id FROM unkeyed WITH NO DATA')
    error('55000') { db.query('SELECT id FROM unfilled WHERE id = $1', 'x').to_a }
    error('42804') { db.query('INSERT INTO unkeyed (id, v) VALUES ($1, 1)', 'x').to_a }
    # A target is found before what is stored there, and the targets before the rows.
    error('42703') { db.query('INSERT INTO unkeyed (id) VALUES (1) ON CONFLICT (nope) DO UPDATE SET v = true', 1).to_a }
    error('42701') { db.query('INSERT INTO unkeyed (id, id) SELECT 1 + true', 1).to_a }
  end

  # A string beside a composite is not read as one, though PostgreSQL's error is 0A000.
  def null_composites_have_no_operator(db)
    db.execute('CREATE TYPE pair AS (x i32, y text)')
    ["NULL::pair = '(1,b)'", "'(1,b)' = NULL::pair", "NULL::pair < '7'", "nullif(NULL::pair, '7')"].each do |expression|
      error('42883') { db.query("SELECT #{expression}").to_a }
    end
  end

  # What an aggregate or a window function of a bare NULL is held against gives it a type, as it does a
  # bare NULL, though PostgreSQL has it as text. The cost is that of the other cores.
  def untyped_results_take_a_type(db)
    db.execute('CREATE TABLE untyped (id i32 PRIMARY KEY, d date)')
    db.execute("INSERT INTO untyped VALUES (1, '2020-01-01'), (2, NULL)")
    { 'max(NULL) = 1' => [nil, 7], 'max(NULL) = d' => [nil, 33], "CASE max(NULL) WHEN 1 THEN 'one' ELSE 'none' END" => ['none', 8],
      'nullif(max(NULL), 1)' => [nil, 7], 'coalesce(max(NULL), 7)' => [7, 7], '(lag(NULL) OVER ())::text' => [nil, 7] }.each do |expression, (value, cost)|
      before = db.lifetime_cost
      rows = db.query("SELECT #{expression} FROM untyped#{' GROUP BY d' if expression.end_with?('= d')}").to_a
      found = [rows[0][0], db.lifetime_cost - before]
      raise "#{expression}: #{found}" unless found == [value, cost]
    end
  end

  # The elements are text to a function where nothing else types them, as in PostgreSQL. Rust refuses them.
  def elements_without_a_type_are_texts(db)
    { 'cardinality(ARRAY[$1])' => 1, 'cardinality(ARRAY[$1, NULL])' => 2, "array_to_string(ARRAY[$1, NULL, 'b'], ',', '-')" => 'a,-,b' }.each do |expression, value|
      found = db.query("SELECT #{expression}", 'a').to_a[0][0]
      raise "#{expression}: #{found}" unless found == value
    end
  end

  # PostgreSQL's rows, which the other cores do not return yet.
  def text_columns_hold_json(db)
    { 'text' => ['"x"', '[1, 2]', 'null', '{}'], 'varchar(3)' => ['"x"', nil, nil, '{}'] }.each do |type, values|
      columns = %w[s a z q].map { |name| "#{name} #{type} FORMAT JSON PATH '$.#{name}' EMPTY OBJECT ON EMPTY" }.join(', ')
      found = db.query("SELECT * FROM JSON_TABLE(jsonb '{\"s\": \"x\", \"a\": [1, 2], \"z\": null}', '$' COLUMNS (#{columns})) x").to_a[0]
      raise "FORMAT JSON in #{type}: #{found}" unless found == values
    end
  end

  # A bare name under COLLATE is an output column first, by its derived name too. PostgreSQL reads the key as an
  # expression and so as an input column, and a set operation there takes no COLLATE at all.
  def collated_keys_name_outputs(db)
    db.execute('CREATE TABLE collated_keys (id i32 PRIMARY KEY, c text)')
    db.execute("INSERT INTO collated_keys VALUES (1, 'b2'), (2, 'b1'), (3, 'a')")
    read = ->(sql) { db.query(sql).to_a.map(&:last) }
    assert(read.('SELECT c::varchar(1), id FROM collated_keys ORDER BY c COLLATE "C", id') == [3, 1, 2], 'a derived output name')
    assert(read.('SELECT c::varchar(1) AS z, id FROM collated_keys ORDER BY z COLLATE "C", id') == [3, 1, 2], 'a written output name')
    assert(read.('SELECT c::varchar(1), id FROM collated_keys ORDER BY collated_keys.c COLLATE "C", id') == [3, 2, 1], 'a qualified input name')
    error('42702') { db.query('SELECT c::varchar(1) AS c, c, id FROM collated_keys ORDER BY c COLLATE "C"').rows }
    assert(db.query('SELECT c FROM collated_keys UNION ALL SELECT \'aa\' ORDER BY c COLLATE "C" LIMIT 2').rows == [['a'], ['aa']], 'an output of a set operation')
  end

  def returned_values_are_parameters(db)
    db.execute('CREATE TABLE texts (id i32 PRIMARY KEY, t text, c char(4), a text[], b char(4)[])')
    db.execute("INSERT INTO texts VALUES (1, 'x' COLLATE \"C\", 'x', '{x}', '{x}')")
    %w[t c a b].each do |column|
      ["#{column} FROM texts WHERE id = 1", "#{column} FROM texts", "#{column} COLLATE \"C\" FROM texts", "(SELECT max(#{column}) FROM texts)"].each do |query|
        %i[query execute].each do |read|
          value = db.public_send(read, "SELECT #{query}").to_a[0][0]
          found = db.query("SELECT id FROM texts WHERE #{column} = $1", value).to_a
          assert(found == [[1]], "#{query} by #{read} returned #{value.class}")
        end
      end
    end
  end

  def run
    JedNative.memory do |db|
      db = db.session
      db.execute('CREATE TABLE items (id i16 PRIMARY KEY, v i32)')
      db.execute('INSERT INTO items VALUES (1,10)')
      statement = db.prepare('SELECT v FROM items WHERE id = $1')
      assert(db.query_prepared(statement, 1).rows == [[10]], 'initial lookup')
      # The first place of $1 has the type of id, and its second makes the value an i64.
      error('22003') { db.execute('CREATE TABLE copied AS SELECT nullif($1, id) AS v, $1::i64 AS w FROM items', 70_000) }
      error('42P01') { db.execute('SELECT v FROM copied') }
      assert(db.query_prepared(statement, 2).rows.empty?, 'bound miss')
      assert(db.query_prepared(statement, nil).rows.empty?, 'bound NULL')
      error('22003') { db.query_prepared(statement, 32768) }
      db.execute('BEGIN')
      db.execute('UPDATE items SET v = 20 WHERE id = 1')
      assert(db.query_prepared(statement, 1).rows == [[20]], 'pending write visibility')
      db.execute('ROLLBACK')
      assert(db.query_prepared(statement, 1).rows == [[10]], 'rollback invalidation')
      db.execute('DROP TABLE items')
      db.execute('CREATE TABLE items (id i16 PRIMARY KEY, v text)')
      db.execute("INSERT INTO items VALUES (1,'replacement')")
      result = db.query_prepared(statement, 1)
      assert(result.rows == [['replacement']] && result.column_types == ['text'], 'catalog replacement invalidation')
      error('23505') { db.execute_script("INSERT INTO items VALUES (2,'two'); INSERT INTO items VALUES (1,'duplicate')") }
      assert(db.query_prepared(statement, 2).rows.empty?, 'script failure is atomic')
      label = +'owned'
      db.execute('INSERT INTO items VALUES ($1, $2)', 3, label)
      label.replace('mutated binding')
      result = db.query_prepared(statement, 3)
      assert(result.rows == [['owned']], 'input string belongs to caller')
      result.rows[0][0].replace('mutated result')
      result.columns[0].replace('mutated name')
      assert(db.query_prepared(statement, 3).rows == [['owned']], 'result strings do not alias stored cells')
      JedNative.memory do |other|
        other = other.session
        other.execute('CREATE TABLE items (id i16 PRIMARY KEY, v text)')
        other.execute("INSERT INTO items VALUES (1,'other')")
        assert(other.query_prepared(statement, 1).rows == [['other']], 'statement binds to execution handle')
      end
      db.execute('CREATE TABLE empty_bindings (id i16, label text)')
      empty_cast = db.prepare('SELECT 1 FROM empty_bindings WHERE $1::i16 = 1')
      assert(db.query_prepared(empty_cast, 1).rows.empty?, 'valid empty-table binding')
      error('22003') { db.query_prepared(empty_cast, 32768) }
      assert(db.query_prepared(empty_cast, nil).rows.empty?, 'NULL reuse after invalid binding')
      error('42804') { db.query_prepared(empty_cast, '1') }
      error('42601') { db.query_prepared(empty_cast) }
      error('42601') { db.query_prepared(empty_cast, 1, 2) }
      conflict = db.prepare('SELECT 1 FROM empty_bindings WHERE id = $1 OR label = $1')
      error('42804') { db.query_prepared(conflict, nil) }
      declared_null = db.prepare('SELECT $1::i32')
      result = db.query_prepared(declared_null, nil)
      assert(result.rows == [[nil]] && result.column_types == ['i32'], 'NULL retains declared parameter type')
      assert(db.query_prepared(declared_null, 42).rows == [[42]], 'reuse NULL plan with integer value')
      error('42P18') { db.query('SELECT $1 FROM empty_bindings', 1) }
      error('42P18') { db.query('SELECT $2::i32', 1, 2) }
      error('42P18') { db.query('SELECT $1 > $2 COLLATE "C"', 'x', 'y') }
      filtered = db.prepare('SELECT mode() WITHIN GROUP (ORDER BY id) FILTER (WHERE $1) FROM empty_bindings')
      assert(db.query_prepared(filtered, true).rows == [[nil]], 'a parameter in the FILTER of an ordered-set aggregate')
      no_nulls = db.prepare('UPDATE empty_bindings SET id = $1')
      error('22003') { db.query_prepared(no_nulls, 32768) }
      statement_errors_come_before_values(db)
      null_composites_have_no_operator(db)
      returned_values_are_parameters(db)
      collated_keys_name_outputs(db)
      untyped_results_take_a_type(db)
      elements_without_a_type_are_texts(db)
      text_columns_hold_json(db)
    end
    puts 'ruby-native API: prepared reuse, binding, schema replacement, transaction and script rollback passed'
  end
end

NativeApiTests.run
