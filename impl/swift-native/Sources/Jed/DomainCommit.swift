internal enum StorageDomainKind: Sendable { case file, memory }

internal struct DomainCommitPolicy: Sendable {
    /// Pass the prospective new txid when the reader registry is empty.
    var oldestPinnedVersion: UInt64 = .max
    var canCompactCommitted = true
    var reclaimAllowed = true
    var storageLimit: Int64 = 0
    var domainName: SQLText = SQLText(validatedUTF8: Array("main".utf8))
}

internal struct PreparedDomainCommit: Sendable {
    let identity: StorageRevision
    let pages: PreparedPageCommit
    var snapshot: DomainSnapshot
    let catalogPages: [UInt32]
    let gistPages: [UInt32]
    let livePages: UInt32
    let freeGeneration: UInt64
    let liveAtCompaction: UInt32
    let written: Set<UInt32>
    var reclaim = IncrementalReclaim()
    var freeChain: [UInt32] = []
}

internal struct DomainStorageState: Sendable {
    var snapshot: DomainSnapshot
    var catalogPages: [UInt32]
    var gistPages: [UInt32]
    var livePages: UInt32
    var liveAtCompaction: UInt32
    var freeGeneration: UInt64
    var lastWritten: Set<UInt32>
    // Memory bootstrap/open has no last commit for Q4 repair; files use their loaded catalog size.
    var catalogKnown = false
    var repairCatalogPages: Int
    var reclaim = IncrementalReclaim()
    var freeChain: [UInt32] = []
}

internal struct DomainBodyLayout {
    let catalog: CatalogImage
    let allocation: PageAllocator
    let written: Set<UInt32>
    let catalogPages: [UInt32]
    let gistPages: [UInt32]
    let kept: Set<UInt32>
    let keptChains: Set<UInt32>
    var deferral = InteriorDeferral()
    /// The commit's catalog edits add an entry or lengthen a body: the
    /// storage limit's repair exemption refuses it (memory.md §8.3).
    var catalogGrew = false
    /// The catalog tree's retained interiors (its second planning step).
    var catalogRetained: Set<UInt32> = []
}

/// The catalog tree after a commit's edits (format.md *Catalog*, *Commit*).
internal struct CatalogCommit {
    var tree: BPlusTree
    var entries: [CatalogTreeEntry]
    var grew: Bool
    var deferral: InteriorDeferral
    var dropped: Set<UInt32>

    /// Steps 1–2 of *Commit* and steps 5–7 of *Deferral*: puts and deletes the
    /// changed entries, puts the database entry when the commit must write a
    /// page and has none, moves a clean catalog node at the migration page,
    /// and plans the catalog tree's retention.
    static func edit(_ snapshot: DomainSnapshot, image: CatalogImage, mustWrite: Bool, otherWrites: Bool,
                     deferral: InteriorDeferral, next: UInt32) throws -> CatalogCommit {
        let codec = snapshot.pool.codec
        let want = try CatalogTree.entries(image, encrypted: codec.reservedBytes != 0)
        let (edits, grew) = CatalogTree.diff(snapshot.catalogEntries, want)
        var tree = snapshot.catalogTree ?? BPlusTree(codec: codec, types: CatalogTree.types, pool: snapshot.pool, layout: .index)
        try CatalogTree.apply(edits, to: &tree, codec: codec)
        if mustWrite && !otherWrites && tree.root?.reference != nil {
            guard let database = want.first, database.key == CatalogTree.databaseKey else { throw JedError.corruption("missing catalog database entry") }
            _ = try tree.insert(CatalogTree.record(database, codec: codec))
        }
        if deferral.migrate != 0 && next < deferral.migrate { _ = try tree.rewriteClean(page: deferral.migrate) }
        let planned = deferral.planCatalog(tree, previous: snapshot.catalogTree)
        return CatalogCommit(tree: tree, entries: want, grew: grew, deferral: planned.deferral, dropped: planned.dropped)
    }
}

