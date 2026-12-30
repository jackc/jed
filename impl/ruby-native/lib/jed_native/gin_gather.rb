# frozen_string_literal: true

module JedNative
  # Reads the postings a GIN query tree selects, as ascending storage keys (gin.md §6). The index's
  # nodes route every read: spans and leaf groups come from its interior keys, without reading a leaf.
  class GinGather
    # A term of an intersection: its posting range's page span and, once peeked, its runs.
    Term = Struct.new(:span, :runs, :bytes, :term, :peeked) do
      def order = [span, runs, bytes, term]
    end

    attr_reader :pages, :entries

    # `growth` hears of the entries read so far each time they grow.
    def initialize(codec, &growth)
      @codec, @growth = codec, growth
      @pages = @entries = 0
    end

    def union(arms)
      merge(arms.map { |tree, height, query| read(tree, height, query) })
    end

    private

    def read(tree, height, query)
      @tree, @height = tree, height
      evaluate(query)
    end

    def merge(lists) = lists.length == 1 ? lists[0] : lists.flatten(1).uniq.sort

    def evaluate(query)
      terms, children = query[:terms], query[:children]
      if query[:mode] == :any
        return merge(terms.map { |term| postings(term) } + children.map { |child| evaluate(child) })
      end
      children = children.dup
      keys = terms.empty? ? evaluate(children.shift) : intersect(terms)
      children.each do |child|
        break if keys.empty?
        found = evaluate(child).to_h { |key| [key, true] }
        keys = keys.select { |key| found.key?(key) }
      end
      keys
    end

    def add_entries(count)
      @entries += count
      @growth&.call(@entries)
    end

    def count_pages(lower, upper) = BTreeRange.page_count(@tree, lower, upper)

    def postings(term)
      upper = GinRuns.successor(term)
      @pages += count_pages(term, upper)
      decode(term, BTreeRange.each_key(@tree, term, upper))
    end

    def decode(term, runs)
      keys = []
      runs.each do |run|
        decoded = @codec.gin_decode_run(term, run)
        keys.concat(decoded)
        add_entries(decoded.length)
      end
      keys
    end

    def peek(term)
      term.peeked = BTreeRange.each_key(@tree, term.term, GinRuns.successor(term.term)).to_a
      @pages += term.span
      term.runs, term.bytes = term.peeked.length, term.peeked.sum(&:bytesize)
    end

    # gin.md §6.2: read the term with the smallest list, then probe the others with its keys.
    def intersect(terms)
      return postings(terms[0]) if terms.length == 1
      ordered = terms.map do |bytes|
        term = Term.new(count_pages(bytes, GinRuns.successor(bytes)), Float::INFINITY, Float::INFINITY, bytes, nil)
        peek(term) if term.span <= @height
        term
      end.sort_by!(&:order)
      # A short list that straddles two leaves ties with a much longer one.
      if ordered[0].span == @height + 1 && ordered[1].span == @height + 1
        ordered.first(2).each { |term| peek(term) }
        ordered[0], ordered[1] = ordered[1], ordered[0] if (ordered[1].order <=> ordered[0].order).negative?
      end
      driver = ordered.shift
      keys = driver.peeked ? decode(driver.term, driver.peeked) : postings(driver.term)
      ordered.each do |term|
        break if keys.empty?
        keys = probe(term.term, keys)
      end
      keys
    end

    # The candidates whose posting exists, probed in groups that fall in one leaf.
    def probe(term, candidates)
      survivors = []
      limit = GinRuns.successor(term)
      start = 0
      while start < candidates.length
        first = term + candidates[start]
        bound = BTreeRange.leaf_bound(@tree, first)
        finish = bound ? (start...candidates.length).bsearch { |index| term + candidates[index] >= bound } || candidates.length : candidates.length
        add_entries(finish - start)
        last = term + candidates[finish - 1]
        # A posting lies in the first run past its probe, so the group reads up to the run past `last`.
        runs = []
        BTreeRange.each_key(@tree, first, limit) do |run|
          runs << run
          break if run > last
        end
        @pages += count_pages(first, "#{runs.last && runs.last > last ? runs.last : last}\0".b)
        append_found(survivors, term, runs, candidates, start...finish)
        start = finish
      end
      survivors
    end

    def append_found(survivors, term, runs, candidates, group)
      slot, held = 0, nil
      group.each do |index|
        probe = term + candidates[index]
        while slot < runs.length && runs[slot] <= probe
          slot += 1
          held = nil
        end
        return if slot == runs.length
        held ||= @codec.gin_decode_run(term, runs[slot]).to_h { |key| [key, true] }
        survivors << candidates[index] if held.key?(candidates[index])
      end
    end
  end

  # Key ranges [lower, upper) of a B+tree. A nil bound is open.
  module BTreeRange
    module_function

    def child_range(node, lower, upper)
      first = lower ? node[:keys].bsearch_index { |key| key > lower } || node[:keys].length : 0
      last = upper ? node[:keys].bsearch_index { |key| key >= upper } || node[:keys].length : node[:children].length - 1
      first..last
    end

    # The nodes that overlap the range, from interior keys alone.
    def page_count(node, lower, upper)
      return 0 unless node
      children = node[:children]
      return 1 if children.empty?
      range = child_range(node, lower, upper)
      # Every node between the two edges is whole.
      1 + range.sum { |slot| page_count(children[slot], slot == range.begin ? lower : nil, slot == range.end ? upper : nil) }
    end

    # The keys from this one on that no longer share its leaf, or nil when its leaf is the last.
    def leaf_bound(node, key)
      bound = nil
      until node[:children].empty?
        slot = node[:keys].bsearch_index { |separator| separator > key }
        bound = node[:keys][slot] if slot
        node = node[:children][slot || node[:keys].length]
      end
      bound
    end

    def each_key(node, lower, upper, &block)
      return enum_for(:each_key, node, lower, upper) unless block
      return unless node
      if node[:children].empty?
        keys = node[:keys]
        slot = lower ? keys.bsearch_index { |key| key >= lower } || keys.length : 0
        while slot < keys.length && (upper.nil? || keys[slot] < upper)
          yield keys[slot]
          slot += 1
        end
        return
      end
      child_range(node, lower, upper).each { |slot| each_key(node[:children][slot], lower, upper, &block) }
    end

    def each_key_back(node, lower, upper, &block)
      return enum_for(:each_key_back, node, lower, upper) unless block
      return unless node
      if node[:children].empty?
        keys = node[:keys]
        slot = (upper ? keys.bsearch_index { |key| key >= upper } || keys.length : keys.length) - 1
        while slot >= 0 && (lower.nil? || keys[slot] >= lower)
          yield keys[slot]
          slot -= 1
        end
        return
      end
      child_range(node, lower, upper).to_a.reverse_each { |slot| each_key_back(node[:children][slot], lower, upper, &block) }
    end
  end
end
