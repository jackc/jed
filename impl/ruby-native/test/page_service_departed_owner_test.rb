# frozen_string_literal: true

# An owner that shuts down may close the stream as soon as it reads the message that ends a client's last
# read or write, while the client is still sending it. What the client gave back ended with the
# connection, so neither call may fail.
require 'rbconfig'
require 'tmpdir'
require_relative '../lib/jed_native'

Dir.mktmpdir('jed-ruby-departed-owner') do |directory|
  path = File.join(directory, 'database')
  JedNative.create(path) do |owner|
    owner.execute('CREATE TABLE t (id i32 PRIMARY KEY)')
    client = <<~RUBY
      require #{File.expand_path('../lib/jed_native', __dir__).inspect}
      db = JedNative.open(#{path.inspect})
      # Loses the connection while the message `name` is being sent.
      lose = lambda do |name|
        connection = db.engine.instance_variable_get(:@storage).instance_variable_get(:@service_remote).connection
        connection.define_singleton_method(:request) do |sent, *arguments, **options|
          super(sent, *arguments, **options).tap do
            next unless sent == name
            fail_connection(JedNative::Error.new('08006', 'stream closed in another thread'))
            raise failure
          end
        end
      end
      reader = db.read_session
      p reader.query('SELECT count(*) FROM t').rows
      lose.call(:end_read)
      reader.close
      writer = db.write_session
      writer.execute('INSERT INTO t VALUES (1)')
      lose.call(:abort)
      writer.rollback
      writer.close
      # A commit was acknowledged before its pin is given back.
      writer = db.write_session
      writer.execute('INSERT INTO t VALUES (2)')
      lose.call(:end_read)
      writer.commit
      writer.close
      p db.query('SELECT id FROM t').rows
      db.close
    RUBY
    output = IO.popen([RbConfig.ruby, '-e', client], err: %i[child out], &:read)
    raise "the client answered:\n#{output}" unless output == "[[0]]\n[[2]]\n"
    raise 'the owner misses the commit' unless owner.query('SELECT id FROM t').rows == [[2]]
  end
end
puts 'ruby-native page service: a connection lost while a read or write ends passed'
