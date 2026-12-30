# frozen_string_literal: true

module JedNative
  # CREATE TYPE … AS ENUM, ALTER TYPE … ADD VALUE (spec/design/enum.md §1) and CREATE / ALTER /
  # DROP DOMAIN (domain.md §1, §5, §6; grammar.ebnf create_domain).
  module UserTypeSyntax
    def create_statement
      if at?('create') && at?('domain', 1)
        advance
        advance
        return create_domain
      end
      if at?('create') && at?('type', 1) && at?('as', 3) && at?('enum', 4)
        advance
        advance
        name = identifier
        expect('as')
        expect('enum')
        expect('(')
        labels = []
        unless at?(')')
          labels = separated do
            syntax('expected enum label') unless current.kind == :string
            advance.value
          end
        end
        expect(')')
        return { kind: :create_enum, name: name, labels: labels }
      end
      super
    end

    def drop_statement
      if at?('drop') && at?('domain', 1)
        advance
        advance
        skip = if_exists
        names = separated { identifier }
        cascade = accept('cascade')
        accept('restrict') unless cascade
        return { kind: :drop_domain, name: names.first, names: names, if_exists: skip, cascade: cascade }
      end
      super
    end

    def alter_statement
      if at?('alter') && at?('type', 1)
        advance
        advance
        name = identifier
        unless accept('add') && accept('value')
          unsupported('only ALTER TYPE … ADD VALUE is supported')
        end
        skip = if_not_exists
        syntax('expected enum label') unless current.kind == :string
        label = advance.value
        before = after = nil
        if accept('before')
          syntax('expected enum label') unless current.kind == :string
          before = advance.value
        elsif accept('after')
          syntax('expected enum label') unless current.kind == :string
          after = advance.value
        end
        return { kind: :alter_type, name: name, action: :add_value, label: label, if_not_exists: skip,
                 before: before, after: after }
      end
      if at?('alter') && at?('domain', 1)
        advance
        advance
        return alter_domain(identifier)
      end
      super
    end

    private

    def create_domain
      name = identifier
      accept('as')
      type_start = @index
      base, modifier = type_name
      result = placed({ kind: :create_domain, name: name, base: base, base_mod: modifier, collation: nil,
                        default: nil, not_null: nil, null: false, checks: [] }, type_start)
      loop do
        if at?('collate')
          syntax('multiple COLLATE clauses') if result[:collation]
          advance
          result[:collation] = collation_name
          next
        end
        if at?('default')
          syntax('multiple default expressions') if result.key?(:default_set)
          advance
          result[:default] = written { expression }
          result[:default_set] = true
          next
        end
        start = @index
        constraint = accept('constraint') ? identifier : nil
        if accept('not')
          expect('null')
          domain_conflict('42601', 'conflicting NULL/NOT NULL constraints', start) if result[:null]
          domain_conflict('42P17', 'redundant NOT NULL constraint definition', start) if result[:not_null]
          result[:not_null] = { name: constraint }
          result[:constraint_order] = (result[:constraint_order] || []) << [:not_null, constraint]
        elsif accept('null')
          domain_conflict('42601', 'conflicting NULL/NOT NULL constraints', start) if result[:not_null]
          result[:null] = true
        elsif accept('check')
          expect('(')
          expr = written { expression }
          expect(')')
          check = { name: constraint, expr: expr }
          result[:checks] << check
          result[:constraint_order] = (result[:constraint_order] || []) << [:check, constraint]
        else
          syntax('expected domain constraint') if constraint
          break
        end
      end
      result.delete(:default_set)
      result
    end

    # A constraint that the ones before it exclude, at its first token.
    def domain_conflict(sqlstate, message, start)
      raise Error.new(sqlstate, message, position: @places && @places[start])
    end

    def alter_domain(name)
      result = { kind: :alter_domain, name: name }
      if accept('set')
        if accept('default')
          result.merge(action: :set_default, expr: written { expression })
        elsif accept('not')
          expect('null')
          result.merge(action: :set_not_null, constraint: nil)
        elsif at?('schema')
          unsupported('ALTER DOMAIN SET SCHEMA is not supported')
        else
          syntax('expected DEFAULT or NOT NULL')
        end
      elsif accept('drop')
        if accept('default')
          result.merge(action: :drop_default)
        elsif accept('not')
          expect('null')
          result.merge(action: :drop_not_null)
        elsif accept('constraint')
          skip = if_exists
          constraint = identifier
          accept('cascade') || accept('restrict')
          result.merge(action: :drop_constraint, constraint: constraint, if_exists: skip)
        else
          syntax('expected DEFAULT, NOT NULL or CONSTRAINT')
        end
      elsif accept('add')
        constraint = accept('constraint') ? identifier : nil
        if accept('not')
          expect('null')
          if accept('not')
            expect('valid')
            semantic('0A000', 'NOT NULL constraints cannot be marked NOT VALID')
          end
          result.merge(action: :set_not_null, constraint: constraint)
        elsif accept('check')
          expect('(')
          expr = written { expression }
          expect(')')
          not_valid = false
          if accept('not')
            expect('valid')
            not_valid = true
          end
          result.merge(action: :add_check, constraint: constraint, expr: expr, not_valid: not_valid)
        else
          syntax('expected NOT NULL or CHECK')
        end
      elsif accept('validate')
        expect('constraint')
        result.merge(action: :validate_constraint, constraint: identifier)
      elsif accept('rename')
        if accept('constraint')
          old = identifier
          expect('to')
          result.merge(action: :rename_constraint, constraint: old, new_name: identifier)
        else
          expect('to')
          result.merge(action: :rename, new_name: identifier)
        end
      elsif at?('owner')
        unsupported('ALTER DOMAIN OWNER TO is not supported')
      else
        syntax('expected ALTER DOMAIN action')
      end
    end
  end
  Parser.prepend(UserTypeSyntax)
end