internal struct DomainBodyWrite {
    let snapshot: DomainSnapshot
    let root: PageReference
    let allocation: PageAllocator
    let pages: [StoredPage]
    let catalogPages: [UInt32]
    let gistPages: [UInt32]
    let kept: Set<UInt32>
    let keptChains: Set<UInt32>
    var remaps: [PageRemap] = []
}

/// Handwritten structural preflight and serialization compose the same existing
/// tree/chain primitives. A dry layout draws no entropy and performs no writes.
internal enum DomainCommitPlanner {
    static func layout(_ snapshot: DomainSnapshot, highWater: UInt32, free: [UInt32], deferral: InteriorDeferral = InteriorDeferral(),
                       mustWrite: Bool = false, rewriteGist: Bool = false) throws -> DomainBodyLayout {
        let codec = snapshot.pool.codec, slab = codec.capacity - (codec.reservedBytes == 0 ? 0 : 16)
        var allocation = try PageAllocator(highWater: highWater, free: free, firstBody: codec.firstBodyPage)
        var written: Set<UInt32> = [], kept: Set<UInt32> = [], chains: Set<UInt32> = [], gistPages: [UInt32] = []
        let zero = PageSealer.nullReference(codec)
        func allocate() throws -> PageReference {
            let page = try allocation.allocate(); written.insert(page)
            return PageReference(page, tag: zero.tag)
        }
        func visitTree(_ child: TreeChild, source: BPlusTree, deferral: InteriorDeferral = deferral) throws -> PageReference {
            if let reference = child.reference, !deferral.rewrite.contains(reference.index) { kept.insert(reference.index); return reference }
            let node = try source.resolve(child)
            for child in node.children { _ = try visitTree(child, source: source, deferral: deferral) }
            guard node.payloadSize <= codec.capacity else { throw JedError("0A000", "tree node exceeds page capacity") }
            if node.isLeaf {
                guard node.entryCount > 0 else { throw JedError.corruption("cannot plan an empty leaf") }
                for row in 0..<node.entryCount {
                    let record = node.record(at: row)
                    for column in record.cells.indices {
                        if let fresh = record.overflows[column] {
                            guard !fresh.bytes.isEmpty else { throw JedError.corruption("empty fresh overflow") }
                            for _ in 0..<((fresh.bytes.count + slab - 1) / slab) { _ = try allocate() }
                        } else if let facts = try record.cells[column].largeFacts(encrypted: codec.reservedBytes != 0), let head = facts.external {
                            chains.insert(head.index)
                        }
                    }
                }
            }
            if let origin = node.origin, deferral.retained.contains(origin.index) { return origin }
            return try allocate()
        }
        let gistVisit = GistVisit(meter: nil)
        func gist(_ target: GistNode, ops: [GistOpclass], depth: Int) throws -> PageReference {
            if !rewriteGist, let source = target.reference {
                gistPages.append(source.root.index)
                return source.root
            }
            let node = try gistVisit.load(target, ops: ops, depth: depth)
            let children = try node.children.map { try gist($0, ops: ops, depth: depth + 1) }
            let payload = try node.payload(ops: ops, children: children, capacity: codec.capacity)
            if !rewriteGist, let previous = try node.reusable(payload) {
                gistPages.append(previous.root.index)
                return previous.root
            }
            let reference = try allocate(); gistPages.append(reference.index); return reference
        }
        var image = snapshot.catalog
        try image.validateReferences(catalogID: snapshot.catalogID, borrowedTypes: snapshot.borrowedTypes, borrowedReferences: snapshot.borrowedReferences)
        guard Set(image.tables.map(\.name)) == Set(snapshot.tables.keys) else { throw JedError.corruption("catalog and table stores disagree") }
        var names: Set<SQLText> = []
        for position in image.tables.indices.sorted(by: { image.tables[$0].name < image.tables[$1].name }) {
            var table = image.tables[position]
            guard let store = snapshot.tables[table.name], let count = store.count, count >= 0 else { throw JedError.corruption("table has no exact cardinality") }
            guard (count == 0) == store.tree.isEmpty else {
                throw JedError.corruption("table cardinality disagrees with its root")
            }
            let types = try snapshot.tableTypes(table)
            guard types == store.tree.types, store.tree.pool === snapshot.pool else { throw JedError.corruption("table row layout disagrees with catalog") }
            table.rowCount = count
            table.root = try store.tree.root.map { try visitTree($0, source: store.tree) } ?? zero
            table.indexes.sort { $0.name < $1.name }
            for ordinal in table.indexes.indices {
                let index = table.indexes[ordinal]
                guard names.insert(index.name).inserted, let store = snapshot.indexes[index.name], store.tree.types.isEmpty else {
                    throw JedError.corruption("missing or duplicate index store")
                }
                if index.kind == 2 {
                    guard let value = snapshot.gistTrees[index.name] else { throw JedError.corruption("missing GiST tree") }
                    table.indexes[ordinal].root = try value.start.map { try gist($0, ops: value.opclasses, depth: 1) } ?? zero
                } else {
                    guard store.tree.pool === snapshot.pool else { throw JedError.corruption("index store belongs to another storage domain") }
                    table.indexes[ordinal].root = try store.tree.root.map { try visitTree($0, source: store.tree) } ?? zero
                }
            }
            image.tables[position] = table
        }
        guard names == Set(snapshot.indexes.keys), Set(snapshot.gistTrees.keys) == Set(image.tables.flatMap { $0.indexes.filter { $0.kind == 2 }.map(\.name) }) else {
            throw JedError.corruption("orphaned index store")
        }
        // Validate all catalog strings and metadata before the first page seal.
        let catalog = try CatalogCommit.edit(snapshot, image: image, mustWrite: mustWrite, otherWrites: !written.isEmpty,
            deferral: deferral, next: allocation.next)
        var catalogPages: [UInt32] = []
        if let root = catalog.tree.root {
            let before = written
            _ = try visitTree(root, source: catalog.tree, deferral: catalog.deferral)
            catalogPages = written.subtracting(before).sorted()
        }
        return DomainBodyLayout(catalog: image, allocation: allocation, written: written, catalogPages: catalogPages,
            gistPages: gistPages, kept: kept, keptChains: chains, deferral: deferral, catalogGrew: catalog.grew,
            catalogRetained: catalog.deferral.retained.subtracting(deferral.retained))
    }

