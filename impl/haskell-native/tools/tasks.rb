# frozen_string_literal: true

# Shared helpers for the opt-in haskell-native:* mise tasks (spec/design/haskell-native-experiment.md).
require "digest"
require "fileutils"
require "json"
require "tmpdir"
require_relative "../../../scripts/lib/tasks"

module HaskellNativeTasks
  module_function

  ROOT = Tasks::ROOT
  CORE = File.join(ROOT, "impl/haskell-native")
  DEV = File.join(ROOT, ".dev/haskell-native")
  TOOLCHAINS = JSON.parse(File.read(File.join(CORE, "toolchains.json")))

  def artifact_dir(name) = File.join(DEV, TOOLCHAINS.fetch("artifacts").fetch(name).fetch("directory"))
  def ghc_bin = File.join(artifact_dir("ghc"), "bin")
  def cabal = File.join(artifact_dir("cabal"), "cabal")
  def cabal_dir = File.join(DEV, "cabal-home")

  # Environment for every cabal/ghc invocation: the pinned compiler first on PATH, a private
  # cabal home so nothing touches ~/.cabal.
  def env
    { "PATH" => "#{ghc_bin}:#{File.dirname(cabal)}:#{ENV.fetch('PATH')}", "CABAL_DIR" => cabal_dir }
  end

  def command!(*args, chdir: ROOT, env: {})
    ok = system(env, *args, chdir: chdir)
    abort "Command failed: #{args.join(' ')}" unless ok
  end

  def installed?
    File.executable?(File.join(ghc_bin, "ghc")) && File.executable?(cabal)
  end

  def require_installed!
    abort "Haskell toolchain missing; run `mise run haskell-native:setup`" unless installed?
  end

  def cabal!(*args)
    require_installed!
    command!(cabal, *args, "--with-compiler=#{File.join(ghc_bin, 'ghc')}", chdir: CORE, env: env)
  end
end
