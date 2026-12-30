# frozen_string_literal: true

# Seeded random write histories for go_byte_parity.rb: tables under every index method, with values
# short enough to stay inline and long enough to compress or spill, edited by INSERT, UPDATE, DELETE,
# MERGE, ON CONFLICT and DDL. A seed always gives the same statements. Some of them fail; both cores
# must then fail alike.
class WriteHistory
  LONG_TEXT = "(SELECT string_agg(md5((%<key>s * 1000 + x)::text), '') FROM generate_series(1, %<count>d) x)"

  Table = Struct.new(:name, :text_key, :primary_key, :step, :last, :added)

  def self.statements(seed, length = 60) = new(seed).statements(length)

  def initialize(seed)
    @random = Random.new(seed)
    @tables, @sql, @created = [], [], 0
  end

  def statements(length)
    2.times { create_table }
    length.times { edit(@tables.sample(random: @random)) }
    @sql
  end

  private

  def one_in(count) = @random.rand(count).zero?
  def up_to(count) = 1 + @random.rand(count)
  def pick(*choices) = choices.sample(random: @random)
  def add(sql) = @sql << sql

  def create_table
    name = "t#{@created += 1}"
    primary = !one_in(4)
    type = primary ? pick('i64', 'i32', 'text') : 'i64'
    add "CREATE TABLE #{name} (id #{type}#{' PRIMARY KEY' if primary}, a i64, b text, tags i64[], span i32range, d jsonb)"
    ['(a)', '(b, a DESC)', '(a) WHERE a % 3 = 0', '((a % 50), id)', '(upper(b) DESC NULLS LAST)', 'USING gin (tags)', 'USING gin (tags, d)',
     'USING gist (span)', 'USING gist (a, span)'].each { |keys| add "CREATE INDEX ON #{name} #{keys}" if one_in(3) }
    add "ALTER TABLE #{name} ADD UNIQUE (id, a)" if one_in(4)
    add "ALTER TABLE #{name} ADD COLUMN twice i64 GENERATED ALWAYS AS (a * 2) STORED" if one_in(4)
    @tables << Table.new(name, type == 'text', primary, pick(1, 7919), 0, 0)
  end

  def text(key)
    case @random.rand(6)
    when 0 then format(LONG_TEXT, key: key, count: up_to(30))
    when 1 then "repeat('ab', #{@random.rand(200)})"
    else "'v' || #{key}::text"
    end
  end

  # Some of a table's rows: one, a run of them, or some spread over the table.
  def rows(table)
    case @random.rand(5)
    when 0 then "a = #{@random.rand(table.last + 2)}"
    when 1 then "a BETWEEN #{first = @random.rand(table.last + 1)} AND #{first + @random.rand(60)}"
    else "a % #{pick(2, 3, 5, 11, 37, 101, 401)} = #{@random.rand(2)}"
    end
  end

  def insert(table, first, count)
    key = "g * #{table.step} % 100003"
    key = "'k' || (#{key})::text" if table.text_key
    "INSERT INTO #{table.name} (id, a, b, tags, span, d) SELECT #{key}, g, #{text('g')}, ARRAY[g % 7, g % #{2 + up_to(90)}, #{@random.rand(5)}], " \
      "i32range((g % 500)::i32, (g % 500 + #{up_to(40)})::i32), jsonb_build_object('k', g % 9, 's', 'x' || (g % 23)::text) " \
      "FROM generate_series(#{first}, #{first + count - 1}) g"
  end

  def edit(table)
    name = table.name
    case @random.rand(36)
    when 0..5
      count = pick(1, 1, 3, 20, 150, 600)
      add insert(table, table.last + 1, count)
      table.last += count
    when 6..8 then add "UPDATE #{name} SET a = a + #{@random.rand(3)} WHERE #{rows(table)}"
    when 9..10 then add "UPDATE #{name} SET b = #{text('a')} WHERE #{rows(table)}"
    when 11 then add "UPDATE #{name} SET tags = tags || #{@random.rand(80)}::i64 WHERE #{rows(table)}"
    when 12 then add "UPDATE #{name} SET span = i32range(#{low = @random.rand(400)}, #{low + up_to(50)}), d = '{\"k\": #{@random.rand(9)}}' WHERE #{rows(table)}"
    when 13 then add "UPDATE #{name} SET id = #{table.text_key ? "id || 'z'" : 'id + 200000'} WHERE #{rows(table)}"
    when 14 then add "UPDATE #{name} SET tags = NULL, span = NULL WHERE #{rows(table)}"
    when 15..18 then add "DELETE FROM #{name} WHERE #{rows(table)}"
    when 19 then add "#{insert(table, [table.last - 20, 1].max, 40)} ON CONFLICT (id) DO UPDATE SET a = excluded.a + 1#{", tags = '{1}'" if one_in(2)}"
    when 20
      add "MERGE INTO #{name} USING (SELECT DISTINCT a AS k FROM #{pick(*@tables).name} WHERE a < #{@random.rand(300)}) s ON #{name}.a = s.k " \
          "WHEN MATCHED AND s.k % 3 = 0 THEN DELETE WHEN MATCHED THEN UPDATE SET b = 'm' || s.k::text"
    when 21 then add "ALTER TABLE #{name} ADD COLUMN c#{table.added += 1} text DEFAULT 'q'"
    when 22 then add "ALTER TABLE #{name} DROP COLUMN IF EXISTS c#{up_to(table.added + 1)}"
    when 23 then add pick("ALTER TABLE #{name} ALTER COLUMN b SET DEFAULT 'z'", "ALTER TABLE #{name} ADD CHECK (a > -1000000)", "ALTER TABLE #{name} ALTER COLUMN b TYPE text USING b || 'q'")
    when 24 then add "REINDEX TABLE #{name}"
    when 25..26 then add "ANALYZE #{name}"
    when 27 then add "TRUNCATE #{name}" if one_in(3)
    when 28 then add "CREATE INDEX ON #{name} (#{pick('a', 'b', 'id')})"
    when 29 then add "DROP INDEX IF EXISTS #{name}_a_idx"
    when 30 then create_table if @tables.length < 5
    when 31 then add "DROP TABLE #{@tables.delete(table).name}" if @tables.length > 2
    when 32 then add "ALTER TABLE #{name} DROP CONSTRAINT IF EXISTS #{name}_pkey"
    when 33 then add "CREATE TABLE copy#{@created += 1} AS SELECT id, a, b, tags FROM #{name} WHERE a < #{@random.rand(200)}"
    else add "UPDATE #{name} SET b = 'p' WHERE a = #{@random.rand(table.last + 2)}"
    end
  end
end
