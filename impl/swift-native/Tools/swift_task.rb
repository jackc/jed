# frozen_string_literal: true

# The experiment's explicit task launcher. No default repository task imports it.
require "digest"
require "fileutils"
require "open3"

module SwiftNativeTasks
  ROOT = File.expand_path("../../..", __dir__)
  PACKAGE = File.join(ROOT, "impl/swift-native")
  # An independent scratch directory allows an isolated verification run to
  # retain its executable and pinned fixtures while a subsequent build runs.
  BUILD = File.expand_path(ENV.fetch("JED_SWIFT_BUILD_PATH", ".build"), PACKAGE)

  module_function

  # Keep SwiftPM's input files stable while a separate test run is editing the
  # package. Use a distinct BUILD per concurrent invocation. The set of paths
  # determines the directory, so removing a file never leaves a stale source.
  def snapshot
    inputs = Dir.chdir(PACKAGE) do
      Dir.glob(["Package.swift", "Package.resolved", "{Examples,Sources,Tests,Vendor}/**/*"]).select { |file| File.file?(file) }
    end
    directory = File.join(BUILD, "sources", Digest::SHA256.hexdigest(inputs.join("\0"))[0, 16])
    inputs.each do |path|
      source = File.join(PACKAGE, path)
      target = File.join(directory, path)
      next if File.file?(target) && FileUtils.compare_file(source, target)
      FileUtils.mkdir_p(File.dirname(target))
      FileUtils.cp(source, target, preserve: true)
    end
    directory
  end

  def command(operation, configuration: nil, extra: [])
    unless configuration.nil? || %w[debug release].include?(configuration)
      abort "configuration must be debug or release"
    end
    %w[cache config security clang-modules swift-modules].each do |name|
      FileUtils.mkdir_p(File.join(BUILD, name))
    end
    env = {
      "CLANG_MODULE_CACHE_PATH" => File.join(BUILD, "clang-modules"),
      "SWIFTPM_MODULECACHE_OVERRIDE" => File.join(BUILD, "swift-modules")
    }
    package = ENV["JED_SWIFT_SNAPSHOT"] == "1" ? snapshot : PACKAGE
    command = ["swift", operation, "--package-path", package,
               "--cache-path", File.join(BUILD, "cache"),
               "--config-path", File.join(BUILD, "config"),
               "--security-path", File.join(BUILD, "security"),
               "--scratch-path", BUILD, "--manifest-cache", "local"]
    command.concat(["--configuration", configuration]) if configuration
    # The compiler-driven build system needs no Swift Build service IPC; this
    # also makes sandboxed Linux builds independent of local socket permission.
    command.concat(["--build-system", "native"]) if %w[build test run].include?(operation)
    # `swift test` compiles a release build for `@testable import`; `swift build
    # --build-tests` does so only in debug, so ask for it explicitly.
    if operation == "build" && configuration == "release" && extra.include?("--build-tests")
      command.concat(["-Xswiftc", "-enable-testing"])
    end
    command.concat(extra)
    [env, command]
  end

  def run(operation, configuration: nil, extra: [])
    env, arguments = command(operation, configuration: configuration, extra: extra)
    Dir.chdir(PACKAGE) { exec(env, *arguments) }
  end

  # Build in the package so SwiftPM bookkeeping stays local, then execute the
  # tool in the caller's directory so source/output paths have normal semantics.
  def run_product(product, arguments:, configuration: "debug")
    env, build = command("build", configuration: configuration, extra: ["--product", product])
    unless system(env, *build, chdir: PACKAGE)
      exit($?&.exitstatus || 1)
    end
    env, location = command("build", configuration: configuration, extra: ["--show-bin-path"])
    output, error, status = Open3.capture3(env, *location, chdir: PACKAGE)
    abort error unless status.success?
    directory = output.strip
    abort "SwiftPM returned an invalid executable directory" if directory.empty? || directory.include?("\n")
    exec(env, File.join(directory, product), *arguments)
  end
end
