# frozen_string_literal: true

# The argument-coercion cost table (spec/design/arg-coercion.md §3, builtin-registration.md D9), read
# by spec/functions/verify.rb, spec/functions/coercion_snapshot.rb and scripts/gen_catalog.rb so all
# three see one table: the VALUE rows are casts.toml's implicit casts at their `coercion_cost`, in
# casts.toml order; the LITERAL rows are compare.toml's [[arg_coercion]] rows, in file order. Each row
# is a Hash with "from", "to" and "cost".

require "toml-rb"

module ArgCoercions
  # The literal sources of the table and the default type each adapts from (types.md §6).
  LITERAL_SOURCES = { "integer_literal" => "i64", "decimal_literal" => "decimal" }.freeze

  module_function

  def value_rows(casts)
    (casts["cast"] || []).select { |c| c["mode"] == "implicit" }.map do |c|
      { "from" => c["from"], "to" => c["to"], "cost" => c["coercion_cost"] }
    end
  end

  def literal_rows(compare)
    compare["arg_coercion"] || []
  end

  def rows(spec_dir)
    casts = TomlRB.load_file(File.join(spec_dir, "types", "casts.toml"))
    compare = TomlRB.load_file(File.join(spec_dir, "types", "compare.toml"))
    value_rows(casts) + literal_rows(compare)
  end
end
