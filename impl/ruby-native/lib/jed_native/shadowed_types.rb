# frozen_string_literal: true

module JedNative
  # A user type may take a built-in type's name, which it never answers to: the name reads as the
  # built-in first (domain.md §1). Its key in the catalog is marked, so no type lookup finds it.
  module ShadowedTypes
    MARK = "\0"
    KINDS = %i[create_type create_enum create_domain alter_domain alter_type drop_type drop_domain].freeze

    module_function

    def key(name) = Types::BUILTIN_NAMES.include?(name) ? MARK + name : name

    def written(name) = name.delete_prefix(MARK)

    module Statements
      def dispatch(statement)
        return super unless statement.is_a?(Hash) && KINDS.include?(statement[:kind])

        named = statement.merge(name: statement[:name] && ShadowedTypes.key(statement[:name]))
        named[:names] = statement[:names].map { |name| ShadowedTypes.key(name) } if statement[:names]
        return super(statement) if named == statement

        begin
          super(named)
        rescue Error => error
          raise error.exception(error.message.delete(MARK))
        end
      end
    end
  end
  Engine.prepend(ShadowedTypes::Statements)
end
