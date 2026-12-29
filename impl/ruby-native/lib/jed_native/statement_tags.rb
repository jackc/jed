# frozen_string_literal: true

module JedNative
  # The name a message gives a statement (PostgreSQL's command tag).
  module StatementTags
    TAGS = {
      truncate: 'TRUNCATE TABLE', create_enum: 'CREATE TYPE',
      create_matview: 'CREATE MATERIALIZED VIEW', drop_matview: 'DROP MATERIALIZED VIEW',
      alter_matview: 'ALTER MATERIALIZED VIEW', refresh_matview: 'REFRESH MATERIALIZED VIEW'
    }.freeze
    QUERIES = %i[select values set_operation setop].freeze

    module_function

    # A WITH statement is named by its main statement.
    def tag(statement)
      statement = statement[:query] || statement[:body] while statement[:kind] == :with
      kind = statement[:kind]
      return 'SELECT' if QUERIES.include?(kind)
      TAGS[kind] || kind.to_s.tr('_', ' ').upcase
    end

    def read_only_error(statement)
      Error.new('25006', "cannot execute #{tag(statement)} in a read-only transaction")
    end
  end
end
