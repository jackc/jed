# frozen_string_literal: true

module JedNative
  # An engine error (api.md §7): its SQLSTATE, and an informational message that no caller may match.
  # The other fields are the structured diagnostics of error-fields.md, nil where one does not apply.
  class Error < StandardError
    FIELDS = %i[constraint_name table_name database_name column_name data_type_name detail hint position].freeze

    attr_reader :sqlstate
    attr_accessor(*FIELDS)
    # What the statement boundary needs to find the place of the error, never a field: the text that
    # could not be read or the relation that is missing, and that a node has settled the position.
    # `reference` marks the error of a column reference.
    attr_accessor :subject, :placed, :reference, :completed

    def initialize(sqlstate, message, **fields)
      @sqlstate = sqlstate
      fields.each { |name, value| public_send(:"#{name}=", value) }
      super("#{sqlstate}: #{message}")
    end
  end
end
