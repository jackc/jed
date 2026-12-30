# frozen_string_literal: true

require_relative '../lib/jed_native'

# A ROW of an INSERT ... VALUES slot is free only as the grammar's literal_value (cost.md, "INSERT ...
# VALUES expression slot"). No cost suite pins the slots that look like one and are expressions.
db = JedNative.memory
db.execute('CREATE TYPE pair AS (x i32, y i32)')
db.execute('CREATE TABLE t (id i32 PRIMARY KEY, v pair)')
id = 0
cost = ->(slot) { db.execute("INSERT INTO t VALUES (#{id += 1}, #{slot})").cost }
free = cost.call('ROW(2, 1)')
{ 'ROW(-2, 1)' => 0, 'ROW(NULL, 1)' => 0, "ROW('2'::i32, 1)" => 1, "ROW(i32 '2', 1)" => 1, 'ROW((2), 1)' => 1,
  'ROW(-(2), 1)' => 1, '(ROW(2, 1))' => 1, '(2, 1)' => 1 }.each do |slot, extra|
  found = cost.call(slot) - free
  raise "#{slot} costs #{found} more than a literal ROW" if found != extra
end

# An ARRAY of string literals is a literal_value too, and a parenthesized field is not.
db.execute('CREATE TYPE tagged AS (tags text[], n i32)')
db.execute('CREATE TABLE w (id i32 PRIMARY KEY, v tagged)')
tagged = ->(slot) { db.execute("INSERT INTO w VALUES (#{id += 1}, #{slot})").cost }
free = tagged.call('ROW(NULL, 1)')
{ "ROW(ARRAY['a'], 1)" => 0, "ROW(ARRAY['a', 'b'], 1)" => 0, "ROW(ARRAY['a'], (1))" => 1 }.each do |slot, extra|
  found = tagged.call(slot) - free
  raise "#{slot} costs #{found} more than a literal ROW" if found != extra
end

# A field that no value could fill fails when the statement resolves, though it writes no row.
db.execute('CREATE TYPE dated AS (d date, a i32[])')
db.execute('CREATE TABLE u (id i32 PRIMARY KEY, v dated)')
{ "ROW('x', NULL)" => '22007', "ROW(NULL, '{x}')" => '22P02', "ROW(NULL, ARRAY['1'])" => '42846', "ROW(NULL, ARRAY['1'::text])" => '42846',
  "ROW('2020-01-01', '{1}')" => nil, 'ROW(NULL, ARRAY[1])' => nil }.each do |value, state|
  found = begin
    db.execute("UPDATE u SET v = #{value} WHERE false") && nil
  rescue JedNative::Error => error
    error.sqlstate
  end
  raise "an update to #{value} gave #{found.inspect}" unless found == state
end
puts 'ruby-native literal_value: ROW slots and fields passed'
