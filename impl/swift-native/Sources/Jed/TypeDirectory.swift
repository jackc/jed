/// Layout-class facts from spec/types/layout_classes.toml (layout-classes.md §3).
internal enum LayoutClass {
    struct Fact: Sendable {
        let id: String
        let code: UInt8
        let host: Bool
    }
    static let facts: [Fact] = TypeRules.rows(GeneratedSpec.layoutClasses, "class").compactMap { row in
        guard case .text(let id) = row["id"], case .integer(let code) = row["code"], case .boolean(let host) = row["host"] else { return nil }
        return Fact(id: id, code: UInt8(code), host: host)
    }
    static func code(_ id: String) -> UInt8? { facts.first { $0.id == id }?.code }
    static func fact(code: UInt8) -> Fact? { facts.first { $0.code == code } }

    /// A preloaded scalar's class: its code and, for `bytes(n)`, the width.
    static func of(_ scalar: ScalarType) -> (code: UInt8, width: UInt8?) {
        guard case .text(let spelling) = TypeRules.scalarFacts[scalar.name]?.metadata["class"] else {
            preconditionFailure("scalars.toml row without a class: \(scalar.name)")
        }
        if spelling.hasPrefix("bytes("), spelling.hasSuffix(")") {
            let width = UInt8(spelling.dropFirst(6).dropLast())!
            return (code("bytes")!, width)
        }
        return (code(spelling)!, nil)
    }
}

/// The per-file type directory (format.md *Type directory entry*, group 10, v74):
/// one entry per scalar type the catalog references, in ascending name order. A
/// type reference names a type by its entry's rank.
internal struct TypeDirectory: Sendable {
    struct Pair: Sendable, Equatable {
        var typmod: Int32
        var classCode: UInt8
        var width: UInt8?
    }
    struct Entry: Sendable, Equatable {
        var name: SQLText
        var component: SQLText
        var version: UInt32
        var classCode: UInt8
        var width: UInt8?
        var flags: UInt8
        var pairs: [Pair] = []

        static func preloaded(_ scalar: ScalarType) -> Entry {
            let (code, width) = LayoutClass.of(scalar)
            let metadata = TypeRules.scalarFacts[scalar.name]?.metadata ?? [:]
            var flags: UInt8 = 0
            if metadata["equality"] == .text("custom") { flags |= 1 }
            if metadata["order"] == .text("custom") { flags |= 2 }
            if metadata["key"] == .text("custom") { flags |= 4 }
            if metadata["equality"] == .text("none") { flags |= 8 }
            if metadata["order"] == .text("none") { flags |= 16 }
            return Entry(name: SQLText(validatedUTF8: Array(scalar.name.utf8)), component: SQLText(validatedUTF8: []),
                         version: 1, classCode: code, width: width, flags: flags)
        }

        static func host(_ type: HostTypeReference) -> Entry {
            // A file whose entry is unavailable keeps it as read (host-types.md §9).
            if var recorded = type.recordedEntry { recorded.pairs = []; return recorded }
            return Entry(name: type.sqlName, component: type.componentID, version: type.version,
                  classCode: type.registeredClass.code, width: type.registeredClass.width, flags: type.directoryFlags)
        }

        func encode(_ w: inout ByteWriter) {
            w.u16(UInt16(component.utf8.count)); w.append(component.utf8); w.u32(version)
            w.u8(classCode); if let width { w.u8(width) }
            w.u8(flags | (pairs.isEmpty ? 0 : 0x20))
            if !pairs.isEmpty {
                w.u16(UInt16(pairs.count))
                for pair in pairs { w.i32(pair.typmod); w.u8(pair.classCode); if let width = pair.width { w.u8(width) } }
            }
        }

