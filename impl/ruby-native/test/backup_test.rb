# frozen_string_literal: true

# Online backup as a host call (api.md §2.10). Mirrors the Go core's backup_test.go; the bytes of each
# form are checked in storage_rewrite_test.rb.
require 'tmpdir'
require_relative '../lib/jed_native'

def assert(condition, message)
  raise message unless condition
end

def expect_state(state)
  yield
rescue JedNative::Error => error
  assert(error.sqlstate == state, "expected #{state}, got #{error.message}")
else
  raise "expected #{state}"
end

FORMS = %i[page_identical compacted].freeze

Dir.mktmpdir('jed-ruby-backup') do |directory|
  path = File.join(directory, 'source')
  copies = FORMS.to_h { |form| [form, File.join(directory, "copy-#{form}")] }
  refused = File.join(directory, 'refused')
  JedNative.create(path) do |db|
    db.execute('CREATE TABLE t (id i64 PRIMARY KEY, v text)')
    db.execute("INSERT INTO t SELECT g, repeat('x', 200) FROM generate_series(1, 300) g")
    db.execute('DELETE FROM t WHERE id > 200')

    # The form is named in every call, and a refused call leaves nothing behind.
    begin
      db.backup(refused)
      raise 'a backup without a form succeeded'
    rescue ArgumentError
      nil
    end
    [nil, :pages, 'compact', 1].each { |form| expect_state('22023') { db.backup(refused, form: form) } }
    assert(Dir.children(directory).grep(/refused/).empty?, 'a refused backup left a file')

    # It neither waits for a writer nor copies its uncommitted rows.
    writer = db.write_session
    writer.execute("INSERT INTO t VALUES (1000, 'pending')")
    copies.each { |form, copy| db.backup(copy, form: form.to_s) }
    writer.commit
    copies.each do |form, copy|
      expect_state('58P02') { db.backup(copy, form: form) }
      JedNative.open(copy) do |copied|
        assert(copied.query('SELECT count(*), max(id) FROM t').rows == [[200, 200]], "#{form}: the copy has other rows")
        assert(copied.data_version == db.data_version - (form == :page_identical ? 1 : 0), "#{form}: version #{copied.data_version}")
        assert(copied.integrity_check.ok?, "#{form}: the copy is damaged")
      end
    end
    # What a read-only handle must reproduce below.
    copies.each { |form, copy| db.backup("#{copy}-writable", form: form) }
  end

  source = File.binread(path)
  JedNative.open(path, read_only: true) do |db|
    copies.each do |form, copy|
      db.backup("#{copy}-read-only", form: form)
      assert(File.binread("#{copy}-read-only") == File.binread("#{copy}-writable"), "#{form}: a read-only handle writes another copy")
    end
  end
  assert(File.binread(path) == source, 'a backup wrote to its source')
  assert(Dir.children(directory).grep(/jedtmp/).empty?, 'a backup left its temporary file')
end
puts 'ruby-native backup: named forms, open writers, read-only handles and refusals passed'
