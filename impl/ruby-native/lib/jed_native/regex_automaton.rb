# frozen_string_literal: true

module JedNative
  # Whether a regular expression matches, without its captures. The Pike VM (regex.rb) goes on from a list
  # of threads by the next character alone, so each list it reaches is a state, and a step between two of
  # them is worked out once. A step also remembers how many threads the VM would have run for it, which is
  # what a match pays (cost.md §3 "regex_step").
  class RegexAutomaton
    # `inner` are the steps by the code of the character read, `last` those by one that ends the text.
    State = Struct.new(:threads, :accepting, :inner, :last)
    Step = Struct.new(:state, :work, :accepted)

    # The instructions that look around their position.
    POSITIONED = %i[line_start line_end gate].freeze
    # What the states and steps that are kept may add up to. Past that they start over, and a program that
    # starts over often keeps to the VM.
    MAX_THREADS = 8192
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
      opening = final < 0 ? @opening_last ||= open(true) : @opening ||= open(false)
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
      accepted || state.accepting
    end

    private

    def clear
      @states, @kept, @steps = {}, 0, 0
      @opening = @opening_last = nil
    end

    def open(ends)
      threads = []
      @pass += 1
      work = follow(threads, 0, true, ends)
      Step.new(state(threads), work, false)
    end

    def state(threads)
      @states[threads] ||= begin
        @kept += threads.length + 1
        State.new(threads, threads.any? { |pc| @code[pc][0] == :match }, {}, {})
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
      char, following, work, accepted = [code].pack('U'), [], 0, false
      @pass += 1
      threads.each do |pc|
        instruction = @code[pc]
        break accepted = true if instruction[0] == :match
        work += follow(following, pc + 1, false, ends) if RegexProgram.takes?(instruction, char, newline_sensitive: @newline_sensitive)
      end
      Step.new(state(following), work, accepted)
    end

    # Adds the threads that wait for a character from `pc` on. Answers how many it ran.
    def follow(list, pc, starts, ends)
      waiting, work = [pc], 0
      while (pc = waiting.pop)
        next if @seen[pc] == @pass
        @seen[pc] = @pass
        work += 1
        operation, first, second = @code[pc]
        case operation
        when :jump then waiting << first
        when :split then waiting << second << first
        when :save then waiting << pc + 1
        when :start then waiting << pc + 1 if starts
        when :end then waiting << pc + 1 if ends
        else list << pc
        end
      end
      work
    end
  end
end
