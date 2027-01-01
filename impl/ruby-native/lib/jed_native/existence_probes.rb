# frozen_string_literal: true

module JedNative
  # Runs the EXISTS subqueries a plan answers without executing their bodies
  # (planner.md §3.3.2): from a set of the inner keys built at the first probe,
  # or by one index descent per outer row.
  module ExistenceProbes
    def with_existence_probes(plan)
      return yield if plan.physical.existence.empty?
      probes = plan.physical.existence.to_h { |join| [join.node, (join.index ? IndexProbe : join.candidate ? BucketProbe : HashProbe).new(self, join)] }
      previous = probes.to_h { |node, _| [node.object_id, @plan_run.existence[node]] }
      probes.each { |node, probe| @plan_run.existence[node] = probe }
      yield
    ensure
      probes&.each do |node, probe|
        @paths&.add(probe.path, probe.probes)
        probe.close
        previous[node.object_id] ? @plan_run.existence[node] = previous[node.object_id] : @plan_run.existence.delete(node)
      end
    end

    # The hash probes of a block that no row has asked yet, by their nodes.
    def unbuilt_probes(plan)
      plan.physical.existence.to_h { |join| [join.node, @plan_run.existence[join.node]] }.compare_by_identity.select { |_, probe| probe.is_a?(HashProbe) && !probe.built? }
    end

    # A point read of one row by its storage key, or nil.
    def existence_row(stored, key, columns, fetches)
      debit((stored.dig(:native_primary_metadata, :height) || 1) + fetches * CostSchedule::INDEX_FETCH)
      row = stored_point(stored, key) or return
      debit(1 + primary_scan_units(stored, [row], columns).sum)
      row
    end

    # The body's local conjuncts read no enclosing row.
    def locally
      enclosing, @outer = @outer, []
      yield
    ensure
      @outer = enclosing
    end

    class HashProbe
      attr_reader :probes
      # What the scan would hold that asks for the table (InputFootprint).
      attr_writer :input

      def initialize(engine, join)
        @engine, @join, @codec = engine, join, engine.statistics_codec
        @probes = 0
        # Whether equal values of a row and of the table are equal Ruby objects.
        @plain = join.types.all? { |type| Types::INTEGER_BITS.key?(type) || type == 'uuid' }
      end

      def path = 'join/hash'

      def found?(row)
        @probes += 1
        build unless built? || @plain && @engine.typed_operators? && table
        key = key_of(row, @join.outer, CostSchedule::HASH_PROBE)
        return false if key.nil?
        return @keys.get(key).first unless @table
        values = row.values_at(*@join.outer)
        @table.key?(values.length == 1 ? values[0] : values)
      end

      def close
        @keys&.close
        @engine.query_memory_release(@held) if @held
        @held = nil
      end
      def built? = !(@keys || @table).nil?

      # Undoes the build, for a run whose charges are taken back.
      def forget
        close
        @keys = @table = nil
        @probes = 0
      end

      # As a lookup of a column program (column_lookups.rb), whose table holds the typed values. `row` is the
      # place in its batch of the first row that asks.
      def table(row = nil)
        return @table if built?
        attempt = @engine.meter_mark
        table = @engine.existence_table(@join) or return
        return @table = table if !@engine.accounts_memory? || hold(table, row)
        @engine.meter_rewind(attempt)
        nil
      end

      def length = @table.length
      def absent? = false
      def probed(count) = @probes += count

      private

      # Reserves the entries of the table. nil when they do not fit, or belong in scratch.
      def hold(table, row)
        parts = @join.types.length
        bytes = table.length * (MemorySchedule::ENTRY + parts * MemorySchedule::VALUE)
        @join.types.each_with_index do |type, part|
          next if JoinFootprint::SIZELESS.include?(type)
          bytes += table.each_key.sum { |key| LogicalMemory.payload(parts == 1 ? key : key[part], type) }
        end
        return if !@engine.query_memory_room?(bytes) || @engine.spill_available? && bytes > @engine.work_mem
        @held = @engine.query_memory_owner
        @engine.query_memory_add(@held, bytes)
        @input&.table(row, bytes) if row
        true
      end

      def build
        @keys = SpillStateMap.new(@engine)
        each_inner_row do |row|
          key = key_of(row, @join.inner, CostSchedule::HASH_BUILD)
          @keys.insert(key, @join.inner.map { |slot| row[slot] }) if key
        end
      end

      # The rows of the table that pass the conditions of the body's own.
      def each_inner_row
        body = @join.body
        stored = body.relations.first.stored
        columns = @engine.touched_ordinals(body, 0)
        range = ScanBounds::KeyBound.new
        @engine.locally do
          @engine.charge_primary_range(stored, range, columns)
          @engine.each_primary_row(stored, range, false) do |row|
            @engine.charge
            next if @join.local && @engine.evaluate(@join.local, row) != true
            yield row
          end
        end
      end

      # The key's values, or nil when one is NULL and so equals nothing.
      def key_of(row, slots, unit)
        present = true
        key = slots.each_with_index.map do |slot, index|
          value = row[slot]
          if value.nil?
            @engine.charge(unit)
            present = false
          else
            body = @engine.join_key_body(@codec, @join.types[index], value)
            @engine.charge(unit * @engine.hash_key_blocks(body.bytesize))
            body
          end
        end
        key if present
      end
    end

    # Where the two rows are compared by more than the key, the rows themselves are kept in the buckets of a
    # hash join, and tested one after another.
    class BucketProbe < HashProbe
      def found?(row)
        @probes += 1
        build unless built?
        @engine.correlated(@join.node.extra[:scope], row) do
          @keys.each_match(row) { |candidate| return true if @engine.evaluate(@join.candidate, candidate) == true }
        end
        false
      end

      private

      def build
        pairs = @join.inner.each_with_index.map { |slot, part| QueryPlan::HashKey.new(@join.outer[part], slot, @join.types[part]) }
        @keys = PlanRelations::SpilledJoinTable.new(@engine, pairs, 0)
        columns, width = @engine.touched_ordinals(@join.body, 0), @join.body.input_width
        each_inner_row { |row| @keys.build([@engine.place_row(Array.new(width), 0, row, columns)]) }
      end
    end

    class IndexProbe
      attr_reader :probes

      def initialize(engine, join)
        @engine, @join = engine, join
        @probes = 0
        @body = join.body
        @stored = @body.relations.first.stored
        @columns = engine.touched_ordinals(@body, 0)
        @predicate = @body.join_on(0) if join.target
      end

      def path = 'join/index'

      def found?(row)
        @probes += 1
        name = @join.index.name
        # Comparisons of the two rows are among the conditions that a row from the index has to pass.
        @engine.correlated(@join.node.extra[:scope], row) do
          range = @engine.index_ranges(@stored, @join.index).first or return false
          @engine.debit(@stored[:native_secondary_metadata][name][:height] * CostSchedule::PAGE_READ)
          @engine.send(:secondary_walk_entries, @stored, name, range.lower, range.upper, reverse: false).each do |_, candidate|
            @engine.charge
            return true if @join.index_only?
            @engine.debit(@engine.point_fetch_units(@stored, candidate, @columns) + 1)
            candidate = joined_target(candidate) if @join.target
            return true if candidate && (@join.local.nil? || @engine.evaluate(@join.local, candidate) == true)
          end
        end
        false
      end

      def close = nil
      def built? = false

      private

      # The candidate with the one target row its key names, if ON accepts it.
      def joined_target(candidate)
        relation = @body.relations[1]
        stored = relation.stored
        range = @engine.primary_ranges(stored, @join.target, candidate).first or return
        fetches = stored[:native_primary_metadata][:height] < 2 ? 0 : 1
        other = @engine.existence_row(stored, range.low, @engine.touched_ordinals(@body, 1), fetches) or return
        joined = @engine.join_rows(@body.input_width, candidate, relation.offset, other)
        joined if @engine.evaluate(@predicate, joined) == true
      end
    end
  end
  Engine.include(ExistenceProbes)
end
