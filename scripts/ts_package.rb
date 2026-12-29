# frozen_string_literal: true

# Stage compiled entry points separately so development can still run source directly.
require_relative "lib/tasks"
require "json"
require "tmpdir"
include Tasks

tools = File.join(TS_DIR, "node_modules/.bin")
Dir.mktmpdir("jed-package") do |tmp|
  stage = File.join(tmp, "jed-ts")
  src = File.join(stage, "src")
  sh "#{tools}/tsc", "-p", "#{TS_DIR}/tsconfig.package.json", "--outDir", src
  # tsc rewrites relative imports in JS, but leaves URL literals and declaration imports alone.
  Dir.glob("#{src}/**/*.js").each do |path|
    text = File.read(path)
    next unless text.include?("new URL(")
    File.write(path, text.gsub(/(new URL\("\.\/[^"]+)\.ts"/, '\1.js"'))
  end
  Dir.glob("#{src}/**/*.d.ts").each do |path|
    File.write(path, File.read(path).gsub(/(["']\.\.?\/[^"']+)\.ts(["'])/, '\1.js\2'))
  end
  manifest = JSON.parse(File.read("#{TS_DIR}/package.json"))
  manifest.delete("scripts")
  manifest.delete("devDependencies")
  manifest["exports"].delete("./internal")
  manifest["exports"].transform_values! { |path| path.sub(/\.ts\z/, ".js") }
  File.write("#{stage}/package.json", JSON.pretty_generate(manifest))
  FileUtils.cp(["#{TS_DIR}/jed_lock.node", "#{TS_DIR}/README.md"], stage)
  sh "npm", "pack", "--silent", chdir: stage
  tarball = Dir.glob("#{stage}/*.tgz").fetch(0)
  if ARGV.first
    FileUtils.cp(tarball, ARGV.fetch(0))
    next
  end

  app = File.join(tmp, "app")
  FileUtils.cp_r("#{TS_DIR}/package-test", app)
  File.write("#{app}/package.json", '{"type":"module","private":true}')
  # Use the exact already-installed production dependencies. This also works offline.
  deps = manifest.fetch("dependencies").keys.map do |name|
    sh "npm", "pack", "--silent", "--pack-destination", tmp, chdir: "#{TS_DIR}/node_modules/#{name}"
    Dir.glob("#{tmp}/*.tgz").find { |p| File.basename(p).start_with?(name.delete("@").tr("/", "-")) }
  end
  sh "npm", "install", "--offline", "--ignore-scripts", "--no-audit", "--no-fund", tarball, *deps, chdir: app
  sh "#{tools}/tsc", "--strict", "--noUncheckedIndexedAccess", "--exactOptionalPropertyTypes",
     "--module", "nodenext", "--target", "esnext", "consumer.mts", "extension.mts", chdir: app
  sh "node", "exports.mjs", chdir: app
  sh "node", "consumer.mjs", chdir: app
  sh "#{tools}/vite", "build", chdir: app
  abort "missing browser worker" if Dir.glob("#{app}/dist/assets/worker-*.js").empty?
end
