# frozen_string_literal: true

module JedNative
  # Selected plans. A SelectPlan is one SELECT after resolution, rewriting and
  # access selection; execution and EXPLAIN both read it. Row layouts:
  #
  #   input row     the relations' columns, concatenated in FROM order
  #   grouped row   grouping keys, aggregate results, GROUPING masks
  #   window row    input or grouped row, computed window keys, window results
  #   sort row      the last of those, then the ORDER BY expressions' values
  #
  # A `:column` expression's value is a slot of the row its clause reads:
  # filters, joins, grouping keys and aggregate arguments read the input row,
  # everything above reads the widest row built so far.
  module QueryPlan
    # `kind` is :table, :catalog, :function, :cte or :derived. `body` is the
    # plan of a view, derived table, or CTE planned where it is read. `lateral`
    # marks a relation evaluated once per row of the relations before it.
    # `query` is the body's syntax and `scope` the names it was planned under.
    Relation = Struct.new(:kind, :source, :name, :label, :offset, :columns, :stored, :body, :cte, :function,
                          :lateral, :nullable, :query, :scope, keyword_init: true) do
      def width = columns.length
      def range = offset...(offset + width)
      def base? = kind == :table
    end

    # A set-returning function: `arguments` read the preceding relations as
    # outer level 0. `scope` is a catalog relation's database. `left_scope` is the columns of those
    # relations, one array for all their rows: the plans of subqueries are kept by the scopes around them.
    FunctionSource = Struct.new(:name, :arguments, :call, :signature, :scope, :left_scope, keyword_init: true)

    Join = Struct.new(:kind, :on)
    OrderSlot = Struct.new(:slot, :descending, :nulls_first, :collation)
    # `partition` and `order` (OrderSlots) read the window row.
    Window = Struct.new(:call, :partition, :order, :arguments, :filter, :frame, keyword_init: true)

    # WHERE and ON conjuncts moved to where they are first decidable. Index k
    # of `on` covers joins[k]; `filters` and `bodies` are per relation.
    # `access` is the predicate index selection reads, when wider than WHERE.
    Pushdown = Struct.new(:contradiction, :filters, :bodies, :where_split, :residual, :on_split, :on, :access, keyword_init: true)

    # The physical choices. `accesses[i]` is the PlanAccess of relation i or
    # nil; `probes[i]` is set instead when the join reads relation i once per
    # outer row through an index, its bound holding `native_sibling` outers.
    # `relation_order` is the join order (nil: FROM order); `steps[k]` joins
    # relation_order[k + 1] and evaluates the ON clauses `on` lists. For two
    # relations `hash_keys` is the step's keys. At most one of the ordering
    # fields is set; with one, no Sort runs. `top_k` bounds the Sort.
    class Physical
      attr_accessor :accesses, :probes, :relation_order, :steps, :hash_keys, :primary_order, :index_order,
                    :nearest, :join_primary_order, :top_k, :existence, :estimates

      def initialize(relations)
        @accesses = Array.new(relations)
        @probes = Array.new(relations)
        @estimates = Array.new(relations)
        @steps = []
        @existence = []
      end

      # nil, or the direction the storage key order is read in.
      def reverse? = primary_order == :reverse || index_order&.reverse == true
      def ordered? = !!(primary_order || index_order || nearest || join_primary_order)
    end

    # `probe_on` is the ON clause (or -1 for WHERE) the probe's bound reads.
    JoinStep = Struct.new(:probe_on, :on, :hash_keys)
    # Slots of the input row that must be equal, and their common key type.
    HashKey = Struct.new(:left, :right, :type)
    IndexOrder = Struct.new(:name, :reverse, :covering)

    class SelectPlan
      attr_accessor :statement, :relations, :joins, :filter, :aggregate, :group_keys, :group_expressions,
                    :group_sets, :groupings, :aggregates, :windows, :window_keys, :having, :order,
                    :order_expressions, :projections, :columns, :distinct, :distinct_on, :limit, :offset,
                    :touched, :pushdown, :physical, :join_group, :group_columns, :group_before_join, :execution, :streams, :columnar, :pipelined, :sources, :programs, :keyed, :entry_fold

      # The plan as it was chosen, with relations of its own and without what execution derived.
      def unread
        dup.tap do |plan|
          plan.relations = relations.map(&:dup)
          plan.execution = plan.streams = plan.columnar = plan.pipelined = plan.sources = plan.keyed = plan.entry_fold = nil
          plan.remove_instance_variable(:@native_join_plans) if plan.instance_variable_defined?(:@native_join_plans)
        end
      end

      def input_width = relations.sum(&:width)
      def grouped_width = group_keys.length + aggregates.length + groupings.length

      # Width of the row window keys are appended to.
      def window_base = aggregate ? grouped_width : input_width
      def order_base = window_base + window_keys.length + windows.length

      def contradiction? = !pushdown.nil? && pushdown.contradiction

      # WHERE as evaluated over joined rows.
      def residual_filter
        pushdown && !pushdown.contradiction && pushdown.where_split ? pushdown.residual : filter
      end

      # ON clause k as evaluated over joined rows.
      def join_on(index)
        split = pushdown && !pushdown.contradiction && pushdown.on_split && pushdown.on_split[index]
        split ? pushdown.on[index] : joins[index].on
      end

      # The predicate access paths are read from.
      def access_predicate
        pushdown && !pushdown.contradiction && pushdown.access || filter
      end

      # The conjuncts relation `index` applies as it is read.
      def relation_filter(index)
        pushdown && !pushdown.contradiction ? pushdown.filters&.[](index) : nil
      end

      def relation_of(slot) = relations.index { |relation| relation.range.cover?(slot) }
      def sorted? = !order.empty? && !physical.ordered?
      def touched_count(index) = touched[index].count(true)
      def output_types = columns.map { |column| column[:type] }
    end

    SetPlan = Struct.new(:statement, :operation, :all, :left, :right, :columns, :order, :limit, :offset, :sources, keyword_init: true) do
      def output_types = columns.map { |column| column[:type] }
    end

    ValuesPlan = Struct.new(:statement, :rows, :columns, :sources, keyword_init: true) do
      def output_types = columns.map { |column| column[:type] }
    end

    # `mode` is :inline or :materialize. An inline CTE's plan hangs from its
    # reference (`expanded`); `recursive` is the plan of its recursive term and
    # `recursion` what the term's rows go through (CTEs#resolve_recursive_cte).
    CommonTable = Struct.new(:name, :query, :columns, :binding, :plan, :mode, :recursive, :recursion, :modifying, :at_reference,
                             :expanded, :hint, :references, :rows, keyword_init: true) do
      # Whether its references read one buffer: as its hint says, else when it
      # has several.
      def buffered? = hint.nil? ? references >= 2 : hint
    end

    WithPlan = Struct.new(:statement, :tables, :body, keyword_init: true) do
      def output_types = body.output_types
    end

    # How a write reads its target table: `filter` runs over the rows `access`
    # yields, and `touched` marks the columns read. A contradiction reads nothing.
    TargetScan = Struct.new(:table, :filter, :access, :touched, :contradiction, keyword_init: true)

    # INSERT, UPDATE, DELETE and MERGE. `source` is the plan of INSERT's or
    # MERGE's rows, `defaults` the view defaults INSERT adds to each. `target`
    # is the target's own scan. For MERGE that scan runs once per source row
    # (an enclosing level of its filter), unless `hash_keys` joins the whole
    # target to the source on `on`; `unmatched` is the scan NOT MATCHED BY
    # SOURCE needs, and `merge` its resolved clauses (Merge#merge_prepare).
    #
    # `assignments` holds an UPDATE's or an ON CONFLICT DO UPDATE's writes as
    # [column, expression] and `conflict_filter` the latter's WHERE, over the
    # target row, then EXCLUDED. `returning` reads the slots of
    # `returning_scope`: the current row, then the OLD and NEW rows it names.
    # `view_checks` and `view_visibility` pair each view of the chain that a
    # write goes through with the condition its new rows, or the rows that an ON
    # CONFLICT updates, must meet (views.md §15.6, §15.7).
    MutationPlan = Struct.new(:statement, :kind, :name, :detail, :source, :defaults, :target, :on, :hash_keys, :unmatched,
                              :assignments, :conflict_filter, :returning, :returning_scope, :returning_columns, :merge, :sources,
                              :view_checks, :view_visibility, keyword_init: true)
  end
end
