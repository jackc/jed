# frozen_string_literal: true

# scripts/lib/jobs.rb — JED_JOBS, the per-host limit on how much the test tasks run at once
# (DEVELOPMENT.md §4).
#
# Unset, every task keeps its own default, sized for a large development machine. Set to N on a
# smaller host, N is the budget for the whole invocation: a task that fans out runs at most N workers,
# and the gate (scripts/gate.rb), whose steps fan out themselves, divides N between them.
#
# The gate hands each step its share in JED_STEP_JOBS, not by lowering JED_JOBS: a step is a nested
# `mise run`, which loads mise's [env] again, so a JED_JOBS set in a mise config file would replace
# the share with the full budget. JED_STEP_JOBS is internal; do not set it by hand.

module Jobs
  module_function

  # A gate step gets at least this many workers before the gate starts a second step beside it.
  STEP_WIDTH = 4

  # The limit in force for this process, or nil when the host sets none.
  def limit
    name = %w[JED_STEP_JOBS JED_JOBS].find { |candidate| !ENV.fetch(candidate, "").strip.empty? }
    return nil unless name

    value = Integer(ENV.fetch(name), 10, exception: false)
    abort "#{name} must be a positive integer, got #{ENV.fetch(name).inspect}" unless value&.positive?
    value
  end

  # A task's own default worker count, lowered to the limit if there is one.
  def cap(default) = [default, limit].compact.min

  # How the gate divides the limit between `count` steps: [steps at once, environment for each step].
  # The product of steps at once and workers per step never exceeds the limit.
  def split(count)
    total = limit
    return [count, {}] unless total

    at_once = (total / STEP_WIDTH).clamp(1, count)
    width = total / at_once
    [at_once, { "JED_STEP_JOBS" => width.to_s }.merge(tool_env(width))]
  end

  # The build tools' and test runners' own limits. A value the caller already set wins.
  def tool_env(width = limit)
    return {} unless width

    %w[CARGO_BUILD_JOBS RUST_TEST_THREADS GOMAXPROCS].reject { |name| ENV.key?(name) }.to_h { |name| [name, width.to_s] }
  end
end
