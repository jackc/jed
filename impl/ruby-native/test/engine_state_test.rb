# frozen_string_literal: true

require 'prism'
require_relative '../lib/jed_native'

# An engine has few enough instance variables for the JITs. Ruby keeps up to 126 of them in the slots of an
# object and any more in a hash table, where each read costs several times as much (engine_state.rb).
module NativeEngineStateTests
  LIMIT = 122

  # The instance variables that the methods of an engine and of its modules name, some of them as symbols.
  class Names < Prism::Visitor
    attr_reader :found

    def initialize
      @modules = JedNative::Engine.ancestors.map(&:name)
      @path, @engine, @found = [], false, []
      super
    end

    def visit_module_node(node) = within(node, node.constant_path.slice) { super }
    def visit_class_node(node) = within(node, node.constant_path.slice) { super }
    def visit_singleton_class_node(node) = nil
    def visit_def_node(node) = node.receiver ? nil : super

    def visit_symbol_node(node)
      note(node.unescaped.to_sym) if node.unescaped.start_with?('@') && @nested
    end

    def visit_call_node(node)
      nested, @nested = @nested, node.name == :nested_level && node.arguments.arguments.first.is_a?(Prism::SelfNode)
      node.arguments.arguments.grep(Prism::SymbolNode).each { |name| note(:"@#{name.unescaped}") } if node.name.start_with?('attr_') && node.arguments
      super
    ensure
      @nested = nested
    end

    %w[read write target or_write and_write operator_write].each do |form|
      define_method(:"visit_instance_variable_#{form}_node") do |node|
        note(node.name)
        super(node)
      end
    end

    private

    def note(name) = (@found << name if @engine)

    def within(_node, name)
      outer, path = @engine, @path
      @path = [*path, name]
      @engine = @modules.include?(@path.join('::'))
      yield
    ensure
      @engine, @path = outer, path
    end
  end

  def self.run
    names = Names.new
    Dir[File.expand_path('../lib/jed_native/**/*.rb', __dir__)].each { |file| Prism.parse_file(file).value.accept(names) }
    count = names.found.uniq.length
    raise "only #{count} variables found" if count < 60
    raise "an engine can have #{count} instance variables, more than #{LIMIT}: keep some in EngineState" if count > LIMIT
    puts 'PASS engine_state'
  end
end

NativeEngineStateTests.run
