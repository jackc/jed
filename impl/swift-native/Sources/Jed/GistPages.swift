internal struct GistWrite: Sendable {
    let root: PageReference
    let pages: [StoredPage]
}

internal struct GistOpen: Sendable {
    let tree: GistTree
    /// Reachable pages in postorder, for reclamation and integrity accounting.
    let pages: [UInt32]
}

internal extension GistTree {
    /// Full materialization for the resident edit path and image export.
    /// Ordinary probes use GistPageSource, retaining the stored shape.
    static func open(root: PageReference, pageCount: UInt32, opclasses: [GistOpclass],
                     codec: any PageCodec, read: (PageReference) throws -> [UInt8]) throws -> GistOpen {
        try GistTuple.validateCount(opclasses.count, opclasses)
        let tagLength = codec.reservedBytes == 0 ? 0 : 16
        guard root.tag.count == tagLength else { throw JedError.corruption("invalid GiST root tag") }
        if root.index == 0 {
            guard root.tag.allSatisfy({ $0 == 0 }) else { throw JedError.corruption("nonzero empty GiST root tag") }
            return GistOpen(tree: GistTree(opclasses: opclasses, root: nil), pages: [])
        }
        var visited: Set<UInt32> = [], pages: [UInt32] = [], leafKeys: [[UInt8]] = []
        // An unavailable own-GiST type has no union to rebuild with: the
        // stored shape is kept as read (host-types.md §9).
        let keepShape = opclasses.contains { $0.host?.placeholder == true }
        func visit(_ reference: PageReference, depth: Int) throws -> GistNode? {
            guard depth <= maximumDepth, reference.index >= codec.firstBodyPage,
                  reference.index < pageCount, reference.tag.count == tagLength,
                  visited.insert(reference.index).inserted else {
                throw JedError.corruption("invalid, repeated, or excessively deep GiST page")
            }
            let bytes = try read(reference)
            guard bytes.count == codec.pageSize - codec.reservedBytes else { throw JedError.corruption("invalid GiST page length") }
            try PageEnvelope.validateHeader(bytes, encrypted: tagLength != 0)
            guard bytes[0] == 5 || bytes[0] == 6,
                  try PageEnvelope.readU32(bytes, at: 12) == PageEnvelope.checksum(bytes, at: 12) else {
                throw JedError.corruption("invalid GiST page header or checksum")
            }
            let leaf = bytes[0] == 5, count = Int(try PageEnvelope.readU32(bytes, at: 4))
            guard count > 0, count <= fanout, count <= codec.capacity / (leaf ? 4 : 6 + tagLength) else {
                throw JedError.corruption("GiST item count overruns page")
            }
            var reader = ByteReader(bytes[16...]), children: [PageReference] = [], bounds: [[UInt8]] = []
            for _ in 0..<count {
                let boundSize = Int(try reader.u16()), bound = Array(try reader.take(boundSize))
                if leaf {
                    let keySize = Int(try reader.u16()), key = Array(try reader.take(keySize))
                    leafKeys.append(bound + key)
                } else {
                    bounds.append(bound)
                    // Open reconstructs the canonical resident tree from leaf
                    // entries. Persisted routing-bound agreement belongs to the
                    // host integrity operation, which inspects the stored pages.
                    children.append(PageReference(try reader.u32(), tag: Array(try reader.take(tagLength))))
                }
            }
            var nodes: [GistNode] = []
            for child in children { if let node = try visit(child, depth: depth + 1) { nodes.append(node) } }
            pages.append(reference.index)
            guard keepShape else { return nil }
            if leaf {
                let entries = try leafKeys.suffix(count).map { try GistEntry.decode($0, opclasses: opclasses) }
                return try GistNode(entries: entries, opclasses: opclasses)
            }
            let stored = try bounds.map { bytes -> [GistBound] in
                var reader = ByteReader(bytes)
                let bound = try GistTuple.decode(&reader, ops: opclasses, leaf: false)
                guard reader.remaining == 0 else { throw JedError.corruption("trailing GiST bound bytes") }
                return bound
            }
            return try GistNode(children: nodes, bounds: stored)
        }
        let kept = try visit(root, depth: 1)
        if keepShape, let kept { return GistOpen(tree: GistTree(opclasses: opclasses, root: kept), pages: pages) }
        // The same rebuild is used on open and after statement mutation. An
        // incidental persisted shape cannot change deterministic descent costs.
        let tree = try build(opclasses: opclasses, leafKeys: leafKeys)
        return GistOpen(tree: tree, pages: pages)
    }

