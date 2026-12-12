/// One catalog entry as the v56 catalog tree stores it: its key and its body
/// (format.md *Catalog*). A body is the v55 entry without the fields its key
/// carries; a table's mutable state is a separate entry.
internal struct CatalogTreeEntry: Equatable, Sendable {
    var key: [UInt8]
    var body: [UInt8]
}

/// One edit of the catalog tree: a put of an entry, or the delete of a key.
internal enum CatalogTreeEdit: Sendable {
    case put(CatalogTreeEntry)
    case delete([UInt8])
    var key: [UInt8] {
        switch self { case .put(let entry): entry.key; case .delete(let key): key }
    }
}

/// The v56 catalog tree (format.md *Catalog*, catalog-tree.md). A table-shaped
/// copy-on-write B+tree whose record key is the entry key as it is and whose
/// one value column is the body (`bytea`, never NULL).
internal enum CatalogTree {
    static let types = [TypeDescriptor(.scalar(.bytea))]
    static let databaseKey: [UInt8] = [0]
    static let groupComposite: UInt8 = 1, groupSequence: UInt8 = 2, groupCollation: UInt8 = 3
    static let groupTable: UInt8 = 4, groupState: UInt8 = 5, groupStatistic: UInt8 = 6, groupView: UInt8 = 7
    static let groupEnum: UInt8 = 8, groupDomain: UInt8 = 9, groupTypeDirectory: UInt8 = 10

    /// `group ‖ name_key`, the name as text-terminated-escape: each 00 is
    /// written 00 FF and the terminator 00 01 follows.
    static func key(_ group: UInt8, _ name: SQLText) -> [UInt8] {
        var output: [UInt8] = [group]
        output.reserveCapacity(name.utf8.count + 3)
        for byte in name.utf8 {
            if byte == 0 { output.append(0); output.append(0xFF) } else { output.append(byte) }
        }
        output.append(0); output.append(1)
        return output
    }

    /// Splits a key into its group, name and suffix; a malformed key is XX001.
    static func split(_ key: [UInt8]) throws -> (group: UInt8, name: SQLText, suffix: [UInt8]) {
        guard let group = key.first else { throw JedError.corruption("empty catalog key") }
        guard group <= 14 else { throw JedError.corruption("unknown catalog entry group") }
        if group == 0 {
            guard key.count == 1 else { throw JedError.corruption("the catalog's database entry has a key longer than its group") }
            return (0, SQLText(validatedUTF8: []), [])
        }
        var raw: [UInt8] = [], index = 1
        while true {
            guard index < key.count else { throw JedError.corruption("unterminated catalog key") }
            let byte = key[index]
            if byte != 0 { raw.append(byte); index += 1; continue }
            guard index + 1 < key.count else { throw JedError.corruption("unterminated catalog key") }
            if key[index + 1] == 1 { index += 2; break }
            guard key[index + 1] == 0xFF else { throw JedError.corruption("malformed catalog key") }
            raw.append(0); index += 2
        }
        let suffix = Array(key[index...])
        guard suffix.count == (group == groupStatistic ? 5 : 0) else {
            throw JedError.corruption("a catalog key's suffix has the wrong length for its group")
        }
        let name: SQLText
        do { name = try SQLText(utf8: raw) } catch { throw JedError.corruption("a catalog entry's name is not valid UTF-8") }
        return (group, name, suffix)
    }

    private static func dropName(_ bytes: [UInt8], at offset: Int) throws -> [UInt8] {
        guard bytes.count >= offset + 2 else { throw JedError.corruption("short catalog entry") }
        let length = Int(bytes[offset]) << 8 | Int(bytes[offset + 1])
        guard bytes.count >= offset + 2 + length else { throw JedError.corruption("short catalog entry") }
        return Array(bytes[(offset + 2 + length)...])
    }

    private static func reference(_ value: PageReference, encrypted: Bool, _ w: inout ByteWriter) throws {
        guard value.tag.count == (encrypted ? 16 : 0), value.index != 0 || value.tag.allSatisfy({ $0 == 0 }) else {
            throw JedError.corruption("invalid catalog root tag")
        }
        w.u32(value.index); w.append(value.tag)
    }

    /// Table state body: root_data_page, row_count, then one index root per
    /// index of the definition in index-name order, with no count.
    static func stateBody(_ table: CatalogTable, encrypted: Bool) throws -> [UInt8] {
        var w = ByteWriter()
        try reference(table.root, encrypted: encrypted, &w); w.i64(table.rowCount)
        for index in table.indexes.sorted(by: { $0.name < $1.name }) { try reference(index.root, encrypted: encrypted, &w) }
        return w.bytes
    }

