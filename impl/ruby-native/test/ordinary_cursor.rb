# frozen_string_literal: true

# Sends statements to the ordinary cursor while a block runs, so that a test can hold the direct readers to it.
module NativeOrdinaryCursor
  module Readers
    def build(...) = NativeOrdinaryCursor.only? ? nil : super
  end
  [JedNative::PointRows, JedNative::ScalarRows, JedNative::KeyedRows].each { |reader| reader.singleton_class.prepend(Readers) }

  def self.only? = @only

  def self.when(only)
    previous, @only = @only, only
    yield
  ensure
    @only = previous
  end
end