    func serialize(allocator: inout PageAllocator, codec: any PageCodec,
                   entropy: KeyEntropy? = nil, retain: ((GistPageSource) throws -> Void)? = nil) throws -> GistWrite {
        var pages: [StoredPage] = []
        let root = try writeImage(allocator: &allocator, codec: codec, entropy: entropy, retain: retain) { pages.append($0) }
        return GistWrite(root: root, pages: pages)
    }

    func writeImage(allocator: inout PageAllocator, codec: any PageCodec, entropy: KeyEntropy? = nil,
                    retain: ((GistPageSource) throws -> Void)? = nil,
                    sink: (StoredPage) throws -> Void) throws -> PageReference {
        guard let root = start else { return PageSealer.nullReference(codec) }
        var working = allocator
        let visitSet = GistVisit(meter: nil)
        func visit(_ target: GistNode, depth: Int) throws -> PageReference {
            if let retain, let source = target.reference {
                try retain(source)
                return source.root
            }
            let node = try visitSet.load(target, ops: opclasses, depth: depth)
            let children = try node.children.map { try visit($0, depth: depth + 1) }
            let payload = try node.payload(ops: opclasses, children: children, capacity: codec.capacity)
            if let retain, let predecessor = try node.reusable(payload) {
                try retain(predecessor)
                return predecessor.root
            }
            let index = try working.allocate()
            let sealed = try PageSealer.seal(codec: codec, index: index, type: node.isLeaf ? 5 : 6,
                count: UInt32(node.entryCount), payload: payload, entropy: entropy)
            try sink(sealed.page)
            return sealed.reference
        }
        let reference = try visit(root, depth: 1)
        allocator = working
        return reference
    }
}

extension GistNode {
    func payload(ops: [GistOpclass], children references: [PageReference], capacity: Int) throws -> [UInt8] {
        guard (1...GistTree.fanout).contains(entryCount), children.count == references.count else {
            throw JedError.corruption("invalid GiST fanout")
        }
        var writer = ByteWriter()
        func append(_ bound: [GistBound]) throws {
            let bytes = try GistTuple.encode(bound, ops: ops)
            guard bytes.count <= UInt16.max else { throw JedError.corruption("GiST bound exceeds wire length") }
            writer.u16(UInt16(bytes.count)); writer.append(bytes)
        }
        for entry in entries {
            guard entry.storageKey.count <= UInt16.max else { throw JedError.corruption("GiST storage key exceeds wire length") }
            try append(entry.bound)
            writer.u16(UInt16(entry.storageKey.count)); writer.append(entry.storageKey)
        }
        for (child, reference) in zip(children, references) {
            try append(child.bound)
            writer.u32(reference.index); writer.append(reference.tag)
        }
        guard writer.bytes.count <= capacity else { throw JedError.corruption("GiST node exceeds page capacity") }
        return writer.bytes
    }

    func reusable(_ payload: [UInt8]) throws -> GistPageSource? {
        guard let predecessor else { return nil }
        let original = try predecessor.pager.readBody(predecessor.root)
        guard original[0] == (isLeaf ? 5 : 6), Int(try PageEnvelope.readU32(original, at: 4)) == entryCount,
              original.dropFirst(16).prefix(payload.count).elementsEqual(payload) else { return nil }
        return predecessor
    }
}