    /// Every entry of the catalog, in key order, the database entry included.
    static func entries(_ image: CatalogImage, encrypted: Bool) throws -> [CatalogTreeEntry] {
        var output = [CatalogTreeEntry(key: databaseKey, body: [])]
        let directory = try TypeDirectory.build(image)
        for entry in directory.entries {
            var w = ByteWriter(); entry.encode(&w)
            output.append(.init(key: key(groupTypeDirectory, entry.name), body: w.bytes))
        }
        for entry in image.entries() {
            switch entry {
            case .definition(let value):
                output.append(.init(key: key(value.group, value.key), body: value.body))
            case .composite(let value):
                output.append(.init(key: key(groupComposite, value.name), body: try dropName(CatalogCodec.encode(entry, encrypted: encrypted, directory: directory), at: 1)))
            case .sequence(let value):
                output.append(.init(key: key(groupSequence, value.name), body: try dropName(CatalogCodec.encode(entry, encrypted: encrypted, directory: directory), at: 1)))
            case .collation(let value):
                let bytes = try CatalogCodec.encode(entry, encrypted: encrypted, directory: directory)
                output.append(.init(key: key(groupCollation, value.name), body: [bytes[1]] + (try dropName(bytes, at: 2))))
            case .table(let value):
                let bytes = try CatalogCodec.encode(entry, encrypted: encrypted, definition: true, directory: directory)
                output.append(.init(key: key(groupTable, value.name), body: try dropName(bytes, at: 1)))
                output.append(.init(key: key(groupState, value.name), body: try stateBody(value, encrypted: encrypted)))
            case .statistic(let value):
                let bytes = try CatalogCodec.encode(entry, encrypted: encrypted, directory: directory)
                let kind = bytes[1]
                var rest = try dropName(bytes, at: 2)
                var entryKey = key(groupStatistic, value.table)
                entryKey.append(rest[0]); entryKey.append(rest[1]); entryKey.append(kind)
                rest.removeFirst(2)
                if kind == 0 { entryKey.append(0); entryKey.append(0) }
                else { entryKey.append(rest[0]); entryKey.append(rest[1]); rest.removeFirst(2) }
                output.append(.init(key: entryKey, body: rest))
            case .view(let value):
                output.append(.init(key: key(groupView, value.name), body: try dropName(CatalogCodec.encode(entry, encrypted: encrypted, directory: directory), at: 1)))
            case .enumType(let value):
                output.append(.init(key: key(groupEnum, value.name), body: try dropName(CatalogCodec.encode(entry, encrypted: encrypted, directory: directory), at: 1)))
            case .domain(let value):
                output.append(.init(key: key(groupDomain, value.name), body: try dropName(CatalogCodec.encode(entry, encrypted: encrypted, directory: directory), at: 1)))
            }
        }
        output.sort { $0.key.lexicographicallyPrecedes($1.key) }
        return output
    }

