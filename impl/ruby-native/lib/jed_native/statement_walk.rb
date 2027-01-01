# frozen_string_literal: true

module JedNative
  # A walk of the statement a host wrote, for what an error says about it. It runs on the error path
  # only, visits the queries inside out in the order written, and knows the relations at every level.
  class StatementWalk
    # A relation of a query level. `catalog` is the table or view it names. One the reference cannot see
    # is not visible: `lateral` tells whether LATERAL would reach it and `qualified` whether its columns
    # are reachable only through its qualifier. `barred` is the left side of a RIGHT or FULL join.
    Entry = Struct.new(:label, :columns, :catalog, :visible, :lateral, :qualified, :barred, keyword_init: true)

    # The relations hidden from a FROM item's body, and whether that body is a parenthesized join.
    Frame = Struct.new(:entries, :join)

    # A query level: the comma items its ON clause cannot see, its relations, and the frames hidden from
    # the bodies between it and the next level.
    # `columns` is a query's scope, typed.
    Level = Struct.new(:unseen, :entries, :frames, :on_clause, :arguments, :columns, keyword_init: true)

    # A FROM item: its own entry, or the entries inside a parenthesized join.
    Item = Struct.new(:entry, :inner)

    def initialize(engine, statement)
      @statement = statement
      @binder = ParameterBindings.new(engine, statement)
      @engine = engine
    end

    private

    # What a search does at a reference or a query it meets.
    def enter_reference(node, levels) = nil
    def enter_query(node, scope) = nil

    def visit(node, levels, frames = [])
      case node
      when Array then node.each { |child| visit(child, levels) }
      when Hash
        case node[:kind]
        when :column, :star
          enter_reference(node, levels) if SourcePosition.of(node)
        when :select, :values, :set_operation, :setop then query(node, levels, frames)
        when :insert, :update, :delete, :merge then write(node, levels)
        when :create_table then definition(node, node[:name], node[:columns], levels)
        when :alter_table, :create_index then definition(node, node[:table] || node[:name], nil, levels)
        else node.each_value { |child| visit(child, levels) if child.is_a?(Hash) || child.is_a?(Array) }
        end
      end
    end

    def with_ctes(node, levels, frames = [])
      outer = @binder.ctes
      @binder.ctes = outer.dup
      @engine.cte_planning_order(node).each do |cte|
        if node[:recursive]
          columns = named_columns(cte, seed_columns(cte))
          @binder.ctes[cte[:name]] = columns
        end
        visit(cte[:query], levels, frames)
        columns = named_columns(cte, source_columns({ kind: :subquery, query: cte[:query] }))
        @binder.ctes[cte[:name]] = columns
      end
      yield
    ensure
      @binder.ctes = outer
    end

    def seed_columns(cte)
      query = cte[:query]
      source_columns({ kind: :subquery, query: %i[set_operation setop].include?(query[:kind]) ? query[:left] : query })
    end

    def named_columns(cte, columns)
      columns.each_with_index.map { |column, index| column.merge(name: cte[:columns]&.[](index) || column[:name]) }
    end

    def query(node, levels, frames)
      with_ctes(node, levels, frames) do
        case node[:kind]
        when :select
          items = from_items(node, levels, frames)
          scope = quietly([]) { @binder.scope_columns(node, levels.filter_map(&:columns).last || []) }
          inside = levels + [level(items, frames, columns: scope)]
          node.each { |name, child| visit(child, inside) unless %i[from joins with].include?(name) }
          enter_query(node, scope)
        when :values
          output = Item.new(entry('*VALUES*', source_columns({ kind: :subquery, query: node }), nil))
          node.each { |name, child| visit(child, levels + [level(name == :order_by ? [output] : [], frames)]) unless name == :with }
          enter_query(node, quietly([]) { @binder.statement_columns(node) })
        else
          visit(node[:left], levels, frames)
          visit(node[:right], levels, frames)
          node.each { |name, child| visit(child, levels) unless %i[left right with].include?(name) }
          enter_query(node, [])
        end
      end
    end

    def write(node, levels)
      with_ctes(node, levels) do
        target = Item.new(entry(node[:alias] || node[:table], source_columns({ kind: :table, name: node[:table], database: node[:database] }), node[:table]))
        items = node[:source] ? from_items(node[:source], levels, []) : []
        conflict = [target, Item.new(entry('excluded', target.entry.columns.map { |name| { name: name } }, nil))]
        node.each do |name, child|
          case name
          when :with, :source then nil
          when :rows, :query then visit(child, levels)
          when :on_conflict then visit(child, levels + [level(conflict, [])])
          else visit(child, levels + [level([target] + items, [])])
          end
        end
      end
    end

    def definition(node, name, columns, levels)
      columns ||= source_columns({ kind: :table, name: name, database: node[:database] })
      inside = levels + [level([Item.new(entry(name, columns, name))], [])]
      node.each { |key, child| visit(child, key == :query ? levels : inside) }
    end

    def level(items, frames, **options)
      Level.new(unseen: [], entries: visible_entries(items), frames: frames, **options)
    end

    # The FROM relations in order, an aliased join giving its inner ones in its place, then those inside
    # the unaliased joins.
    def visible_entries(items)
      items.flat_map { |item| item.entry ? [item.entry].select(&:label) : item.inner.reject(&:visible) } +
        items.flat_map { |item| item.entry ? [] : item.inner.select(&:visible) }
    end

    def entry(label, columns, catalog)
      Entry.new(label: @engine.local_domain_name(label), columns: columns.map { |column| column[:name] }, catalog: @engine.local_domain_name(catalog), visible: true)
    end

    def from_items(node, levels, frames)
      sources = (node[:from] || []).each_with_index.flat_map do |source, index|
        [[source, nil]] + (node[:joins] || []).select { |join| (join[:from_index] || 0) == index }.map { |join| [join[:relation], join] }
      end
      items, start = [], 0
      sources.each_with_index do |(source, join), index|
        start = index unless join
        visit_source(source, join, items, start, levels, frames)
        items << item(source, levels)
        next unless join && join[:on]
        clause = level(items[start..], frames, on_clause: true)
        clause.unseen = hidden_entries(items[0...start]) { [false, false] }
        visit(join[:on], levels + [clause])
      end
      items
    end

    def visit_source(source, join, items, start, levels, frames)
      return if source[:kind] == :table
      group, function = source[:kind] == :join_group, !%i[subquery values join_group].include?(source[:kind])
      if function || source[:lateral]
        siblings = level(items, frames)
        if join && %i[right full].include?(join[:kind])
          left = visible_entries(items[start..])
          siblings.entries = siblings.entries.map { |sibling| left.any? { |entry| entry.equal?(sibling) } ? sibling.dup.tap { |entry| entry.barred = true } : sibling }
        end
        levels, frames = levels + [siblings], []
        levels += [level([], [], arguments: true)] if function
      elsif !items.empty?
        frames += [Frame.new(hidden_from(items, start, join), group)]
      end
      return from_items(source, levels, frames) if group
      return visit(source.reject { |name, _| name == :kind }, levels) if function
      visit(source[:query] || source, levels, frames)
    end

    # The relations before a FROM item, as its body sees them (§11.8).
    def hidden_from(items, start, join)
      start = items.length unless join
      reachable = !join || !%i[right full].include?(join[:kind])
      hidden_entries(items) do |index|
        lateral = index < start || reachable
        [lateral, !lateral && (!items[index].entry || items.length - start >= 2)]
      end.each { |entry| entry.barred = true unless entry.lateral }
    end

    def hidden_entries(items)
      items.each_with_index.flat_map do |item, index|
        lateral, qualified = yield index
        (item.entry ? [item.entry].select(&:label) : item.inner).map do |entry|
          entry.dup.tap do |hidden|
            hidden.lateral, hidden.qualified = lateral && entry.visible, qualified && entry.visible
            hidden.visible = false
          end
        end
      end
    end

    def item(source, levels)
      if source[:kind] == :join_group
        inner = quietly([]) { from_entries(source, levels) }
        inner = inner.map { |entry| entry.dup.tap { |hidden| hidden.visible = false } } if source[:alias]
        return Item.new(nil, inner)
      end
      catalog = source[:name] if source[:kind] == :table && !(!source[:database] && @binder.ctes.key?(source[:name]))
      label = source[:alias] || source[:name] || source.dig(:expr, :name)
      Item.new(entry(label, source_columns(source), catalog))
    end

    def from_entries(group, levels)
      sources = (group[:from] || []) + (group[:joins] || []).map { |join| join[:relation] }
      sources.flat_map do |source|
        found = item(source, levels)
        found.entry ? [found.entry] : found.inner
      end
    end

    # A body that does not resolve has no columns to suggest.
    def source_columns(source) = quietly([]) { @binder.relation_columns(source) }

    def quietly(fallback)
      yield
    rescue Error
      fallback
    end
  end
end
