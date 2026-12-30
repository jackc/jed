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
puts 'ruby-native literal_value cost: ROW slots passed'