    static func write(_ snapshot: DomainSnapshot, highWater: UInt32, free: [UInt32],
                      entropy: KeyEntropy?, deferral: InteriorDeferral = InteriorDeferral(), mustWrite: Bool = false) throws -> DomainBodyWrite {
        let codec = StampedPageCodec(base: snapshot.pool.codec, txid: snapshot.txid + 1)
        var allocation = try PageAllocator(highWater: highWater, free: free, firstBody: codec.firstBodyPage)
        var image = snapshot.catalog, tables = snapshot.tables, indexes = snapshot.indexes
        var pages: [StoredPage] = [], kept: Set<UInt32> = [], chains: Set<UInt32> = [], gistPages: [UInt32] = []
        var remaps = deferral.entries
        func append(_ result: TreeWrite) {
            remaps = result.remaps
            pages.append(contentsOf: result.pages); kept.formUnion(result.keptRoots)
            chains.formUnion(result.keptOverflowHeads.map(\.index))
        }
        for position in image.tables.indices.sorted(by: { image.tables[$0].name < image.tables[$1].name }) {
            var table = image.tables[position], store = tables[image.tables[position].name]!
            let result = try store.tree.serialize(allocator: &allocation, entropy: entropy, writeCodec: codec, deferral: deferral, remaps: remaps)
            append(result); store.installPersistedTree(result.tree); tables[table.name] = store
            table.root = result.root; table.rowCount = store.count!
            table.indexes.sort { $0.name < $1.name }
            for ordinal in table.indexes.indices {
                let name = table.indexes[ordinal].name
                if table.indexes[ordinal].kind == 2 {
                    if let source = snapshot.gistTrees[name]?.source {
                        table.indexes[ordinal].root = source.root
                        gistPages.append(source.root.index)
                        continue
                    }
                    let result = try snapshot.gistTrees[name]!.serialize(allocator: &allocation, codec: codec, entropy: entropy,
                        retain: { source in gistPages.append(source.root.index) })
                    pages.append(contentsOf: result.pages); gistPages.append(contentsOf: result.pages.map(\.index))
                    table.indexes[ordinal].root = result.root
                    indexes[name]!.clearPending()
                } else {
                    let result = try indexes[name]!.tree.serialize(allocator: &allocation, entropy: entropy, writeCodec: codec, deferral: deferral, remaps: remaps)
                    append(result); indexes[name]!.installPersistedTree(result.tree); table.indexes[ordinal].root = result.root
                }
            }
            image.tables[position] = table
        }
        let catalog = try CatalogCommit.edit(snapshot, image: image, mustWrite: mustWrite, otherWrites: !pages.isEmpty,
            deferral: deferral, next: allocation.next)
        remaps.removeAll { catalog.dropped.contains($0.parent) }
        let written = try catalog.tree.serialize(allocator: &allocation, entropy: entropy, writeCodec: codec,
            deferral: catalog.deferral, remaps: remaps)
        append(written)
        var cleaned = snapshot
        guard snapshot.txid < UInt64.max else { throw JedError.corruption("transaction id exhausted") }
        cleaned.finishCommit(txid: snapshot.txid + 1, catalog: image, tables: tables, indexes: indexes,
            catalogTree: written.tree, catalogEntries: catalog.entries)
        if let pager = snapshot.pool.pager {
            for table in image.tables {
                for index in table.indexes where index.kind == 2 && index.root.index != 0 {
                    guard let current = snapshot.gistTrees[index.name] else { throw JedError.corruption("missing GiST tree") }
                    let source = GistPageSource(root: index.root, pageCount: allocation.highWater, pager: pager)
                    cleaned.setGistTree(index.name, GistTree(opclasses: current.opclasses, root: nil, source: source))
                }
            }
        }
        return DomainBodyWrite(snapshot: cleaned, root: written.root, allocation: allocation, pages: pages,
            catalogPages: written.pages.map(\.index), gistPages: gistPages, kept: kept, keptChains: chains, remaps: remaps)
    }

