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

    private func walk(ops: [GistOpclass]?, meter: CostMeter?,
                      matches: ([GistBound], Bool) throws -> Bool) throws -> (pages: [UInt32], result: GistSearchResult) {
        var visited: Set<UInt32> = [], pages: [UInt32] = [], keys: [[UInt8]] = []
        var interiors = 0
        let tagLength = pager.codec.reservedBytes == 0 ? 0 : 16
        func visit(_ reference: PageReference, depth: Int) throws {
            try meter?.pollStep()
            let bytes = try check(reference, depth: depth, visited: &visited)
            let leaf = bytes[0] == 5
            if leaf && ops == nil { pages.append(reference.index); return }
            let count = Int(try PageEnvelope.readU32(bytes, at: 4))
            guard count > 0, count <= GistTree.fanout else { throw JedError.corruption("invalid GiST fanout") }
            if !leaf { interiors += 1 }
            var reader = ByteReader(bytes[16...])
            for _ in 0..<count {
                try meter?.pollStep()
                let length = Int(try reader.u16())
                let encoded = try reader.take(length)
                let descend: Bool
                if let ops {
                    var tuple = ByteReader(encoded)
                    let bound = try GistTuple.decode(&tuple, ops: ops, leaf: leaf)
                    guard tuple.remaining == 0 else { throw JedError.corruption("trailing GiST bound bytes") }
                    descend = try matches(bound, leaf)
                } else { descend = true }
                if leaf {
                    let size = Int(try reader.u16())
                    guard size > 0 else { throw JedError.corruption("empty GiST storage key") }
                    let key = try reader.take(size)
                    if descend { keys.append(Array(key)) }
                } else {
                    let child = PageReference(try reader.u32(), tag: Array(try reader.take(tagLength)))
                    guard child.index >= pager.codec.firstBodyPage, child.index < pageCount else {
                        throw JedError.corruption("invalid GiST child reference")
                    }
                    if descend { try visit(child, depth: depth + 1) }
                }
            }
            guard try reader.take(reader.remaining).allSatisfy({ $0 == 0 }) else { throw JedError.corruption("invalid GiST padding") }
            pages.append(reference.index)
        }
        try visit(root, depth: 1)
        keys.sort { $0.lexicographicallyPrecedes($1) }
        for i in keys.indices where i > 0 && keys[i] == keys[i-1] { throw JedError.corruption("duplicate GiST storage key") }
        return (pages, GistSearchResult(storageKeys: keys, nodesVisited: pages.count,
                                        interiorsVisited: interiors, requiresFullScan: false))
    }

    func search(ops: [GistOpclass], meter: CostMeter?,
                matches: ([GistBound], Bool) throws -> Bool) throws -> GistSearchResult {
        try walk(ops: ops, meter: meter, matches: matches).result
    }
    func references() throws -> [UInt32] {
        try walk(ops: nil, meter: nil) { _, _ in true }.pages
    }
    func materialized(ops: [GistOpclass]) throws -> GistTree {
        try GistTree.open(root: root, pageCount: pageCount, opclasses: ops,
                          codec: pager.codec, read: pager.readBody).tree
    }
}

extension DomainSnapshot {
    /// Swift's resident edit path still rebuilds from the leaf set. Delay that
    /// work until an actual edit, and never replace an unopened index by an
    /// empty leaf store.
    func editableIndex(_ name: SQLText) throws -> TableStore? {
        guard let tree = gistTrees[name], let source = tree.source else { return indexes[name] }
        var leaves = BPlusTree(codec: pool.codec, types: [])
        for key in try source.materialized(ops: tree.opclasses).leafKeys() {
            _ = try leaves.insert(PackedRecord(key: key, cells: []))
        }
        return TableStore(tree: leaves)
    }
}
