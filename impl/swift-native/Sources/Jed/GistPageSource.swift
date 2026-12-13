/// A reference into the generation pinned by a snapshot. A probe reads only
/// matching branches. Allocation accounting walks references independently
/// of SQL, without decoding leaf entries or invoking host operators.
internal struct GistPageSource: Sendable {
    let root: PageReference
    let pageCount: UInt32
    let pager: Pager

    private func check(_ page: PageReference, depth: Int, visited: inout Set<UInt32>) throws -> [UInt8] {
        guard depth <= GistTree.maximumDepth, page.index >= pager.codec.firstBodyPage,
              page.index < pageCount, visited.insert(page.index).inserted else {
            throw JedError.corruption("invalid or repeated GiST page")
        }
        let bytes = try pager.readBody(page)
        guard bytes.count == pager.codec.pageSize - pager.codec.reservedBytes else {
            throw JedError.corruption("invalid GiST page length")
        }
        try PageEnvelope.validateHeader(bytes, encrypted: pager.codec.reservedBytes != 0)
        guard bytes[0] == 5 || bytes[0] == 6,
              try PageEnvelope.readU32(bytes, at: 12) == PageEnvelope.checksum(bytes, at: 12) else {
            throw JedError.corruption("invalid GiST page header or checksum")
        }
        return bytes
    }

    func node(ops: [GistOpclass], bound: [GistBound], depth: Int, visited: inout Set<UInt32>) throws -> GistNode {
        let bytes = try check(root, depth: depth, visited: &visited)
        let leaf = bytes[0] == 5, count = Int(try PageEnvelope.readU32(bytes, at: 4))
        guard (1...GistTree.fanout).contains(count) else { throw JedError.corruption("invalid GiST fanout") }
        var reader = ByteReader(bytes[16...]), entries: [GistEntry] = [], children: [GistNode] = []
        for _ in 0..<count {
            let length = Int(try reader.u16())
            var tuple = ByteReader(try reader.take(length))
            let bound = try GistTuple.decode(&tuple, ops: ops, leaf: leaf)
            try tuple.requireEnd()
            if leaf {
                let size = Int(try reader.u16())
                guard size > 0 else { throw JedError.corruption("empty GiST storage key") }
                entries.append(GistEntry(bound: bound, storageKey: Array(try reader.take(size))))
            } else {
                let reference = PageReference(try reader.u32(), tag: Array(try reader.take(pager.codec.reservedBytes == 0 ? 0 : 16)))
                guard reference.index >= pager.codec.firstBodyPage, reference.index < pageCount else {
                    throw JedError.corruption("invalid GiST child reference")
                }
                children.append(GistNode(reference: GistPageSource(root: reference, pageCount: pageCount, pager: pager), bound: bound))
            }
        }
        guard try reader.take(reader.remaining).allSatisfy({ $0 == 0 }) else { throw JedError.corruption("invalid GiST padding") }
        return GistNode(loaded: entries, children: children, bound: bound, source: self)
    }

}

extension DomainSnapshot {
    /// With a retained set, this is a retirement walk and stops *before*
    /// reading a retained subtree. A full walk is reserved for reachability,
    /// where the reader can see both staged and already committed pages.
    func gistPages(skipping retained: Set<UInt32> = [], pageCount: UInt32,
                   read: (PageReference) throws -> [UInt8]) throws -> Set<UInt32> {
        var seen: Set<UInt32> = []
        let codec = pool.codec, tagLength = codec.reservedBytes == 0 ? 0 : 16
        func visit(_ reference: PageReference, depth: Int) throws {
            if retained.contains(reference.index) { return }
            guard depth <= GistTree.maximumDepth, reference.index >= codec.firstBodyPage, reference.index < pageCount,
                  seen.insert(reference.index).inserted else { throw JedError.corruption("invalid or shared GiST page") }
            let bytes = try read(reference)
            try PageEnvelope.validateHeader(bytes, encrypted: tagLength != 0)
            guard bytes[0] == 5 || bytes[0] == 6,
                  try PageEnvelope.readU32(bytes, at: 12) == PageEnvelope.checksum(bytes, at: 12) else {
                throw JedError.corruption("invalid GiST page header or checksum")
            }
            if bytes[0] == 5 { return }
            let count = Int(try PageEnvelope.readU32(bytes, at: 4))
            guard (1...GistTree.fanout).contains(count) else { throw JedError.corruption("invalid GiST fanout") }
            var reader = ByteReader(bytes[16...])
            for _ in 0..<count {
                let size = Int(try reader.u16())
                _ = try reader.take(size)
                let child = PageReference(try reader.u32(), tag: Array(try reader.take(tagLength)))
                try visit(child, depth: depth + 1)
            }
        }
        for table in catalog.tables {
            for index in table.indexes where index.kind == 2 && index.root.index != 0 {
                try visit(index.root, depth: 1)
            }
        }
        return seen
    }

    func retiredGistPages(retaining pages: [UInt32], pageCount: UInt32) throws -> Set<UInt32> {
        let retained = Set(pages)
        guard pages.count == retained.count else { throw JedError.corruption("shared GiST page") }
        guard let pager = pool.pager else { return [] }
        return try gistPages(skipping: retained, pageCount: pageCount, read: pager.readBody)
    }

    func editableIndex(_ name: SQLText) throws -> TableStore? {
        guard var store = indexes[name] else { return nil }
        if let tree = gistTrees[name], !tree.isEmpty { store.gistEdit = tree }
        return store
    }
}
