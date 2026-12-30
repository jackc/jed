# frozen_string_literal: true

# The plans a session keeps, and the state of the methods compiled for them.
module NativeCachedPlans
  module_function

  def statements(session) = (session.engine.instance_variable_get(:@native_execution_plans) || {}).values

  # The plans of blocks, and the resolved scalar cursors.
  def plans(session)
    selects = statements(session).flat_map(&:plans).map(&:plan).grep(JedNative::QueryPlan::SelectPlan)
    selects + (session.engine.instance_variable_get(:@native_select_plans) || {}).values
  end

  def states(session) = plans(session).filter_map { |plan| plan.instance_variable_get(:@native_compiled_state) }
end
