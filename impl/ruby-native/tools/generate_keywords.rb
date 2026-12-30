#!/usr/bin/env ruby
# frozen_string_literal: true
require_relative '../../../scripts/lib/bundle_setup'
require 'toml-rb'
root = File.expand_path('../../..', __dir__)
entries = TomlRB.load_file(File.join(root, 'spec/grammar/pg_keywords.toml')).fetch('keywords')
table = lambda do |name, words|
  rows = words.each_slice(8).map { |slice| "      #{slice.join(' ')}" }
  ["    #{name} = %w[", *rows, '    ].to_h { |word| [word, true] }.freeze']
end
quoted = entries.map { |entry| entry.fetch('word') }
reserved = entries.select { |entry| entry.fetch('category') == 'reserved' }.map { |entry| entry.fetch('word') }
lines = ['# frozen_string_literal: true', '', '# Generated from spec/grammar/pg_keywords.toml; opt-in experiment snapshot.', 'module JedNative', '  module PgKeywords',
         "    # What PostgreSQL's quote_identifier quotes, and the words that never head a typed string literal.",
         *table.call('QUOTED', quoted), *table.call('RESERVED', reserved), '  end', 'end', '']
File.write(File.join(root, 'impl/ruby-native/lib/jed_native/pg_keywords.rb'), lines.join("\n"))