        static func decode(name: SQLText, _ r: inout ByteReader) throws -> Entry {
            let component = try r.text(Int(r.u16())), version = try r.u32(), code = try r.u8()
            guard let fact = LayoutClass.fact(code: code) else { throw JedError.corruption("unknown layout class in the type directory") }
            var width: UInt8?
            if fact.id == "bytes" {
                width = try r.u8()
                guard width != 0 else { throw JedError.corruption("a bytes class of width 0") }
            }
            let flags = try r.u8()
            let kind = flags & 0x1F
            guard flags & 0x80 == 0 || (!component.utf8.isEmpty && fact.id == "decimal"), kind == 0 || kind == 0x07 || kind == 0x18,
                  kind == 0 || fact.id == "varbytes" else { throw JedError.corruption("invalid type directory flags") }
            guard flags & 0x40 == 0 || ["int16", "int32", "int64", "bool", "bytes", "varbytes"].contains(fact.id)
            else { throw JedError.corruption("invalid host GiST layout class") }
            var entry = Entry(name: name, component: component, version: version, classCode: code, width: width, flags: flags & ~0x20)
            if flags & 0x20 != 0 {
                guard kind == 0, flags & 0x40 == 0 else { throw JedError.corruption("type directory pairs on a non-class type") }
                let count = Int(try r.u16())
                guard count > 0 else { throw JedError.corruption("an empty type directory pair list") }
                for _ in 0..<count {
                    let typmod = try r.i32(), pairCode = try r.u8()
                    guard let pairFact = LayoutClass.fact(code: pairCode), pairFact.host else { throw JedError.corruption("invalid type directory pair class") }
                    var pairWidth: UInt8?
                    if pairFact.id == "bytes" {
                        pairWidth = try r.u8()
                        guard pairWidth != 0 else { throw JedError.corruption("a bytes class of width 0") }
                    }
                    guard typmod >= 0, entry.pairs.last.map({ $0.typmod < typmod }) ?? true,
                          pairCode != code || pairWidth != width else { throw JedError.corruption("invalid type directory pair") }
                    entry.pairs.append(Pair(typmod: typmod, classCode: pairCode, width: pairWidth))
                }
            }
            if !component.utf8.isEmpty {
                guard fact.host, TypeRules.scalar(named: name) == nil, name.utf8.count <= 63,
                      name.utf8.first.map({ ($0 >= 97 && $0 <= 122) || $0 == 95 }) == true,
                      name.utf8.allSatisfy({ ($0 >= 97 && $0 <= 122) || ($0 >= 48 && $0 <= 57) || $0 == 95 }) else {
                    throw JedError.corruption("invalid host type directory entry")
                }
            }
            return entry
        }
    }

    private(set) var entries: [Entry] = []
    private var ranks: [SQLText: Int] = [:]
    private var resolvedHosts: [SQLText: HostTypeReference] = [:]

    init() {}
    init(entries: [Entry]) {
        self.entries = entries
        for (rank, entry) in entries.enumerated() {
            ranks[entry.name] = rank
            if !entry.component.utf8.isEmpty { resolvedHosts[entry.name] = Self.resolveHost(entry) }
        }
    }

    /// The directory a catalog image needs: every scalar type it references.
    static func build(_ image: CatalogImage) throws -> TypeDirectory {
        var names: Set<ScalarType> = [], hosts: [SQLText: HostTypeReference] = [:], typmods: [SQLText: Set<Int32>] = [:]
        func visit(_ type: CatalogType, typmod: Int32? = nil) {
            switch type {
            case .scalar(let scalar), .range(let scalar): names.insert(scalar)
            case .host(let host):
                hosts[host.sqlName] = host
                if let typmod, typmod >= 0 { typmods[host.sqlName, default: []].insert(typmod) }
            case .array(let element): visit(element, typmod: typmod)
            case .composite, .enumType, .domain: break
            }
        }
        func visit(_ use: CatalogTypeUse) { visit(use.type, typmod: use.hostTypmod) }
        for composite in image.composites { for field in composite.fields { visit(field.type) } }
        func dependencies(_ list: [CatalogHostDependency]) {
            for host in list {
                for case .concrete(let type) in host.arguments + [host.result] { visit(type) }
            }
        }
        for domain in image.domains {
            visit(domain.base)
            for check in domain.checks { dependencies(check.expression.hosts) }
        }
        for table in image.tables {
            for column in table.columns { visit(column.type); dependencies(column.generated?.hosts ?? []) }
            for check in table.checks { dependencies(check.hosts) }
            for index in table.indexes {
                dependencies(index.hosts)
                for type in index.expressionTypes { visit(type) }
            }
        }
        // Pairs record the 7i class rule (format.md *Type directory entry*):
        // one per used typmod whose class is not the entry's.
        let hostEntries = hosts.values.map { host -> Entry in
            var entry = Entry.host(host)
            let used = (typmods[host.sqlName] ?? []).sorted()
            if let recorded = host.recordedEntry {
                entry.pairs = recorded.pairs.filter { used.contains($0.typmod) }
            } else {
                for typmod in used {
                    let use = host.useClass(typmod: typmod)
                    if use != host.registeredClass { entry.pairs.append(Pair(typmod: typmod, classCode: use.code, width: use.width)) }
                }
            }
            return entry
        }
        let sorted = (names.map(Entry.preloaded) + hostEntries).sorted { $0.name < $1.name }
        guard sorted.count <= Int(UInt16.max) else { throw JedError("0A000", "a catalog names more than 65535 scalar types") }
        return TypeDirectory(entries: sorted)
    }

    func rank(_ scalar: ScalarType) throws -> UInt16 { try rank(SQLText(validatedUTF8: Array(scalar.name.utf8))) }
    func rank(_ host: HostTypeReference) throws -> UInt16 {
        // A file whose entry for this name is unavailable keeps its entry as read.
        try rank(host.sqlName)
    }
    func rank(_ name: SQLText) throws -> UInt16 {
        guard let rank = ranks[name] else {
            throw JedError.corruption("a type reference outside the type directory")
        }
        return UInt16(rank)
    }

