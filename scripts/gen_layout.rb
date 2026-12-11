#!/usr/bin/env ruby
# frozen_string_literal: true

# Codegen "middle path" (CLAUDE.md §5): generate the per-language layout-class tables from
# spec/types/layout_classes.toml (the closed class set and each class's properties) and the
# `class` / `equality` / `order` / `key` / `category` / `preferred` fields of
# spec/types/scalars.toml (each built-in type's class, its own rules, and PostgreSQL's category
# pair, host-types.md §2.4). DATA only: the code that answers a layout question by reading these
# properties — the leaf region shape, key elision, key width, lanes — is hand-written per core and
# consumes the table by class (§5 forbids codegenning the storage layer or the executor). Each core
# maps its own hand-written scalar enum onto the rows by canonical id. Build-time only.
#
#   ruby scripts/gen_layout.rb            # (re)write the generated files
#   ruby scripts/gen_layout.rb --check    # fail if any checked-in file is stale
#
# The reasoning lives in spec/design/layout-classes.md §3 and spec/design/codegen.md.

require "bundler/setup"
require "toml-rb"

REPO = File.expand_path("..", __dir__)
CLASSES = File.join(REPO, "spec", "types", "layout_classes.toml")
SCALARS = File.join(REPO, "spec", "types", "scalars.toml")

TARGETS = [
  ["impl/rust/src/layout_gen.rs", :rust_file],
  ["impl/go/layout_gen.go",       :go_file],
  ["impl/ts/src/layout_gen.ts",   :ts_file],
].freeze

# Width sentinels shared by every core: a positive width is a constant byte count.
WIDTH_VARIABLE = 0
WIDTH_PARAM = -1
WIDTH_TYPMOD = -2

KEY_FORMS = %w[body canonical span decimal terminated jsonb].freeze
TYPE_RULES = %w[class custom none].freeze

def fail!(msg)
  warn "FAIL: #{msg}"
  exit 1
end

def width(v, field, id)
  case v
  when Integer
    fail!("#{CLASSES}: class #{id}: #{field} must be positive") unless v.positive?
    v
  when "variable" then WIDTH_VARIABLE
  when "param" then WIDTH_PARAM
  when "typmod" then WIDTH_TYPMOD
  else fail!("#{CLASSES}: class #{id}: bad #{field} #{v.inspect}")
  end
end

def bool_field(c, f)
  v = c.fetch(f) { fail!("#{CLASSES}: class #{c['id']}: missing #{f}") }
  fail!("#{CLASSES}: class #{c['id']}: #{f} must be a boolean") unless [true, false].include?(v)
  v
end

# A class's descriptor byte (format.md type code 25): 0..255, unique.
def code_field(c, id)
  v = c.fetch("code") { fail!("#{CLASSES}: class #{id}: missing code") }
  fail!("#{CLASSES}: class #{id}: code must be 0..255") unless v.is_a?(Integer) && v.between?(0, 255)
  v
end

# The cores that let a host claim a class so far (layout_classes.toml `host_cores`, default every
# core), while a step lands Go first and Rust and TypeScript follow; a core not listed generates
# host = false. The port deletes the field.
CORES = %w[go rust ts].freeze

def host_cores_field(c, id)
  v = c.fetch("host_cores", CORES)
  fail!("#{CLASSES}: class #{id}: host_cores must list cores") unless v.is_a?(Array) && (v - CORES).empty?
  v
end

# The class's host flag as core generates it.
def host_in(c, core) = c[:host] && c[:host_cores].include?(core)

