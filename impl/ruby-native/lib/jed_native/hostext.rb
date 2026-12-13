# frozen_string_literal: true

module JedNative
  # The example extensions shipped with the core (spec/design/host-types.md §11, §11.1), loaded by
  # name (the corpus's `# load-extension: NAME` directive).
  module HostExt
    def self.load(name, environment)
      case name
      when 'inet'
        require_relative 'hostext/inet'
        Inet.register(environment)
      when 'tiers'
        require_relative 'hostext/tiers'
        Tiers.register(environment)
      when 'layouts'
        require_relative 'hostext/layouts'
        Layouts.register(environment)
      else raise Error.new('42704', "extension #{name} does not exist")
      end
    end
  end
end
