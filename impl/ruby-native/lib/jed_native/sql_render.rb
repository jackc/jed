# frozen_string_literal: true

module JedNative
  # Persist SQL as SQL tokens. No Ruby source or host object serialization is
  # admitted to a catalog entry, so another core can read the same definitions.
  module SQLRender
    module_function

    def identifier(name)
      '"' + name.to_s.gsub('"', '""') + '"'
    end

    def string(value) = "'#{value.to_s.gsub("'", "''")}'"

    def type_name(type, modifier = nil)
      base = type.to_s
      array = base.end_with?('[]')
      base = base.delete_suffix('[]') if array
      base = identifier(base) unless base.match?(/\A[a-z][a-z_0-9]*\z/)
      if modifier
        values = modifier.is_a?(Hash) ? modifier[:args] || [modifier[:precision], modifier[:scale]].compact : Array(modifier)
        values = values.map { |v| v.is_a?(String) ? identifier(v) : v }
        base += " ( #{values.join(' , ')} )" unless values.empty?
      end
      base + (array ? ' [ ]' : '')
    end
  end
end