    /// The loader's entry stream: each body is given back the fields its key
    /// carries, and each table definition takes its state entry's roots.
    static func decode(_ entries: [CatalogTreeEntry], encrypted: Bool, pageCount: UInt32, capacity: Int) throws -> [CatalogEntry] {
        var output: [CatalogEntry] = [], states: [SQLText: [UInt8]] = [:], database = false
        var tableNames: [SQLText] = []
        func named(_ name: SQLText) -> [UInt8] {
            var w = ByteWriter(); w.u16(UInt16(truncatingIfNeeded: name.utf8.count)); w.append(name.utf8); return w.bytes
        }
        func decodeOne(_ bytes: [UInt8], definition: Bool = false) throws -> CatalogEntry {
            var reader = ByteReader(bytes)
            let value = try CatalogCodec.decode(&reader, encrypted: encrypted, definition: definition, directory: directory)
            guard reader.remaining == 0 else { throw JedError.corruption("catalog entry has trailing bytes") }
            return value
        }
        // The type directory resolves first (format.md *Type directory entry*).
        var directoryEntries: [TypeDirectory.Entry] = []
        for entry in entries where entry.key.first == groupTypeDirectory {
            let (_, name, _) = try split(entry.key)
            var reader = ByteReader(entry.body)
            directoryEntries.append(try TypeDirectory.Entry.decode(name: name, &reader))
            guard reader.remaining == 0 else { throw JedError.corruption("type directory entry has trailing bytes") }
        }
        let directory = TypeDirectory(entries: directoryEntries)
        var previous: [UInt8]?
        for entry in entries {
            if let previous { guard previous.lexicographicallyPrecedes(entry.key) else { throw JedError.corruption("catalog keys out of order") } }
            previous = entry.key
            let (group, name, suffix) = try split(entry.key)
            switch group {
            case 0:
                guard entry.body.isEmpty else { throw JedError.corruption("the catalog's database entry has a body") }
                database = true
            case groupComposite: output.append(try decodeOne([1] + named(name) + entry.body))
            case groupSequence: output.append(try decodeOne([2] + named(name) + entry.body))
            case groupCollation:
                guard let flags = entry.body.first else { throw JedError.corruption("empty collation entry") }
                output.append(try decodeOne([3, flags] + named(name) + entry.body.dropFirst()))
            case groupTable:
                output.append(try decodeOne([0] + named(name) + entry.body, definition: true)); tableNames.append(name)
            case groupState: states[name] = entry.body
            case groupStatistic:
                let kind = suffix[2]
                if kind == 0 { guard suffix[3] == 0, suffix[4] == 0 else { throw JedError.corruption("a statistics summary's item ordinal is not 0") } }
                var bytes: [UInt8] = [4, kind] + named(name) + [suffix[0], suffix[1]]
                if kind != 0 { bytes += [suffix[3], suffix[4]] }
                output.append(try decodeOne(bytes + entry.body))
            case groupView: output.append(try decodeOne([5] + named(name) + entry.body))
            case groupEnum: output.append(try decodeOne([8] + named(name) + entry.body))
            case groupDomain: output.append(try decodeOne([9] + named(name) + entry.body))
            case groupTypeDirectory: break
            case 11...14: output.append(.definition(try CatalogDefinition(group: group, key: name, body: entry.body)))
            default: throw JedError.corruption("unknown catalog entry group")
            }
        }
        guard database else { throw JedError.corruption("the catalog tree has no database entry") }
        var referenced = CatalogImage()
        for entry in output {
            switch entry {
            case .composite(let value): referenced.composites.append(value)
            case .table(let value): referenced.tables.append(value)
            case .domain(let value): referenced.domains.append(value)
            default: break
            }
        }
        guard try TypeDirectory.build(referenced).entries.map(\.name) == directory.entries.map(\.name) else {
            throw JedError.corruption("a type directory entry no reference uses")
        }
        guard Set(states.keys) == Set(tableNames), states.count == tableNames.count else {
            throw JedError.corruption("a table definition and its state entry do not pair")
        }
        let pointer = encrypted ? 20 : 4
        for position in output.indices {
            guard case .table(var table) = output[position] else { continue }
            let body = states[table.name]!
            guard body.count == pointer + 8 + pointer * table.indexes.count else { throw JedError.corruption("a table state entry has the wrong length") }
            var reader = ByteReader(body)
            func readReference() throws -> PageReference {
                let index = try reader.u32(), tag = encrypted ? Array(try reader.take(16)) : []
                guard index != 0 || tag.allSatisfy({ $0 == 0 }) else { throw JedError.corruption("nonzero tag on absent catalog root") }
                return PageReference(index, tag: tag)
            }
            table.root = try readReference(); table.rowCount = try reader.i64()
            guard table.rowCount >= 0, (table.root.index == 0) == (table.rowCount == 0) else {
                throw JedError.corruption("table cardinality disagrees with its root")
            }
            // The definition's index order is ascending name order.
            let order = table.indexes.indices.sorted { table.indexes[$0].name < table.indexes[$1].name }
            for ordinal in order { table.indexes[ordinal].root = try readReference() }
            output[position] = .table(table)
        }
        return output
    }

    /// The edits that take `have` to `want` (both in key order): a delete for
    /// each key `want` lacks, a put for each entry that is new or whose body
    /// differs, and whether they add an entry or lengthen a body.
    static func diff(_ have: [CatalogTreeEntry], _ want: [CatalogTreeEntry]) -> (edits: [CatalogTreeEdit], grew: Bool) {
        var edits: [CatalogTreeEdit] = [], grew = false, i = 0, j = 0
        while i < have.count || j < want.count {
            let order: Int
            if i == have.count { order = 1 }
            else if j == want.count { order = -1 }
            else if have[i].key == want[j].key { order = 0 }
            else { order = have[i].key.lexicographicallyPrecedes(want[j].key) ? -1 : 1 }
            if order < 0 { edits.append(.delete(have[i].key)); i += 1 }
            else if order > 0 { edits.append(.put(want[j])); grew = true; j += 1 }
            else {
                if have[i].body != want[j].body {
                    edits.append(.put(want[j])); if want[j].body.count > have[i].body.count { grew = true }
                }
                i += 1; j += 1
            }
        }
        return (edits, grew)
    }