def classes
  @classes ||= begin
    cs = TomlRB.load_file(CLASSES).fetch("class")
    ids = cs.map { |c| c.fetch("id") }
    fail!("#{CLASSES}: duplicate class id") unless ids.uniq.size == ids.size
    codes = cs.map { |c| c["code"] }
    fail!("#{CLASSES}: duplicate class code") unless codes.uniq.size == codes.size
    cs.map do |c|
      id = c["id"]
      fail!("#{CLASSES}: class id #{id.inspect} must be lowercase") unless id.match?(/\A[a-z][a-z0-9]*\z/)
      key = c.fetch("key")
      fail!("#{CLASSES}: class #{id}: bad key #{key.inspect}") unless KEY_FORMS.include?(key)
      %w[equality order].each do |f|
        fail!("#{CLASSES}: class #{id}: bad #{f}") unless %w[bytes value].include?(c.fetch(f))
      end
      body = width(c.fetch("body_width"), "body_width", id)
      keyw = width(c.fetch("key_width"), "key_width", id)
      fail!("#{CLASSES}: class #{id}: key_width cannot be typmod") if keyw == WIDTH_TYPMOD
      if key == "body" && body != keyw
        fail!("#{CLASSES}: class #{id}: a body key needs key_width == body_width")
      end
      {
        id: id, body: body, key_body: key == "body", key_width: keyw,
        eq_bytes: c["equality"] == "bytes", ord_bytes: c["order"] == "bytes",
        integer: bool_field(c, "integer"), numeric: bool_field(c, "numeric"), string: bool_field(c, "string"),
        code: code_field(c, id), host: bool_field(c, "host"), host_cores: host_cores_field(c, id),
      }
    end
  end
end

# Each built-in scalar's class row: id, class, parameter, and the type's own rules (§4).
def scalars
  @scalars ||= begin
    by_id = classes.to_h { |c| [c[:id], c] }
    TomlRB.load_file(SCALARS).fetch("type").map do |t|
      id = t.fetch("id")
      spec = t.fetch("class") { fail!("#{SCALARS}: type #{id}: missing class") }
      m = spec.match(/\A([a-z][a-z0-9]*)(?:\((\d+)\))?\z/) or fail!("#{SCALARS}: type #{id}: bad class #{spec.inspect}")
      cls = by_id[m[1]] or fail!("#{SCALARS}: type #{id}: unknown class #{m[1]}")
      param = m[2]&.to_i || 0
      if cls[:body] == WIDTH_PARAM
        fail!("#{SCALARS}: type #{id}: class #{m[1]} needs a parameter 1..255") unless param.between?(1, 255)
      elsif m[2]
        fail!("#{SCALARS}: type #{id}: class #{m[1]} takes no parameter")
      end
      rules = %w[equality order key].to_h do |f|
        v = t.fetch(f, "class")
        allowed = f == "key" ? %w[class custom] : TYPE_RULES
        fail!("#{SCALARS}: type #{id}: bad #{f} #{v.inspect}") unless allowed.include?(v)
        [f, TYPE_RULES.index(v)]
      end
      cat = t.fetch("category") { fail!("#{SCALARS}: type #{id}: missing category") }
      unless cat.is_a?(String) && cat.bytesize == 1 && cat.ord.between?(0x20, 0x7E)
        fail!("#{SCALARS}: type #{id}: category must be one printable ASCII character, got #{cat.inspect}")
      end
      pref = t.fetch("preferred") { fail!("#{SCALARS}: type #{id}: missing preferred") }
      fail!("#{SCALARS}: type #{id}: preferred must be a boolean") unless [true, false].include?(pref)
      role = t.fetch("role") { fail!("#{SCALARS}: type #{id}: missing role") }
      fail!("#{SCALARS}: type #{id}: role must be a boolean") unless [true, false].include?(role)
      { id: id, cls: m[1], param: param, eq: rules["equality"], ord: rules["order"], key: rules["key"],
        category: cat, preferred: pref, family: t.fetch("family"), role: role, aliases: t.fetch("aliases", []) }
    end
  end
end

# A Go row's aliases field (", aliases: []string{…}"), empty for a type with none.
def go_aliases(aliases)
  return "" if aliases.empty?
  ", aliases: []string{#{aliases.map { |x| "\"#{x}\"" }.join(", ")}}"
end

