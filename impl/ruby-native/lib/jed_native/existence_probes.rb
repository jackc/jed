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
        table, bytes = @engine.existence_table(@join) { |built| [kept(built), (held_bytes(built) if @engine.accounts_memory?)] }
        return if table.nil?
        return @table = table if bytes.nil? || hold(bytes, row)
        @engine.meter_rewind(attempt)
        nil
      end

      def length = @table.length
      def absent? = false
      def probed(count) = @probes += count

      private

      # What stays of the rows that a build by column has read.
      def kept(built) = built.rows

      # What the entries of the table take up.
      def held_bytes(built)
        table, parts = built.rows, @join.types.length
        bytes = table.length * (MemorySchedule::ENTRY + parts * MemorySchedule::VALUE)
        @join.types.each_with_index do |type, part|
          next if JoinFootprint::SIZELESS.include?(type)
          bytes += table.each_key.sum { |key| LogicalMemory.payload(parts == 1 ? key : key[part], type) }
        end
        bytes
      end

      # Reserves the entries of the table. nil when they do not fit, or belong in scratch.
      def hold(bytes, row)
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
        build unless built? || @plain && @engine.typed_operators? && table
        @engine.correlated(@join.node.extra[:scope], row) do
          if @table then return found_by_column?(row)
          else @keys.each_match(row) { |candidate| return true if @engine.evaluate(@join.candidate, candidate) == true }
          end
        end
        false
      end

      # What a program finds the rows of a bucket by: the position of the next one after each, if any bucket has
      # several, and the values of the columns that are compared.
      attr_reader :buckets

      private

      def kept(built)
        columns = ColumnLookups.compared(@join).map { |slot| typed?(slot) ? built.side.column(slot).values : built.side.values(slot) }
        @buckets, @engine_values = [built.following, *columns], nil
        built.rows
      end

      def definition(slot) = @join.body.relations.first.stored[:columns][slot]
      def typed?(slot) = !ColumnForms.of(definition(slot)).nil?

      def held_bytes(built)
        columns = @join.body.relations.first.stored[:columns]
        JoinFootprint.buckets(built, columns.length, JoinFootprint::Payload.new(columns, @engine.touched_ordinals(@join.body, 0)))
      end

      # Tests the rows of a bucket for a row that comes from elsewhere than a program.
      def found_by_column?(row)
        key = key_of(row, @join.outer, CostSchedule::HASH_PROBE) or return false
        work = CostSchedule::HASH_PROBE * @engine.hash_key_blocks(key.sum { |part| 4 + part.bytesize })
        values = row.values_at(*@join.outer)
        position = @table[values.length == 1 ? values[0] : values]
        following, candidate = @buckets[0], []
        while position
          @engine.charge(work)
          engine_values.each { |slot, column| candidate[slot] = column[position] }
          return true if @engine.evaluate(@join.candidate, candidate) == true
          position = following && following[position]
        end
        false
      end

      # The columns that are compared, as the evaluator reads them.
      def engine_values
        @engine_values ||= ColumnLookups.compared(@join).zip(@buckets.drop(1)).map do |slot, values|
          next [slot, values] unless typed?(slot)
          column = definition(slot)
          [slot, values.map { |value| ColumnForms.engine_value(column[:type], value, ColumnForms.fixed_scale(column)) }]
        end
      end

      def build
        pairs = @join.inner.each_with_index.map { |slot, part| QueryPlan::HashKey.new(@join.outer[part], slot, @join.types[part]) }
        @keys = PlanRelations::SpilledJoinTable.new(@engine, pairs, 0)
        columns, width = @engine.touched_ordinals(@join.body, 0), @join.body.input_width
        each_inner_row { |row| @keys.build([@engine.place_row(Array.new(width), 0, row, columns)]) }
      end
    end

    # Whether one of several rows from an index passes the conditions of an EXISTS, by column. They owe the same
    # as one after another up to the first that does.
    class RunTest
      attr_reader :program

      def initialize(engine, join)
        @program = CorrelatedBody::BodyProgram.new(engine, join.body, join.local, [], folds: false, priced: true)
        @runs = ColumnProgram.nodes(join.local).none? { |node| ColumnProgram::UNCALLED_KINDS.include?(node.kind) }
        @asked = 0
      end

      # Whether enough probes got so far, or one of them so much further, for a program to pay.
      def worthwhile?(engine, tested)
        @asked += 1 if tested == 1
        @asked >= CorrelatedBody::WORTHWHILE || tested >= PlanColumns::FIRST_RUN_ROWS || engine.compiles_at_once?
      end

      def ready?(engine) = @runs && @program.ready?(engine) { true }

      # nil, with nothing paid, where the rows have to be tested one after another: for an error or a ceiling
      # among them, or since those after the first that passes paid for what its values allocated.
      def any?(engine, reader, rows, inputs)
        mark, prices = engine.values_mark, []
        state = catch(JoinFrames::DECLINED) { run(rows, inputs, prices) }
        spent, last = prices
        if state && (last.nil? || engine.values_mark == mark)
          read = last ? last + 1 : rows.length
          owed = reader.owed(rows, 0, read) + read + (spent || state[ColumnProgram::FILTERING])
          unless engine.cost_limited? && owed >= engine.cost_headroom
            engine.debit(owed)
            return !last.nil?
          end
        end
        engine.rewind_values(mark)
        nil
      end

      private

      def run(rows, inputs, prices)
        columns = @program.layout(false).ordinals.map { |ordinal| rows.column(ordinal) or return }
        dense = !inputs.include?(nil) && columns.all?(&:dense)
        values = @program.layout(dense).ordinals.map { |ordinal| rows.column(ordinal).values }
        state = @program.state
        state if @program.kernel(dense).call(values, 0, rows.length, inputs, state, prices, [])
      end
    end

    class IndexProbe
      attr_reader :probes

      def initialize(engine, join)
        @engine, @join = engine, join
        @probes = 0
        @body = join.body
        @stored = @body.relations.first.stored
        @predicate = @body.join_on(0) if join.target
        # It stays with the plan, as for the other bodies of correlated subqueries.
        join.reader = IndexReader.open(engine, @stored, join.index, @body.touched.first, cover: false) || false if join.reader.nil?
        @reader = join.reader
      end

      def path = 'join/index'

      def found?(row)
        @probes += 1
        # Comparisons of the two rows are among the conditions that a row from the index has to pass.
        @engine.correlated(@join.node.extra[:scope], row) { @reader ? read? : walk? }
      end

      def close = nil
      def built? = false

      private

      def read?
        lower, upper = @reader.bounds(@engine, nil)
        return false if lower == :none
        enter
        alone, inputs = 0, nil
        @reader.each_part(lower, upper) do |part, slot, limit|
          if @join.index_only?
            next if slot == limit
            @engine.charge
            return true
          end
          while slot < limit
            # After a row in vain the next are tested together, ever more of them.
            inputs = run_inputs(alone) if inputs.nil? && alone.positive?
            if inputs
              stop = [slot + (alone * 4).clamp(RUN, FoldOrder::CHECKPOINT_ROWS), limit].min
              passes = @join.run_test.any?(@engine, @reader, @reader.gather(part, slot, stop), inputs)
              return true if passes
              if passes == false
                alone += stop - slot
                slot = stop
                next
              end
              inputs = false
            end
            return true if passes?(*@reader.row(part, slot))
            alone += 1
            slot += 1
          end
        end
        false
      end
      RUN = 16

      # What a program that tests many rows at once takes from the enclosing row, false without one, or nil
      # while too few rows were tested for one.
      def run_inputs(alone)
        return false if @join.target || !@engine.typed_operators? || !@engine.correlated_programs?
        test = @join.run_test ||= RunTest.new(@engine, @join)
        return unless test.worthwhile?(@engine, alone)
        test.ready?(@engine) && @engine.column_inputs(test.program) || false
      end

      # The same over a table that the statement's transaction has changed.
      def walk?
        range = @engine.index_ranges(@stored, @join.index).first or return false
        enter
        columns = @engine.touched_ordinals(@body, 0)
        @engine.send(:secondary_walk_entries, @stored, @join.index.name, range.lower, range.upper, reverse: false).each do |_, candidate|
          if @join.index_only?
            @engine.charge
            return true
          end
          return true if passes?(candidate, @engine.point_fetch_units(@stored, candidate, columns) + 1)
        end
        false
      end

      def enter = @engine.debit(@stored[:native_secondary_metadata][@join.index.name][:height] * CostSchedule::PAGE_READ)

      def passes?(candidate, owed)
        @engine.charge
        @engine.debit(owed)
        candidate = joined_target(candidate) if @join.target
        candidate && (@join.local.nil? || @engine.evaluate(@join.local, candidate) == true)
      end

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
