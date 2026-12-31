# frozen_string_literal: true

module JedNative
  # Whether and where a regular expression matches. The Pike VM (regex.rb) goes on from a list
  # of threads by the next character alone, so each list it reaches is a state, and a step between two of
  # them is worked out once. A step also remembers how many threads the VM would have run for it, which is
  # what a match pays (cost.md §3 "regex_step").
  class RegexAutomaton
    # `accepting` is the place of the first thread at a match. `inner` are the steps by the code of the
    # character read, `last` those by one that ends the text.
    State = Struct.new(:threads, :accepting, :inner, :last)
    # `origins` hold two entries for each thread of the state: which one of the state before it came from,
    # and the slots that it saved its position in on the way.
    Step = Struct.new(:state, :work, :accepted, :origins)

    # The instructions that look around their position.
    POSITIONED = %i[line_start line_end gate].freeze
    # What the states and steps that are kept may add up to. Past that they start over, and a program that
    # starts over often keeps to the VM.
    MAX_THREADS = 16_384
    MAX_STEPS = 1024
    MAX_RESTARTS = 16
    # A long text is paid for in parts.
    CHECKPOINT = 4096

    def self.for(code, newline_sensitive)
      code.none? { |operation, _| POSITIONED.include?(operation) } && new(code, newline_sensitive)
    end

    def initialize(code, newline_sensitive)
      @code, @newline_sensitive = code, newline_sensitive
      @seen = Array.new(code.length, 0)
      @pass = @restarts = 0
      clear
    end

    def usable? = @restarts <= MAX_RESTARTS

    # The codes of a text's characters as the program compares them.
    def self.codes(text, insensitive)
      codes = text.ascii_only? ? text.bytes : text.codepoints
      insensitive ? codes.map! { |code| code >= 65 && code <= 90 ? code + 32 : code } : codes
    end

    def match?(codes, context)
      final = codes.length - 1
      opening = opening(true, final < 0)
      state, work, accepted, index = opening.state, opening.work, false, 0
      while index <= final
        code = codes[index]
        step = index < final ? state.inner[code] || add(state.inner, state, code, false) : state.last[code] || add(state.last, state, code, true)
        work += step.work
        accepted = true if step.accepted
        state = step.state
        break if state.threads.empty?
        index += 1
        if work >= CHECKPOINT
          context&.charge_checked(work)
          work = 0
        end
      end
      context&.charge_checked(work) if work > 0
      accepted || !state.accepting.nil?
    end

    # The slots of the match that a search from `start` finds, or nil. The steps taken lead back from it.
    def search(codes, start, slots, context)
      length = codes.length
      step = opening(start.zero?, start == length)
      state, work, steps, index = step.state, step.work, [step], start
      matched = last = nil
      while true
        matched, last = state.accepting, index - start if state.accepting
        break if index == length || state.threads.empty?
        code = codes[index]
        index += 1
        step = index < length ? state.inner[code] || add(state.inner, state, code, false) : state.last[code] || add(state.last, state, code, true)
        work += step.work
        state = step.state
        steps << step
        if work >= CHECKPOINT
          context&.charge_checked(work)
          work = 0
        end
      end
      context&.charge_checked(work) if work > 0
      matched && saved(steps, matched, last, start, slots)
    end

    private

    # The last position saved in a slot counts.
    def saved(steps, thread, last, start, slots)
      values = Array.new(slots)
      last.downto(0) do |index|
        origins = steps[index].origins
        written = origins[2 * thread + 1]
        thread = origins[2 * thread]
        written&.each { |slot| values[slot] ||= start + index }
      end
      values
    end

    def clear
      @states, @openings, @kept, @steps = {}, {}, 0, 0
    end

    # The step to the first state of a search that begins at the start of the text, at its end, or neither.
    def opening(starts, ends)
      @openings[starts ? (ends ? 3 : 2) : (ends ? 1 : 0)] ||= begin
        threads, origins = [], []
        @pass += 1
        work = follow(threads, origins, nil, 0, starts, ends)
        Step.new(state(threads), work, false, origins)
      end
    end

    def state(threads)
      @states[threads] ||= begin
        @kept += threads.length + 1
        State.new(threads, threads.index { |pc| @code[pc][0] == :match }, {}, {})
      end
    end

    def add(steps, state, code, ends)
      if @steps >= MAX_STEPS || @kept >= MAX_THREADS
        @restarts += 1
        clear
      end
      @steps += 1
      steps[code] = step(state.threads, code, ends)
    end

    # The threads that go on over a character. One that accepts leaves out those after it.
    def step(threads, code, ends)
      char, following, origins, work, accepted = [code].pack('U'), [], [], 0, false
      @pass += 1
      threads.each_with_index do |pc, place|
        instruction = @code[pc]
        break accepted = true if instruction[0] == :match
        work += follow(following, origins, place, pc + 1, false, ends) if RegexProgram.takes?(instruction, char, newline_sensitive: @newline_sensitive)
      end
      @kept += following.length
      Step.new(state(following), work, accepted, origins)
    end

    # Adds the threads that wait for a character from `pc` on. Answers how many it ran.
    def follow(list, origins, origin, pc, starts, ends)
      waiting, work = [[pc, nil]], 0
      until waiting.empty?
        pc, written = waiting.pop
        next if @seen[pc] == @pass
        @seen[pc] = @pass
        work += 1
        operation, first, second = @code[pc]
        case operation
        when :jump then waiting << [first, written]
        when :split then waiting << [second, written] << [first, written]
        when :save then waiting << [pc + 1, [*written, first]]
        when :start then waiting << [pc + 1, written] if starts
        when :end then waiting << [pc + 1, written] if ends
        else
          list << pc
          origins << origin << written
        end
      end
      work
    end
  end
end
