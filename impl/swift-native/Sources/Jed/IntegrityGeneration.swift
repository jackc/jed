internal extension IntegrityChecker {
    func checkGeneration() throws {
        guard let slots = generation.metaSlots else { return }
        let selected = generation.selected
        let slot = slots.firstIndex(of: selected.bytes).map(UInt32.init)
        if slot == nil { try add("meta_invalid", page: selected.slot) }
        var last: UInt32 = slot ?? selected.slot
        do {
            let validated = try MetaRecovery.validateManifest(meta, bytes: selected.bytes) { index in
                try self.poll(); last = index; return try self.pager.readStored(index)
            }
            protected = Set(validated.entries.map(\.pageIndex)).union(validated.chain)
        } catch let error as JedError where error.code == "XX001" {
            try add("manifest_page_mismatch", page: last, error.message)
        }
        // The selected key-block copy on the device must be the one this
        // owner holds: a copy altered at rest only the next open would meet.
        if meta.encrypted, let held = pager.selectedKeyBlock {
            let (page2, page3) = try pager.readKeyBlockPages()
            if let selection = try? KeyBlock.select(page2: page2, page3: page3, pageSize: meta.pageSize) {
                if selection.block != held { try add("key_block_mismatch", page: selection.selectedPage, "the selected key-block copy is not the held copy") }
            } else { try add("key_block_mismatch", page: 2, "no key-block copy can be selected") }
        }
    }
    /// The catalog tree (format v56): every node and body overflow page is
    /// read from the device and verified, every entry decodes, and the stored
    /// entries equal the encoding of the snapshot's catalog.
    func checkCatalog() throws {
        var last = meta.root.index, stored: [CatalogTreeEntry] = []
        let type = CatalogTree.types[0]
        do {
            func read(_ reference: PageReference) throws -> [UInt8] {
                last = reference.index; try poll()
                guard reference.index >= meta.firstBodyPage, reference.index < meta.pageCount, !marked(reference.index) else {
                    throw JedError.corruption("catalog page repeated or out of range")
                }
                mark(reference.index)
                return try body(reference, cached: false)
            }
            func visit(_ reference: PageReference, depth: Int) throws {
                guard depth < 256 else { throw JedError.corruption("catalog tree nesting exceeds limit") }
                let bytes = try read(reference)
                if bytes[0] == 2 {
                    let leaf = try PackedLeaf(bytes: bytes, types: CatalogTree.types, codec: codec, layout: .index)
                    for row in 0..<leaf.count {
                        let cell = leaf.cell(row: row, column: 0)
                        guard !cell.isNull else { throw JedError.corruption("malformed catalog tree entry") }
                        let value: SQLValue
                        if let facts = try cell.largeFacts(encrypted: meta.encrypted), let head = facts.external {
                            let content = try OverflowChain.read(head, length: facts.stored, pageCount: meta.pageCount, codec: codec, read: read)
                            let raw = facts.compressed ? try LZ4.decompress(content, rawLength: facts.raw) : content
                            value = try ValueCodec.decodeRawBody(raw, type: type)
                        } else { value = try cell.materialize(type: type) }
                        guard case .bytea(let body) = value else { throw JedError.corruption("malformed catalog tree entry") }
                        stored.append(CatalogTreeEntry(key: Array(leaf.key(at: row)), body: body))
                    }
                } else if bytes[0] == 3 {
                    let interior = try IntegrityInterior(bytes, encrypted: meta.encrypted)
                    for child in try PageRemap.resolve(interior.children, parent: reference.index, entries: meta.remaps) {
                        try visit(child, depth: depth + 1)
                    }
                } else { throw JedError.corruption("catalog tree page has the wrong type") }
            }
            try visit(meta.root, depth: 1)
            let decoded = try CatalogTree.decode(stored, encrypted: meta.encrypted, pageCount: meta.pageCount, capacity: codec.capacity)
            for entry in decoded {
                if case .table(let table) = entry {
                    for index in table.indexes where index.kind == 2 { gistRoots[index.name] = index.root }
                }
            }
        } catch let error as JedError where error.code == "XX001" {
            damaged = true
            try add("catalog_page_corrupt", page: last, error.message); return
        }
        do {
            let expected = try CatalogTree.entries(snapshot.catalog, encrypted: meta.encrypted)
            if expected != stored { try add("catalog_mismatch", page: meta.root.index) }
        } catch let error as JedError where error.code == "XX001" {
            try add("catalog_mismatch", page: meta.root.index, error.message)
        }
    }
    func checkFreeList() throws {
        var entries: [UInt32] = []
        if generation.memory { entries = generation.freePages }
        else {
            var current = meta.freeList, chain: Set<UInt32> = []
            let start = meta.encrypted ? 32 : 16
            while current.index != 0 {
                try poll()
                guard current.index >= meta.firstBodyPage, current.index < meta.pageCount,
                      chain.insert(current.index).inserted else {
                    try add("free_list_corrupt", page: current.index); break
                }
                if marked(current.index) { try add("free_page_live", page: current.index) }
                do {
                    let bytes = try body(current, cached: false)
                    guard bytes[0] == 7 else { throw JedError.corruption("wrong free-list page type") }
                    let count = Int(try PageEnvelope.readU32(bytes, at: 4))
                    guard count <= (bytes.count - start) / 4 else { throw JedError.corruption("invalid free-list extent") }
                    var reader = ByteReader(bytes[start...])
                    for _ in 0..<count { entries.append(try reader.u32()) }
                    let next = try PageEnvelope.readU32(bytes, at: 8), tag = meta.encrypted ? Array(bytes[16..<32]) : []
                    guard next != 0 || tag.allSatisfy({ $0 == 0 }) else { throw JedError.corruption("invalid free-list terminator") }
                    report.pages += 1
                    current = PageReference(next, tag: tag)
                } catch let error as JedError where error.code == "XX001" {
                    try add("free_list_corrupt", page: current.index, error.message); break
                }
            }
        }
        var seen = [UInt8](repeating: 0, count: reached.count)
        for page in entries {
            try poll()
            if page < meta.firstBodyPage || page >= meta.pageCount { try add("free_page_out_of_range", page: page); continue }
            let slot = Int(page / 8), bit: UInt8 = 1 << (page % 8)
            if seen[slot] & bit != 0 { try add("free_page_duplicate", page: page) }
            else if marked(page) { try add("free_page_live", page: page) }
            else if protected.contains(page) { try add("free_page_manifest_dependency", page: page) }
            seen[slot] |= bit
        }
    }
}