    static func live(after layout: DomainBodyLayout, previous: DomainStorageState, pageCount: UInt32) throws -> UInt32 {
        let orphaned = try PageReachability.orphaned(previous.snapshot, kept: layout.kept,
            keptChains: layout.keptChains, pageCount: pageCount)
        let before = UInt64(previous.livePages) + UInt64(layout.written.count)
        let retired = try previous.snapshot.retiredGistPages(retaining: layout.gistPages, pageCount: pageCount)
        let removed = UInt64(retired.count) + orphaned - UInt64(layout.deferral.retained.count + layout.catalogRetained.count)
        guard removed <= before, before - removed <= UInt32.max else { throw JedError.corruption("live page count out of range") }
        return UInt32(before - removed)
    }
    static func reclaimDue(pageCount: UInt32, free: Int, live: UInt32) -> Bool {
        let unlisted = Int64(pageCount) - Int64(free)
        return unlisted > GeneratedSpec.compactMinimumPages && unlisted > GeneratedSpec.compactGrowth * Int64(live)
    }
    static func admit(layout: DomainBodyLayout, live: UInt32, previous: DomainStorageState,
                      pageCount: UInt32, kind: StorageDomainKind, policy: DomainCommitPolicy) throws -> Bool {
        let measured = kind == .file ? live : layout.allocation.highWater
        let before = kind == .file ? previous.livePages : pageCount
        if policy.storageLimit <= 0 || measured <= before || UInt64(measured) * UInt64(previous.snapshot.pool.codec.pageSize) <= UInt64(policy.storageLimit) { return true }
        return false
    }
    static func refusal(_ policy: DomainCommitPolicy) -> JedError {
        JedError("54P06", "storage of database \"\(policy.domainName)\" exceeded the limit of \(policy.storageLimit) bytes")
    }
}