    static func record(_ entry: CatalogTreeEntry, codec: any PageCodec) throws -> PackedRecord {
        try RecordDisposition.plan(key: entry.key, values: [.value(.bytea(entry.body))], types: types, codec: codec, layout: .index)
    }

    static func apply(_ edits: [CatalogTreeEdit], to tree: inout BPlusTree, codec: any PageCodec) throws {
        for edit in edits {
            switch edit {
            case .put(let entry): _ = try tree.insert(record(entry, codec: codec))
            case .delete(let key): _ = try tree.remove(key)
            }
        }
    }

    /// A from-scratch catalog tree: every entry put in ascending key order
    /// into an empty tree.
    static func build(_ entries: [CatalogTreeEntry], codec: any PageCodec, pool: NodePool?) throws -> BPlusTree {
        var tree = BPlusTree(codec: codec, types: types, pool: pool, layout: .index)
        try apply(entries.map(CatalogTreeEdit.put), to: &tree, codec: codec)
        return tree
    }

    /// The empty catalog of `create`: one leaf holding the database entry.
    static func writeEmpty(allocator: inout PageAllocator, codec: any PageCodec,
                           entropy: KeyEntropy?) throws -> (root: PageReference, pages: [StoredPage]) {
        let tree = try build([CatalogTreeEntry(key: databaseKey, body: [])], codec: codec, pool: nil)
        var pages: [StoredPage] = []
        let root = try tree.writeImage(allocator: &allocator, codec: codec, entropy: entropy) { pages.append($0) }
        return (root, pages)
    }

    static func open(root: PageReference, pageCount: UInt32, pool: NodePool) throws -> BPlusTree {
        guard root.index != 0 else { throw JedError.corruption("the catalog tree has no root") }
        return try BPlusTree.open(root: root, pageCount: pageCount, types: types, pool: pool, layout: .index)
    }

    /// Reads the committed catalog through `pager` (tools and tests): the
    /// loader's entries, the stored entries, and every page of the tree
    /// (nodes and body overflow pages) in ascending order.
    static func read(pager: Pager) throws -> (entries: [CatalogEntry], stored: [CatalogTreeEntry], pages: [UInt32]) {
        let meta = pager.selected.meta, codec = pager.codec, encrypted = codec.reservedBytes != 0
        let pool = try NodePool(pager: pager, cacheBytes: codec.pageSize)
        let tree = try open(root: meta.root, pageCount: meta.pageCount, pool: pool)
        let stored = try scan(tree, pager: pager, pageCount: meta.pageCount)
        var pages: Set<UInt32> = []
        func walk(_ child: TreeChild) throws {
            guard let reference = child.reference else { return }
            pages.insert(reference.index)
            if case .resident(let node) = child, !node.isLeaf { for child in node.children { try walk(child) }; return }
            let leaf = try tree.resolve(child)
            for row in 0..<leaf.entryCount {
                guard let facts = try leaf.record(at: row).cells[0].largeFacts(encrypted: encrypted), var head = facts.external else { continue }
                var remaining = facts.stored
                let slab = codec.capacity - (encrypted ? 16 : 0)
                while remaining > 0 {
                    pages.insert(head.index)
                    let bytes = try pager.readBody(head)
                    remaining -= min(slab, remaining)
                    head = PageReference(try PageEnvelope.readU32(bytes, at: 8), tag: encrypted ? Array(bytes[16..<32]) : [])
                }
            }
        }
        if let root = tree.root { try walk(root) }
        return (try decode(stored, encrypted: encrypted, pageCount: meta.pageCount, capacity: codec.capacity), stored, pages.sorted())
    }

    /// Reads every entry of a catalog tree in key order.
    static func scan(_ tree: BPlusTree, pager: Pager?, pageCount: UInt32? = nil) throws -> [CatalogTreeEntry] {
        var cursor = TreeCursor(tree), output: [CatalogTreeEntry] = []
        while let record = try cursor.next() {
            guard record.cells.count == 1, !record.cells[0].isNull,
                  case .bytea(let body) = try record.materialize(column: 0, type: types[0], pager: pager, pageCount: pageCount) else {
                throw JedError.corruption("malformed catalog tree entry")
            }
            output.append(CatalogTreeEntry(key: record.key, body: body))
        }
        return output
    }
}