    /// Resolves an entry to the running jed's preloaded type. A preloaded entry
    /// that does not match is unavailable; for a class a host could not claim
    /// the open fails (format.md *Resolution*).
    func scalar(at index: UInt16) throws -> ScalarType {
        guard case .scalar(let scalar) = try type(at: index) else { throw JedError.corruption("a host type where a built-in type is required") }
        return scalar
    }
    /// Resolves an entry: a preloaded type, or a host type against the
    /// handle's registry once (host-types.md §9). An unregistered or changed
    /// host type resolves to an unavailable reference, so only its uses fail.
    func type(at index: UInt16) throws -> CatalogType {
        guard Int(index) < entries.count else { throw JedError.corruption("a type reference past the type directory") }
        let entry = entries[Int(index)]
        if !entry.component.utf8.isEmpty {
            if let resolved = resolvedHosts[entry.name] { return .host(resolved) }
            return .host(Self.resolveHost(entry))
        }
        guard entry.component.utf8.isEmpty, let scalar = TypeRules.scalar(named: entry.name), scalar.name == entry.name.description else {
            throw JedError("XX002", "type \(entry.name) is not available")
        }
        guard Entry.preloaded(scalar) == entry else { throw JedError("XX002", "type \(entry.name) is not available") }
        return .scalar(scalar)
    }

    static func resolveHost(_ entry: Entry) -> HostTypeReference {
        let name = entry.name.description
        let recorded = HostLayoutClass.decode(code: entry.classCode, width: entry.width) ?? .varbytes
        func placeholder(_ reason: String) -> HostTypeReference {
            let reference = HostTypeReference(placeholder: name, layoutClass: recorded, unavailable: reason, ownGist: entry.flags & 0x40 != 0)
            reference.recordedEntry = entry
            reference.recordedPairs = entry.pairs.compactMap { pair in
                HostLayoutClass.decode(code: pair.classCode, width: pair.width).map { (pair.typmod, $0) }
            }
            return reference
        }
        guard let registered = HostScope.type(entry.name) else {
            return placeholder("not registered")
        }
        if registered.componentID != entry.component || registered.version != entry.version {
            return placeholder("registered with a different component or version")
        }
        if registered.layoutClass.code != entry.classCode || registered.layoutClass.width != entry.width
            || registered.directoryFlags != entry.flags
            || entry.pairs.contains(where: { pair in
                let use = registered.useClass(typmod: pair.typmod)
                return use.code != pair.classCode || use.width != pair.width
            }) {
            return placeholder("registered with a different layout")
        }
        return registered
    }
}

/// Typmod packing (format.md *Type reference*, *Typmods*).
extension CatalogTypeUse {
    /// The scalar a typmod applies to: the type itself or an array's element.
    private var typmodScalar: CatalogType? {
        switch type {
        case .scalar: type
        case .array(.scalar(let scalar)): .scalar(scalar)
        default: nil
        }
    }
    var packedTypmod: Int32 {
        switch typmodScalar {
        case .scalar(.text), .scalar(.bpchar): return textLimit.map { Int32($0) } ?? -1
        case .scalar(.decimal):
            guard let decimal else { return -1 }
            return Int32(decimal.precision) << 16 | Int32(UInt16(bitPattern: Int16(decimal.scale)))
        case .scalar(.timestamp), .scalar(.timestamptz), .scalar(.time):
            return temporal?.precision.map { Int32($0) } ?? -1
        case .scalar(.interval):
            guard let temporal else { return -1 }
            return Int32(temporal.fields) << 16 | Int32(temporal.precision.map { UInt16($0) } ?? 0xFFFF)
        default: return -1
        }
    }

    mutating func unpackTypmod(_ typmod: Int32) throws {
        guard typmod != -1 else { return }
        guard typmod >= 0 else { throw JedError.corruption("a typmod below -1") }
        switch typmodScalar {
        case .scalar(.text), .scalar(.bpchar):
            guard typmod >= 1, typmod <= 10_485_760 else { throw JedError.corruption("invalid varchar limit") }
            textLimit = Int(typmod)
        case .scalar(.decimal):
            let precision = Int(typmod >> 16), scale = Int(Int16(bitPattern: UInt16(truncatingIfNeeded: typmod)))
            do { decimal = try DecimalTypmod(precision: precision, scale: scale) }
            catch { throw JedError.corruption("invalid decimal typmod") }
        case .scalar(.timestamp), .scalar(.timestamptz), .scalar(.time):
            guard typmod <= 6 else { throw JedError.corruption("invalid timestamp precision") }
            temporal = try TemporalTypmod(precision: UInt8(typmod))
        case .scalar(.interval):
            let fields = UInt8(clamping: typmod >> 16), raw = UInt16(truncatingIfNeeded: typmod)
            guard typmod >> 16 <= 13, raw == 0xFFFF || raw <= 6,
                  raw == 0xFFFF || fields == 0 || DateTimeUnits.leastField(fields) == "second",
                  fields != 0 || raw != 0xFFFF else { throw JedError.corruption("invalid interval typmod") }
            temporal = try TemporalTypmod(fields: fields, precision: raw == 0xFFFF ? nil : UInt8(raw))
        default: throw JedError.corruption("a typmod on a type that takes none")
        }
    }
}
