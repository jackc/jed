# frozen_string_literal: true

module JedNative
  # An engine error (api.md §7): its SQLSTATE, and an informational message that no caller may match.
  # The other fields are the structured diagnostics of error-fields.md, nil where one does not apply.
  class Error < StandardError
    FIELDS = %i[constraint_name table_name database_name column_name data_type_name detail hint position].freeze

    attr_reader :sqlstate
    attr_accessor(*FIELDS)

    def initialize(sqlstate, message, **fields)
      @sqlstate = sqlstate
      fields.each { |name, value| public_send(:"#{name}=", value) }
      super("#{sqlstate}: #{message}")
    end
  end
end
