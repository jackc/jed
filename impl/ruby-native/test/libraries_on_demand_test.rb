# frozen_string_literal: true

require 'rbconfig'
require 'tmpdir'

# The libraries that jed loads where it first uses them, in threads of a new process that all use one for
# the first time.
module NativeLibrariesOnDemandTests
  LIBRARY = File.expand_path('../lib', __dir__)
  # A digest and an encrypted file need OpenSSL, which loads the sockets; a file needs the sockets, and a
  # spill a temporary file.
  THREADS = <<~'RUBY'
    require 'jed_native'
    names = %i[OpenSSL SecureRandom Socket UNIXServer UNIXSocket Tempfile]
    abort "loaded with jed: #{names.select { |name| Object.const_defined?(name) }}" if names.any? { |name| Object.const_defined?(name) }
    start = Queue.new
    credential = JedNative::Credential.key('k' * 32)
    work = [
      -> { JedNative.memory { |db| db.query("SELECT md5('a')").rows } },
      -> { JedNative.memory { |db| db.work_mem = 1024; db.query('SELECT g FROM generate_series(1, 500) AS g(g) ORDER BY -g').rows.length } },
      -> { JedNative.create("#{ARGV[0]}/a.jed", fsync: false) { |db| db.query('SELECT 1').rows } },
      -> { JedNative.create("#{ARGV[0]}/b.jed", fsync: false, credential: credential) { |db| db.query('SELECT 1').rows } }
    ]
    threads = (work * 2).each_with_index.map do |task, number|
      Thread.new { start.pop; number < work.length ? task.call : JedNative.memory { |db| db.query("SELECT sha256('a')").rows } }
    end
    threads.length.times { start << true }
    threads.each(&:value)
  RUBY

  module_function

  def run
    4.times do
      Dir.mktmpdir do |dir|
        output = IO.popen([RbConfig.ruby, '-I', LIBRARY, '-e', THREADS, dir], err: %i[child out], &:read)
        raise "a first use on several threads failed: #{output[0, 2000]}" unless $?.success?
      end
    end
    puts 'ruby-native libraries on demand: first uses on several threads passed'
  end
end

NativeLibrariesOnDemandTests.run