# A category character as a char literal body (', \ and " escaped; the same in all three languages).
def char_lit(c) = %w[' \\ "].include?(c) ? "\\#{c}" : c

def pascal(id) = id.split("_").map(&:capitalize).join

HEADER = <<~TXT
  Layout classes (spec/types/layout_classes.toml) and each built-in scalar's class
  (spec/types/scalars.toml), CLAUDE.md §5's codegen middle path. DATA only: the code that answers
  a layout question from these properties is hand-written (spec/design/layout-classes.md §3).
  Regenerate with `mise run codegen`; `mise run verify` fails if this file is stale.
TXT

def indent(text, n) = text.lines.map { |l| l.strip.empty? ? l : (" " * n) + l }.join

def comment(prefix) = HEADER.lines.map { |l| "#{prefix} #{l}".rstrip + "\n" }.join

def rust_file
  variants = classes.map { |c| "    #{pascal(c[:id])}," }.join("\n")
  infos = classes.map do |c|
    <<~RS.chomp
          LayoutClassInfo {
              class: LayoutClass::#{pascal(c[:id])},
              name: "#{c[:id]}",
              body_width: #{c[:body]},
              key_is_body: #{c[:key_body]},
              key_width: #{c[:key_width]},
              equality_bytes: #{c[:eq_bytes]},
              order_bytes: #{c[:ord_bytes]},
              integer: #{c[:integer]},
              numeric: #{c[:numeric]},
              string: #{c[:string]},
              code: #{c[:code]},
              host: #{host_in(c, 'rust')},
          },
    RS
  end.map { |t| indent(t, 4) }.join("\n")
  rows = scalars.map do |s|
    <<~RS.chomp
          ScalarLayoutRow {
              id: "#{s[:id]}",
              class: LayoutClass::#{pascal(s[:cls])},
              param: #{s[:param]},
              equality: #{s[:eq]},
              order: #{s[:ord]},
              key: #{s[:key]},
              category: b'#{char_lit(s[:category])}',
              preferred: #{s[:preferred]},
              family: "#{s[:family]}",
              role: #{s[:role]},
              aliases: &[#{s[:aliases].map { |x| "\"#{x}\"" }.join(", ")}],
          },
    RS
  end.map { |t| indent(t, 4) }.join("\n")
  <<~RS
    // @generated by scripts/gen_layout.rb — DO NOT EDIT.
    //
    #{comment('//').chomp}

    /// A layout class (spec/design/layout-classes.md §3). The set is closed.
    #[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
    pub enum LayoutClass {
    #{variants}
    }

    /// A width the class does not fix: the value is variable-width.
    pub const WIDTH_VARIABLE: i32 = #{WIDTH_VARIABLE};
    /// The width is the class parameter (`bytes(n)`).
    pub const WIDTH_PARAM: i32 = #{WIDTH_PARAM};
    /// The width follows the column's typmod (a decimal slot), else variable.
    pub const WIDTH_TYPMOD: i32 = #{WIDTH_TYPMOD};

    /// A type rule (layout-classes.md §4): the class's own, the type's own, or none.
    pub const RULE_CLASS: u8 = 0;
    pub const RULE_CUSTOM: u8 = 1;
    pub const RULE_NONE: u8 = 2;

    /// One class's properties (spec/types/layout_classes.toml).
    pub struct LayoutClassInfo {
        pub class: LayoutClass,
        pub name: &'static str,
        pub body_width: i32,
        pub key_is_body: bool,
        pub key_width: i32,
        pub equality_bytes: bool,
        pub order_bytes: bool,
        pub integer: bool,
        pub numeric: bool,
        pub string: bool,
        /// The class's byte in a host type's descriptor (format.md, type code 25).
        pub code: u8,
        /// A host type may claim the class.
        pub host: bool,
    }

    /// Every class, in declaration order (index = the enum's discriminant).
    pub const LAYOUT_CLASSES: &[LayoutClassInfo] = &[
    #{infos}
    ];

    /// A built-in scalar's class, its parameter (0 when none), and its own rules.
    pub struct ScalarLayoutRow {
        pub id: &'static str,
        pub class: LayoutClass,
        pub param: u8,
        pub equality: u8,
        pub order: u8,
        pub key: u8,
        /// PostgreSQL's typcategory (host-types.md §2.4).
        pub category: u8,
        /// PostgreSQL's typispreferred.
        pub preferred: bool,
        /// The catalog family the type's built-in rows name (scalars.toml family).
        pub family: &'static str,
        /// A role type (builtin-registration.md D6): registered first, bound by role.
        pub role: bool,
        /// The type's other SQL spellings (scalars.toml aliases), which name it as its id does where
        /// its type name resolves to its registered entry (builtin-registration.md §3.6 item 5).
        pub aliases: &'static [&'static str],
    }

    /// Every built-in scalar, in scalars.toml order.
    pub const SCALAR_LAYOUTS: &[ScalarLayoutRow] = &[
    #{rows}
    ];
  RS
end

def go_file
  consts = classes.each_with_index.map do |c, i|
    i.zero? ? "\tlayout#{pascal(c[:id])} layoutClass = iota" : "\tlayout#{pascal(c[:id])}"
  end.join("\n")
  infos = classes.map do |c|
    "\t{class: layout#{pascal(c[:id])}, name: \"#{c[:id]}\", bodyWidth: #{c[:body]}, keyIsBody: #{c[:key_body]}, " \
      "keyWidth: #{c[:key_width]}, equalityBytes: #{c[:eq_bytes]}, orderBytes: #{c[:ord_bytes]}, " \
      "integer: #{c[:integer]}, numeric: #{c[:numeric]}, stringClass: #{c[:string]}, code: #{c[:code]}, host: #{host_in(c, 'go')}},"
  end.join("\n")
  rows = scalars.map do |s|
    "\t{id: \"#{s[:id]}\", class: layout#{pascal(s[:cls])}, param: #{s[:param]}, equality: #{s[:eq]}, " \
      "order: #{s[:ord]}, key: #{s[:key]}, category: '#{char_lit(s[:category])}', preferred: #{s[:preferred]}, " \
      "family: \"#{s[:family]}\", role: #{s[:role]}#{go_aliases(s[:aliases])}},"
  end.join("\n")
  <<~GO
    // Code generated by scripts/gen_layout.rb. DO NOT EDIT.
    //
    #{comment('//').chomp}

    package jed

    // layoutClass is a layout class (spec/design/layout-classes.md §3). The set is closed.
    type layoutClass uint8

    const (
    #{consts}
    )

    // Width sentinels: a positive width is a constant byte count.
    const (
    	widthVariable = #{WIDTH_VARIABLE}  // variable-width
    	widthParam    = #{WIDTH_PARAM} // the class parameter (bytes(n))
    	widthTypmod   = #{WIDTH_TYPMOD} // the column's typmod (a decimal slot), else variable
    )

    // Type rules (layout-classes.md §4): the class's own, the type's own, or none.
    const (
    	ruleClass  uint8 = 0
    	ruleCustom uint8 = 1
    	ruleNone   uint8 = 2
    )

    // layoutClassInfo is one class's properties (spec/types/layout_classes.toml).
    type layoutClassInfo struct {
    	class         layoutClass
    	name          string
    	bodyWidth     int
    	keyIsBody     bool
    	keyWidth      int
    	equalityBytes bool
    	orderBytes    bool
    	integer       bool
    	numeric       bool
    	stringClass   bool
    	// code is the class's byte in a host type's descriptor (format.md, type code 25).
    	code uint8
    	// host reports a class a host type may claim.
    	host bool
    }

    // layoutClasses is every class, indexed by layoutClass.
    var layoutClasses = [...]layoutClassInfo{
    #{infos}
    }

    // scalarLayoutRow is a built-in scalar's class, its parameter (0 when none), and its own rules.
    type scalarLayoutRow struct {
    	id       string
    	class    layoutClass
    	param    uint8
    	equality uint8
    	order    uint8
    	key      uint8
    	// category is PostgreSQL's typcategory (host-types.md §2.4).
    	category byte
    	// preferred is PostgreSQL's typispreferred.
    	preferred bool
    	// family is the catalog family the type's built-in rows name (scalars.toml family).
    	family string
    	// role marks a role type (builtin-registration.md D6): registered first, bound by role.
    	role bool
    	// aliases are the type's other SQL spellings (scalars.toml aliases), which name it as its id
    	// does where its type name resolves to its registered entry (builtin-registration.md §3.6
    	// item 5).
    	aliases []string
    }

    // scalarLayouts is every built-in scalar, in scalars.toml order.
    var scalarLayouts = [...]scalarLayoutRow{
    #{rows}
    }
  GO
end

def ts_file
  names = classes.map { |c| "\n  | \"#{c[:id]}\"" }.join
  infos = classes.map do |c|
    <<~TS.chomp
        {
          name: "#{c[:id]}",
          bodyWidth: #{c[:body]},
          keyIsBody: #{c[:key_body]},
          keyWidth: #{c[:key_width]},
          equalityBytes: #{c[:eq_bytes]},
          orderBytes: #{c[:ord_bytes]},
          integer: #{c[:integer]},
          numeric: #{c[:numeric]},
          string: #{c[:string]},
          code: #{c[:code]},
          host: #{host_in(c, 'ts')},
        },
    TS
  end.map { |t| indent(t, 2) }.join("\n")
  # One property per line: biome keeps an object expanded once its first property is on its own
  # line, and a row no longer fits its line width.
  rows = scalars.map do |s|
    "  {\n    id: \"#{s[:id]}\",\n    class: \"#{s[:cls]}\",\n    param: #{s[:param]},\n    equality: #{s[:eq]},\n" \
      "    order: #{s[:ord]},\n    key: #{s[:key]},\n    category: \"#{char_lit(s[:category])}\",\n" \
      "    preferred: #{s[:preferred]},\n    family: \"#{s[:family]}\",\n    role: #{s[:role]},\n" \
      "    aliases: [#{s[:aliases].map { |x| "\"#{x}\"" }.join(", ")}],\n  },"
  end.join("\n")
  <<~TS
    // @generated by scripts/gen_layout.rb — DO NOT EDIT.
    //
    #{comment('//').chomp}

    // A layout class (spec/design/layout-classes.md §3). The set is closed.
    export type LayoutClass =#{names};

    // Width sentinels: a positive width is a constant byte count.
    export const WIDTH_VARIABLE = #{WIDTH_VARIABLE};
    export const WIDTH_PARAM = #{WIDTH_PARAM};
    export const WIDTH_TYPMOD = #{WIDTH_TYPMOD};

    // Type rules (layout-classes.md §4): the class's own, the type's own, or none.
    export const RULE_CLASS = 0;
    export const RULE_CUSTOM = 1;
    export const RULE_NONE = 2;

    // One class's properties (spec/types/layout_classes.toml).
    export interface LayoutClassInfo {
      name: LayoutClass;
      bodyWidth: number;
      keyIsBody: boolean;
      keyWidth: number;
      equalityBytes: boolean;
      orderBytes: boolean;
      integer: boolean;
      numeric: boolean;
      string: boolean;
      // The class's byte in a host type's descriptor (format.md, type code 25).
      code: number;
      // A host type may claim the class.
      host: boolean;
    }

    // Every class, in declaration order.
    export const LAYOUT_CLASSES: readonly LayoutClassInfo[] = [
    #{infos}
    ];

    // A built-in scalar's class, its parameter (0 when none), and its own rules.
    export interface ScalarLayoutRow {
      id: string;
      class: LayoutClass;
      param: number;
      equality: number;
      order: number;
      key: number;
      // PostgreSQL's typcategory (host-types.md §2.4).
      category: string;
      // PostgreSQL's typispreferred.
      preferred: boolean;
      // The catalog family the type's built-in rows name (scalars.toml family).
      family: string;
      // A role type (builtin-registration.md D6): registered first, bound by role.
      role: boolean;
      // The type's other SQL spellings (scalars.toml aliases), which name it as its id does where its
      // type name resolves to its registered entry (builtin-registration.md §3.6 item 5).
      aliases: readonly string[];
    }

    // Every built-in scalar, in scalars.toml order.
    export const SCALAR_LAYOUTS: readonly ScalarLayoutRow[] = [
    #{rows}
    ];
  TS
end

def main
  check = ARGV.include?("--check")
  stale = []
  TARGETS.each do |rel, builder|
    path = File.join(REPO, rel)
    content = send(builder)
    if check
      current = File.exist?(path) ? File.read(path) : nil
      stale << rel unless current == content
    else
      File.write(path, content)
      puts "wrote #{rel}"
    end
  end
  return if stale.empty?

  fail!("stale generated layout files (run `mise run codegen`): #{stale.join(', ')}")
end

main
