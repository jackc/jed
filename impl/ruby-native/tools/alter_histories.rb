# frozen_string_literal: true

# Seeded random ALTER TABLE histories for go_byte_parity.rb: statements of several actions that add,
# drop, rename and retype the columns, keys and constraints of two small tables. Few names are in use,
# so that they meet. A seed always gives the same statements. Many of them fail; both cores must then
# fail alike.
class AlterHistory
  NAMES = %w[a b c d e f].freeze
  TYPES = ['i32', 'i64', 'text', 'i32', 'i64', 'text', 'i16', 'varchar(6)', 'char(3)', 'numeric(8,2)', 'date', 'i32range', 'i32[]', 'boolean'].freeze

  def self.statements(seed, length = 60) = new(seed).statements(length)

  def initialize(seed)
    @random = Random.new(seed)
    @tables, @sql = {}, [] # the types of each table's columns, as the statements so far may have left them
  end

  def statements(length)
    %w[t u].each { |table| create_table(table) }
    length.times { edit(@tables.keys.sample(random: @random)) }
    @sql
  end

  private

  def one_in(count) = @random.rand(count).zero?
  def pick(*choices) = choices.sample(random: @random)
  def add(sql) = @sql << sql

  def value(type)
    return 'NULL' if one_in(12)
    case type
    when /range/ then "'[#{low = @random.rand(50)},#{low + 1 + @random.rand(4)})'"
    when /\[\]/ then "'{#{@random.rand(4)},#{@random.rand(9)}}'"
    when /text|char/ then "'#{pick('a', 'b', 'ab', 'zz', 'x1')}'"
    when 'date' then "'2020-01-#{10 + @random.rand(19)}'"
    when 'boolean' then pick('true', 'false')
    else @random.rand(40).to_s
    end
  end

  def column(table) = one_in(15) || @tables[table].empty? ? pick(*NAMES) : pick(*@tables[table].keys)
  def columns(table) = Array.new(pick(1, 1, 2, 2, 3)) { column(table) }.uniq.join(', ')

  # A name that a constraint, an index or a sequence of the table may have.
  def name(table)
    first, second = pick(*NAMES), pick(*NAMES)
    pick('n1', 'n2', 'n3', table, "#{table}_pkey", "#{table}_#{first}_#{second}_key", *%w[key key key1 idx check fkey seq excl].map { |suffix| "#{table}_#{first}_#{suffix}" })
  end

  def named(table) = ("CONSTRAINT #{name(table)} " if one_in(3))

  def constraint(table)
    target = @tables.key?('u') ? pick('t', 'u') : table
    named(table).to_s + pick(
      *["UNIQUE (#{columns(table)})"] * 4, "PRIMARY KEY (#{columns(table)})",
      "CHECK (#{column(table)} IS NOT NULL OR #{column(table)} IS NULL)",
      "FOREIGN KEY (#{column(table)}) REFERENCES #{target}#{" (#{column(target)})" unless one_in(5)}#{pick('', '', ' ON DELETE CASCADE', ' ON UPDATE SET NULL')}",
      "EXCLUDE USING gist (#{column(table)} WITH #{pick('=', '&&')})#{" WHERE (#{column(table)} IS NOT NULL)" if one_in(3)}"
    )
  end

  def definition(table, name, type)
    return "#{name} serial#{' UNIQUE' if one_in(3)}" if one_in(20)
    return "#{name} i32 GENERATED #{pick('ALWAYS', 'BY DEFAULT')} AS IDENTITY#{" (SEQUENCE NAME #{name(table)})" if one_in(3)}" if one_in(20)
    return "#{name} text GENERATED ALWAYS AS ((#{column(table)})::text || 'x') #{pick('STORED', 'VIRTUAL')}" if one_in(15)
    [name, type, ("DEFAULT #{value(type)}" if one_in(4)), ('NOT NULL' if one_in(12)), ("#{named(table)}UNIQUE" if one_in(3)),
     ("CHECK (#{name} IS NULL OR #{name} IS NOT NULL)" if one_in(10)), ('PRIMARY KEY' if one_in(30)),
     ("REFERENCES #{target = pick('t', 'u')} (#{column(target)})" if @tables.length == 2 && one_in(15))].compact.join(' ')
  end

  def action(table)
    types = @tables[table]
    case @random.rand(13)
    when 0..3
      name, type = pick(*(one_in(7) ? NAMES : NAMES - types.keys + [pick(*NAMES)])), pick(*TYPES)
      defined = definition(table, name, type)
      types[name] ||= type if defined.start_with?("#{name} #{type}") # INSERT leaves out a column that makes its own values
      "ADD COLUMN #{'IF NOT EXISTS ' if one_in(10)}#{defined}"
    when 4..6
      name = column(table)
      types.delete(name)
      "DROP COLUMN #{'IF EXISTS ' if one_in(10)}#{name}#{pick('', ' CASCADE', ' RESTRICT')}"
    when 7..8 then "ADD #{constraint(table)}"
    when 9 then "DROP CONSTRAINT #{'IF EXISTS ' unless one_in(3)}#{name(table)}#{pick('', ' CASCADE')}"
    when 10 then one_in(3) ? "DROP PRIMARY KEY#{pick('', ' CASCADE')}" : "ALTER #{name = column(table)} SET DEFAULT #{value(types[name] || 'text')}"
    when 11
      name, type = column(table), pick('text', 'i64', 'varchar(6)', 'i32')
      types[name] = type if types.key?(name)
      "ALTER #{name} TYPE #{type}#{" USING #{type.start_with?('i') ? "length(#{name}::text)" : "#{name}::text"}" if one_in(2)}"
    else alter_property(table)
    end
  end

  def alter_property(table)
    name = column(table)
    changes = ['SET NOT NULL', 'DROP NOT NULL', 'DROP DEFAULT', 'DROP IDENTITY IF EXISTS', 'DROP EXPRESSION IF EXISTS']
    # The Go core aborts on an identity of a column that is no scalar.
    changes << "TYPE i64, ALTER #{name} SET NOT NULL, ALTER #{name} ADD GENERATED #{pick('ALWAYS', 'BY DEFAULT')} AS IDENTITY#{" (SEQUENCE NAME #{name(table)})" if one_in(2)}"
    "ALTER #{name} #{pick(*changes)}"
  end

  def create_table(table)
    @tables[table] = NAMES.sample(2 + @random.rand(3), random: @random).to_h { |name| [name, pick(*TYPES)] }
    parts = @tables[table].map { |name, type| "#{name} #{type}#{' UNIQUE' if one_in(3)}" }
    parts << "PRIMARY KEY (#{column(table)})" if one_in(2)
    parts << constraint(table) if one_in(4)
    add "CREATE TABLE #{table} (#{parts.join(', ')})"
    2.times { insert(table) }
  end

  def insert(table)
    written = @tables[table].to_a.reject { one_in(6) }
    return if written.empty?
    rows = Array.new(1 + @random.rand(5)) { "(#{written.map { |_, type| value(type) }.join(', ')})" }
    add "INSERT INTO #{table} (#{written.map(&:first).join(', ')}) OVERRIDING SYSTEM VALUE VALUES #{rows.join(', ')}#{' ON CONFLICT DO NOTHING' if one_in(2)}"
  end

  def edit(table)
    name = column(table)
    case @random.rand(20)
    when 0..9
      before = @tables[table].dup
      add "ALTER TABLE #{table} #{Array.new(pick(1, 2, 2, 3, 3, 4, 5)) { action(table) }.join(', ')}"
      @tables[table] = before if one_in(3)
    when 10..11 then add "CREATE #{pick('', '', 'UNIQUE ')}INDEX #{name(table)} ON #{table} (#{columns(table)})#{" WHERE #{name} IS NOT NULL" if one_in(5)}"
    when 12 then add "CREATE INDEX ON #{table} ((#{name}::text || 'x')#{", #{column(table)}" if one_in(3)})"
    when 13 then add "DROP INDEX #{name(table)}"
    when 14
      add "ALTER TABLE #{table} RENAME #{name} TO #{other = pick(*NAMES)}"
      types = @tables[table]
      types[other] = types.delete(name) if types.key?(name) && !types.key?(other)
    when 15 then add pick("ALTER TABLE #{table} RENAME CONSTRAINT #{name(table)} TO #{name(table)}", "CREATE SEQUENCE #{name(table)}", "CREATE TABLE #{name(table)}_x (x i32 UNIQUE)", 'DROP VIEW IF EXISTS v', "CREATE VIEW v AS SELECT #{name} FROM #{table}")
    when 16..17 then insert(table)
    when 18 then add "UPDATE #{table} SET #{name} = #{value(@tables[table][name] || 'text')} WHERE #{column(table)} IS NOT NULL"
    else add "DELETE FROM #{table} WHERE #{name}::text < '#{pick('1', '2', 'a')}'"
    end
  end
end
