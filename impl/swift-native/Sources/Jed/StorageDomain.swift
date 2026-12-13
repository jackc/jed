import Synchronization

internal final class StagedDomainCommit: Sendable {
    let plan: PreparedDomainCommit
    fileprivate let pages: StagedMemoryPages
    fileprivate init(plan: PreparedDomainCommit, pages: StagedMemoryPages) { self.plan = plan; self.pages = pages }
    var snapshot: DomainSnapshot { plan.snapshot }
}

internal final class AdmittedMemoryDomainCommit {
    let snapshot: DomainSnapshot
    fileprivate let accounting: DomainStorageState
    fileprivate let pages: AdmittedMemoryPages
    fileprivate init(plan: PreparedDomainCommit, pages: AdmittedMemoryPages) {
        snapshot = plan.snapshot; self.pages = pages
        accounting = DomainStorageState(snapshot: plan.snapshot, catalogPages: plan.catalogPages,
            gistPages: plan.gistPages, livePages: plan.livePages, liveAtCompaction: plan.liveAtCompaction,
            freeGeneration: plan.freeGeneration, lastWritten: plan.written, catalogKnown: true, repairCatalogPages: plan.catalogPages.count, reclaim: plan.reclaim, freeChain: plan.freeChain)
    }
}

/// Owns one byte-device address space. The DatabaseCore writer gate surrounds
/// precheck/prepare/persist/publication; readers obtain snapshots through its
/// atomic pin registry, never by racing this object's storage bookkeeping.
internal final class StorageDomain: Sendable {
    /// Every commit recounts its live pages by a reachability walk (the
    /// simulator's `verify_live`, the disk pass's test tooling).
    static let verifyLive = Atomic<Bool>(false)
    let pager: Pager
    let pool: NodePool
    let kind: StorageDomainKind
    let readOnly: Bool
    private let state: Mutex<DomainStorageState>
    private let memoryStageHook = Mutex<(@Sendable (UInt32) throws -> Void)?>(nil)
    func installMemoryStageHook(_ hook: (@Sendable (UInt32) throws -> Void)?) {
        memoryStageHook.withLock { $0 = hook }
    }
    private let durableDirectorySync: @Sendable () throws -> Void

    private init(pager: Pager, pool: NodePool, kind: StorageDomainKind, readOnly: Bool, initial: DomainStorageState,
                 durableDirectorySync: @escaping @Sendable () throws -> Void = {}) {
        self.pager = pager; self.pool = pool; self.kind = kind; self.readOnly = readOnly; state = Mutex(initial)
        self.durableDirectorySync = durableDirectorySync
    }
    var committed: DomainSnapshot { state.withLock { $0.snapshot } }
    var livePages: UInt32 { state.withLock { $0.livePages } }
    var storageBytes: UInt64 {
        (kind == .file ? UInt64(livePages) : UInt64(pager.selected.meta.pageCount)) * UInt64(pager.pageSize)
    }

    static func open(store: any BlockStore, kind: StorageDomainKind = .file, catalogID: UInt64,
                     cacheBytes: Int? = 256 * 1024 * 1024, credential: Credential? = nil,
                     readOnly: Bool = false, unlockedCodec: EncryptedPageCodec? = nil, heldSessionKey: Bool = false, collatedKey: KeyEncoding.CollatedKey? = nil,
                     collationVerdict: ((CatalogCollation) throws -> Bool)? = nil,
                     validateCatalog: (CatalogImage) throws -> Void,
                     durableDirectorySync: @escaping @Sendable () throws -> Void = {},
                     syncDirectory: () throws -> Void = {}) throws -> StorageDomain {
        let pager = try Pager.open(store: store, credential: credential, writable: !readOnly,
            ephemeral: kind == .memory, unlockedCodec: unlockedCodec, heldSessionKey: heldSessionKey, syncDirectory: syncDirectory)
        let pool = try NodePool(pager: pager, cacheBytes: kind == .memory ? nil : cacheBytes)
        let initial = try loadSnapshot(pager: pager, pool: pool, selected: pager.selected,
            kind: kind, catalogID: catalogID, collatedKey: collatedKey,
            collationVerdict: collationVerdict, validateCatalog: validateCatalog)
        return StorageDomain(pager: pager, pool: pool, kind: kind, readOnly: readOnly,
            initial: initial, durableDirectorySync: durableDirectorySync)
    }

    static func remote(pager: Pager, pool: NodePool, catalogID: UInt64, readOnly: Bool,
                       environment: Environment, structuralOnly: Bool = false) throws -> StorageDomain {
        let initial = try HostScope.with(structuralOnly ? nil : environment) {
            try loadSnapshot(pager: pager, pool: pool, selected: pager.selected, kind: .file,
                catalogID: catalogID, collatedKey: { try environment.unicode.key($0, collation: $1) },
                collationVerdict: { if structuralOnly { return false }; return try CatalogEnvironment.verdict($0, environment: environment) },
                validateCatalog: { if !structuralOnly { try CatalogEnvironment.validate($0, environment: environment) } })
        }
        return StorageDomain(pager: pager, pool: pool, kind: .file, readOnly: readOnly, initial: initial)
    }

    private static func loadSnapshot(pager: Pager, pool: NodePool, selected: ValidatedMeta,
                                     kind: StorageDomainKind, catalogID: UInt64,
                                     collatedKey: KeyEncoding.CollatedKey?,
                                     collationVerdict: ((CatalogCollation) throws -> Bool)?,
                                     validateCatalog: (CatalogImage) throws -> Void) throws -> DomainStorageState {
        let meta = selected.meta
        let catalogTree = try CatalogTree.open(root: meta.root, pageCount: meta.pageCount, pool: pool)
        let treeEntries = try CatalogTree.scan(catalogTree, pager: pager, pageCount: meta.pageCount)
        let entries = try CatalogTree.decode(treeEntries, encrypted: pager.codec.reservedBytes != 0,
            pageCount: meta.pageCount, capacity: pager.codec.capacity)
        let catalog = try CatalogImage.collect(entries, catalogID: catalogID, collatedKey: collatedKey, collationVerdict: collationVerdict)
        try validateCatalog(catalog)
        let types = try catalog.resolvedTypes(catalogID: catalogID)
        var tables: [SQLText: TableStore] = [:], indexes: [SQLText: TableStore] = [:], gistTrees: [SQLText: GistTree] = [:]
        var relationNames = Set(catalog.tables.map(\.name) + catalog.sequences.map(\.name) + catalog.views.map(\.name))
        for table in catalog.tables.sorted(by: { $0.name < $1.name }) {
            guard table.rowCount >= 0, UInt64(table.rowCount) <= UInt64(meta.pageCount) * UInt64(pager.codec.capacity) else {
                throw JedError.corruption("table row count exceeds the file")
            }
            let rowTypes = try table.columns.map { try $0.type.resolve(types) }
            let tree = try BPlusTree.open(root: table.root, rowCount: table.rowCount, pageCount: meta.pageCount, types: rowTypes, pool: pool, layout: .table(types: rowTypes, primaryKey: table.primaryKey))
            var nextRowID: Int64 = 0
            if table.primaryKey.isEmpty, !tree.isEmpty {
                var cursor = TreeCursor(tree, descending: true)
                guard let record = try cursor.next(), record.key.count == 8 else { throw JedError.corruption("invalid synthetic row key") }
                var key = ByteReader(record.key)
                let last = Int64(bitPattern: try key.u64() ^ (UInt64(1) << 63))
                guard last >= 0, last < Int64.max else { throw JedError.corruption("synthetic row key out of range") }
                nextRowID = last + 1
            }
            tables[table.name] = TableStore(tree: tree, nextRowID: nextRowID)
            for index in table.indexes.sorted(by: { $0.name < $1.name }) {
                guard relationNames.insert(index.name).inserted else { throw JedError.corruption("duplicate index relation name") }
                if index.kind == 2 {
                    let ops = try index.gistOpclasses(rowTypes)
                    try GistTuple.validateCount(ops.count, ops)
                    var tree = GistTree(opclasses: ops, root: nil)
                    if index.root.index != 0 {
                        guard index.root.index >= pager.codec.firstBodyPage, index.root.index < meta.pageCount else {
                            throw JedError.corruption("invalid GiST root")
                        }
                        tree.source = GistPageSource(root: index.root, pageCount: meta.pageCount, pager: pager)
                    } else if index.root.tag.contains(where: { $0 != 0 }) {
                        throw JedError.corruption("nonzero empty GiST root tag")
                    }
                    indexes[index.name] = TableStore(tree: BPlusTree(codec: pager.codec, types: []))
                    gistTrees[index.name] = tree
                } else {
                    indexes[index.name] = TableStore(tree: try BPlusTree.open(root: index.root,
                        pageCount: meta.pageCount, types: [], pool: pool))
                }
            }
        }
        var snapshot = try DomainSnapshot(catalogID: catalogID, txid: meta.txid, catalog: catalog,
            pool: pool, tables: tables, indexes: indexes, gistTrees: gistTrees)
        snapshot.adoptCatalogTree(catalogTree, entries: treeEntries)
        let free = try pager.allocationSnapshot(reuseAllowed: true)
        let freeChain = try FreeList.load(meta: meta, protected: pager.selected.protectedPages, read: pager.readBody).chain
        let tolerated = max(0, IncrementalReclaim.leaked(meta: meta, free: free.persistedFree.count, chain: freeChain.count, held: 0))
        return DomainStorageState(snapshot: snapshot, catalogPages: [], gistPages: [],
            livePages: meta.livePages, liveAtCompaction: meta.pageCount - UInt32(free.persistedFree.count),
            freeGeneration: meta.txid, lastWritten: [], repairCatalogPages: 0,
            reclaim: IncrementalReclaim(tolerated: tolerated), freeChain: freeChain)
    }

    func canGrantReuse(oldest: UInt64) -> Bool {
        state.withLock { oldest >= $0.freeGeneration && $0.reclaim.newer(than: oldest).isEmpty }
    }
    var toleratedLeak: Int64 { state.withLock { $0.reclaim.tolerated } }
    var freeGeneration: UInt64 { state.withLock { $0.freeGeneration } }
    var lastWritten: Set<UInt32> { state.withLock { $0.lastWritten } }
    func serviceDirectorySync() throws { try durableDirectorySync() }

    /// Evaluate the specified owner-only trigger without decoding table rows.
    func serviceMaintenanceTrigger() throws -> (needed: Bool, reclaim: Bool) {
        guard kind == .file, !readOnly, pager.selected.meta.txid < UInt64.max else { return (false, false) }
        let current = state.withLock { $0 }, free = try pager.allocationSnapshot(reuseAllowed: true)
        let reclaim = IncrementalReclaim.due(meta: pager.selected.meta, free: free.persistedFree.count,
            chain: current.freeChain.count, held: current.reclaim.held.count)
        let tail = free.highWater > pager.codec.firstBodyPage && free.persistedFree.last == free.highWater - 1
        return (reclaim || tail, reclaim)
    }

    /// Publish structural accounting immediately, without parsing stored SQL or
    /// consulting the local Environment. The coordinator publishes its meta and
    /// invalidation window in the same critical section as reader pins.
    func noteServiceCommit(_ selected: ValidatedMeta, written: Set<UInt32>) {
        let free = pager.committedFreeList
        state.withLock { current in
            current.livePages = selected.meta.livePages; current.lastWritten = written
            current.reclaim.known = false; current.catalogKnown = false
            current.freeChain = free.chain
            let listed = Set(free.entries)
            for i in current.reclaim.generations.indices { current.reclaim.generations[i].pages.formIntersection(listed) }
        }
    }

    /// Called by the coordinator only when a foreign commit advanced its meta.
    /// Failure affects that logical begin alone; the already published commit
    /// remains available to clients with a suitable environment.
    func adoptServiceSnapshot(_ selected: ValidatedMeta, environment: Environment?, force: Bool = false) throws -> DomainSnapshot {
        let current = state.withLock { $0 }
        if !force, current.snapshot.txid == selected.meta.txid { return current.snapshot }
        let loaded: DomainStorageState
        if let environment {
            // Backups and reader pins can refresh a serving handle outside a
            // statement. Resolve the type directory under the handle's registry.
            loaded = try HostScope.with(environment) {
                try Self.loadSnapshot(pager: pager, pool: pool, selected: selected, kind: kind,
                    catalogID: current.snapshot.catalogID,
                    collatedKey: { try environment.unicode.key($0, collation: $1) },
                    collationVerdict: { try CatalogEnvironment.verdict($0, environment: environment) },
                    validateCatalog: { try CatalogEnvironment.validate($0, environment: environment) })
            }
        } else {
            loaded = try Self.loadSnapshot(pager: pager, pool: pool, selected: selected, kind: kind,
                catalogID: current.snapshot.catalogID, collatedKey: nil,
                collationVerdict: { _ in false }, validateCatalog: { _ in })
        }
        var adopted = loaded
        if current.snapshot.txid == selected.meta.txid { adopted.catalogKnown = current.catalogKnown }
        adopted.freeGeneration = current.freeGeneration
        adopted.liveAtCompaction = current.liveAtCompaction
        adopted.lastWritten = current.lastWritten
        adopted.reclaim = current.reclaim
        let listed = Set(try pager.allocationSnapshot(reuseAllowed: true).persistedFree)
        for i in adopted.reclaim.generations.indices { adopted.reclaim.generations[i].pages.formIntersection(listed) }
        state.withLock { $0 = adopted }
        return adopted.snapshot
    }

    /// The caller owns creation of an empty destination and any atomic path
    /// replacement/lock-bundle protocol. This method only writes the byte device.
    static func create(store: any BlockStore, kind: StorageDomainKind = .memory, catalogID: UInt64,
                       pageSize: Int = 4096, cacheBytes: Int? = 256 * 1024 * 1024,
                       credential: Credential? = nil, parameters: Argon2Parameters = .default,
                       entropy: KeyEntropy? = nil, syncDirectory: () throws -> Void = {}) throws -> StorageDomain {
        guard try store.size() == 0 else { throw JedError("55006", "database creation requires an empty byte device") }
        try PageEnvelope.validateSize(pageSize, encrypted: credential != nil, opening: false)
        try EncryptionPolicy.checkCredential(encrypted: credential != nil, inMemory: kind == .memory, credential: credential)
        let codec: any PageCodec
        var keyBlock: KeyBlock?
        if let credential {
            guard let entropy else { throw JedError("58030", "encrypted creation requires key entropy") }
            let created = try KeyBlock.create(credential: credential, parameters: parameters, entropy: entropy)
            keyBlock = created.block; codec = try EncryptedPageCodec(pageSize: pageSize, dataKey: created.dataKey)
        } else { codec = try PlainPageCodec(pageSize: pageSize) }
        var allocation = try PageAllocator(highWater: codec.firstBodyPage, free: [], firstBody: codec.firstBodyPage)
        let catalog = try CatalogTree.writeEmpty(allocator: &allocation, codec: StampedPageCodec(base: codec, txid: kind == .memory ? 0 : 1), entropy: entropy)
        let manifest = try CommitManifest.build(pageSize: pageSize, encrypted: credential != nil,
            txid: kind == .memory ? 0 : 1, root: catalog.root, pageCount: allocation.highWater,
            freeList: PageSealer.nullReference(codec), livePages: UInt32(catalog.pages.count), entries: [], chain: [])
        let clear = try manifest.meta.encode(inline: [])
        var metas: [[UInt8]] = []
        for slot: UInt32 in 0...1 {
            if let encrypted = codec as? EncryptedPageCodec {
                metas.append(try encrypted.sealMeta(clear, slot: slot, manifest: [], nonce: EncryptionPolicy.entropy(24, from: entropy!)))
            } else { metas.append(clear) }
        }
        try store.setSize(UInt64(allocation.highWater) * UInt64(pageSize))
        for page in catalog.pages { try store.write(at: UInt64(page.index) * UInt64(pageSize), bytes: page.bytes) }
        if let keyBlock {
            let bytes = try keyBlock.encode(pageSize: pageSize)
            try store.write(at: UInt64(2 * pageSize), bytes: bytes); try store.write(at: UInt64(3 * pageSize), bytes: bytes)
        }
        try store.write(at: 0, bytes: metas[0]); try store.write(at: UInt64(pageSize), bytes: metas[1]); try store.sync()
        try syncDirectory()
        let domain = try open(store: store, kind: kind, catalogID: catalogID, cacheBytes: cacheBytes,
            credential: credential, validateCatalog: { _ in })
        domain.pager.acknowledgeFreshDurableImage()
        // Creation has no prior reclamation baseline. The supported file
        // allocators rebuild on the first unpinned commit, retaining even a
        // lone bootstrap-page residue for the next allocation. An ordinary
        // reopen instead seeds its baseline from the loaded high-water/list.
        if kind == .file { domain.state.withLock { $0.liveAtCompaction = 0 } }
        return domain
    }

    private func context(_ working: DomainSnapshot, policy: DomainCommitPolicy, synchronous: Bool = true) throws -> (DomainStorageState, PagerAllocationState, DomainBodyLayout, UInt32)? {
        let previous = state.withLock { $0 }
        guard working.identity === previous.snapshot.identity, working.txid == previous.snapshot.txid,
              previous.snapshot.txid < UInt64.max else { throw JedError("55006", "working snapshot belongs to an obsolete generation") }
        guard working.hasChanges(comparedTo: previous.snapshot) else { return nil }
        guard !readOnly else { throw JedError("25006", "database is read only") }
        let reuse = policy.oldestPinnedVersion >= previous.freeGeneration
        var free = try pager.allocationSnapshot(reuseAllowed: reuse)
        if kind == .file && !pager.isRemote {
            let newer = previous.reclaim.newer(than: policy.oldestPinnedVersion)
            free.reusableFree.removeAll { newer.contains($0) }
        }
        let deferral = kind == .file ? InteriorDeferral.plan(working, previous: previous, meta: pager.selected.meta,
            free: free.persistedFree, enabled: true, synchronous: synchronous) : InteriorDeferral()
        // A relaxed batch and a page client's delta must write a page
        // (format.md *Catalog*, *Commit* step 2).
        let mustWrite = kind == .file && (!synchronous || pager.isRemote)
        var layout = try DomainCommitPlanner.layout(working, highWater: free.highWater, free: free.reusableFree, deferral: deferral, mustWrite: mustWrite)
        var live = try DomainCommitPlanner.live(after: layout, previous: previous, pageCount: free.highWater)
        var current = previous
        if try !DomainCommitPlanner.admit(layout: layout, live: live, previous: current, pageCount: free.highWater, kind: kind, policy: policy),
           kind == .memory, policy.canCompactCommitted, policy.oldestPinnedVersion >= previous.snapshot.txid {
            var reached = try PageReachability.collect(previous.snapshot, catalogPages: [],
                gistPages: Array(try previous.snapshot.gistPages(pageCount: free.highWater, read: pager.readBody)),
                pageCount: free.highWater, read: pager.readBody)
            reached.formUnion(previous.lastWritten)
            let rebuilt = (pager.codec.firstBodyPage..<free.highWater).filter { !reached.contains($0) }
            if rebuilt.count > free.persistedFree.count {
                // Q4 forced compaction is an allocator change to the committed
                // generation. Keep its reader-safe proof even if this or a later
                // domain refuses: no pages, high-water or roots have changed.
                try state.withLock { committed in
                    guard committed.snapshot.identity === previous.snapshot.identity,
                          committed.snapshot.txid == previous.snapshot.txid else {
                        throw JedError("55006", "committed generation changed during memory compaction")
                    }
                    try pager.replaceMemoryFree(rebuilt)
                    committed.liveAtCompaction = UInt32(reached.count)
                    committed.freeGeneration = previous.snapshot.txid
                }
                current.liveAtCompaction = UInt32(reached.count); current.freeGeneration = previous.snapshot.txid
                free = PagerAllocationState(highWater: free.highWater, persistedFree: rebuilt,
                    reusableFree: rebuilt, pending: free.pending, protected: free.protected)
                layout = try DomainCommitPlanner.layout(working, highWater: free.highWater, free: free.reusableFree, mustWrite: mustWrite)
                live = try DomainCommitPlanner.live(after: layout, previous: current, pageCount: free.highWater)
            }
        }
        if try !DomainCommitPlanner.admit(layout: layout, live: live, previous: current, pageCount: free.highWater, kind: kind, policy: policy),
           !(working.pendingBytes == 0 && !layout.catalogGrew) {
            throw DomainCommitPlanner.refusal(policy)
        }
        return (current, free, layout, live)
    }

    /// Call for every limited changed domain, in attachment-name then main order,
    /// before preparing/writing any domain in a multi-root transaction.
    func precheck(_ working: DomainSnapshot, policy: DomainCommitPolicy) throws { _ = try context(working, policy: policy) }

    func prepare(_ working: DomainSnapshot, policy: DomainCommitPolicy = DomainCommitPolicy(),
                 entropy: KeyEntropy? = nil, verifyLiveCount requested: Bool = false, forceReclaim: Bool = false, synchronous: Bool = true) throws -> PreparedDomainCommit? {
        let verifyLiveCount = requested || Self.verifyLive.load(ordering: .relaxed)
        guard var preparation = try context(working, policy: policy, synchronous: synchronous) else { return nil }
        // Q4 preflight above uses the current batch. Only after every domain's
        // budget admission does a timed flush change this file's allocation view.
        if kind == .file, try pager.beforeCommitTiming(synchronous: synchronous) {
            guard let refreshed = try context(working, policy: policy, synchronous: synchronous) else { return nil }; preparation = refreshed
        }
        let (previous, free, layout, live) = preparation
        let codec = pager.codec
        let mustWrite = kind == .file && (!synchronous || pager.isRemote)
        let body = try DomainCommitPlanner.write(working, highWater: free.highWater, free: free.reusableFree, entropy: entropy,
            deferral: layout.deferral, mustWrite: mustWrite)
        let written = Set(body.pages.map(\.index))
        guard written == layout.written, body.allocation.highWater == layout.allocation.highWater,
              body.kept == layout.kept, body.keptChains == layout.keptChains else {
            throw JedError.corruption("commit layout disagrees with serialized pages")
        }
        let bytes = Dictionary(uniqueKeysWithValues: body.pages.map { ($0.index, $0.bytes) })
        func read(_ reference: PageReference) throws -> [UInt8] {
            if let stored = bytes[reference.index] { return try codec.openBody(pageIndex: reference.index, sealed: stored, expectedTag: reference.tag) }
            return try pager.readBody(reference)
        }
        let consumed = Set(free.reusableFree).subtracting(body.allocation.remaining)
        let remaining = free.persistedFree.filter { !consumed.contains($0) }
        let incremental = kind == .file && !pager.isRemote
        let rebuildDue = incremental
            ? IncrementalReclaim.due(meta: pager.selected.meta, free: free.persistedFree.count,
                chain: previous.freeChain.count, held: previous.reclaim.held.count)
            : previous.liveAtCompaction == 0 || DomainCommitPlanner.reclaimDue(pageCount: body.allocation.highWater, free: remaining.count, live: previous.liveAtCompaction)
        let reclaim = policy.reclaimAllowed && policy.oldestPinnedVersion >= body.snapshot.txid && (forceReclaim || rebuildDue)
        var nextReclaim = previous.reclaim
        nextReclaim.generations.removeAll { $0.txid <= policy.oldestPinnedVersion }
        var listed: Set<UInt32> = [], held: Set<UInt32> = []
        if incremental {
            listed = try PageReachability.orphanIDs(previous.snapshot, kept: body.kept,
                keptChains: body.keptChains, pageCount: free.highWater)
            listed.subtract(layout.deferral.retained); listed.subtract(layout.catalogRetained)
            if previous.reclaim.known {
                listed.formUnion(try previous.snapshot.retiredGistPages(retaining: body.gistPages, pageCount: free.highWater))
                listed.formUnion(pager.selected.chain)
            }
            listed.formUnion(previous.freeChain)
            if free.pending.isEmpty { listed.formUnion(previous.reclaim.held); nextReclaim.held = [] }
            else {
                held = listed.intersection(free.pending.map(\.pageIndex)); listed.subtract(held)
                nextReclaim.held.formUnion(held)
            }
        }
        var reached: Set<UInt32>?
        if reclaim || verifyLiveCount {
            let gist = try body.snapshot.gistPages(pageCount: body.allocation.highWater, read: read)
            reached = try PageReachability.collect(body.snapshot, catalogPages: [], gistPages: Array(gist),
                pageCount: body.allocation.highWater, read: read)
            if verifyLiveCount, reached!.count != Int(live) { throw JedError.corruption("live-page delta disagrees with reachability") }
        }
        var persist = Set(remaining).union(listed).sorted(), liveAtCompaction = previous.liveAtCompaction, generation = previous.freeGeneration
        if reclaim {
            var protected = reached!; protected.formUnion(written)
            liveAtCompaction = UInt32(protected.count)
            protected.formUnion(free.pending.map(\.pageIndex))
            persist = (codec.firstBodyPage..<body.allocation.highWater).filter { !protected.contains($0) }
            generation = body.snapshot.txid
            nextReclaim.generations = []
            nextReclaim.tolerated = 0
        } else if incremental && !listed.isEmpty {
            nextReclaim.generations.append(FreePageGeneration(txid: body.snapshot.txid, pages: listed))
        }
        nextReclaim.known = true
        var freeChain: [UInt32] = []
        let prepared: PreparedPageCommit
        if kind == .file {
            let allocation = try CommitAllocation.plan(persist: persist, safe: Array(body.allocation.remaining),
                highWater: body.allocation.highWater, dirtyCount: body.pages.count, pendingCount: free.pending.count,
                truncate: free.pending.isEmpty && policy.reclaimAllowed,
                codec: StampedPageCodec(base: codec, txid: body.snapshot.txid), entropy: entropy)
            freeChain = allocation.freeList.pages.map(\.index)
            prepared = try pager.prepare(body: body.pages + allocation.freeList.pages, root: body.root,
                pageCount: allocation.freeList.highWater, freeList: allocation.freeList.head, livePages: live,
                // A page client keeps no free page the file does not list
                // (README §6.4): a one-entry list writes no chain.
                freePages: pager.isRemote && allocation.freeList.pages.isEmpty ? [] : allocation.freeList.entries,
                manifestPages: allocation.manifestIDs,
                reuseAllowed: policy.oldestPinnedVersion >= previous.freeGeneration, entropy: entropy,
                initialStage: PageWriteStage(count: body.pages.count, highWater: body.allocation.highWater), remaps: body.remaps)
        } else {
            prepared = try pager.prepareMemory(body: body.pages, root: body.root, pageCount: body.allocation.highWater,
                freePages: persist, reuseAllowed: policy.oldestPinnedVersion >= previous.freeGeneration,
                reusablePages: free.reusableFree)
        }
        if incremental && !previous.reclaim.known {
            nextReclaim.tolerated = max(0, IncrementalReclaim.leaked(meta: prepared.manifest.meta,
                free: prepared.freePages.count, chain: freeChain.count, held: nextReclaim.held.count))
        }
        return PreparedDomainCommit(identity: working.identity, pages: prepared, snapshot: body.snapshot,
            catalogPages: body.catalogPages, gistPages: body.gistPages, livePages: live,
            freeGeneration: generation, liveAtCompaction: liveAtCompaction, written: written, reclaim: nextReclaim, freeChain: freeChain)
    }

    /// The writer lease stays held across staging, main persistence and root
    /// publication. Dropping this result abandons bytes in otherwise free slots.
    /// A staged snapshot must not become reader-visible before adoption.
    func stageMemory(_ plan: PreparedDomainCommit) throws -> StagedDomainCommit {
        try state.withLock { current in
            guard kind == .memory, plan.identity === current.snapshot.identity,
                  plan.pages.baseTxid == current.snapshot.txid else {
                throw JedError("55006", "invalid or obsolete memory domain stage")
            }
        }
        // The temporary host may spill its current bytes before staging. This
        // happens after every group precheck and before the durable file phase.
        // No storage mutex is held across the host copy or its cache resize.
        let hook = memoryStageHook.withLock { $0 }
        try hook?(plan.pages.manifest.meta.pageCount)
        return try state.withLock { current in
            guard kind == .memory, plan.identity === current.snapshot.identity,
                  plan.pages.baseTxid == current.snapshot.txid else {
                throw JedError("55006", "invalid or obsolete memory domain stage")
            }
            pool.invalidate(Set(plan.pages.body.map(\.index)))
            let pages = try pager.stageMemory(plan.pages)
            var stagedPlan = plan
            stagedPlan.snapshot.finishPersistence(written: plan.written)
            return StagedDomainCommit(plan: stagedPlan, pages: pages)
        }
    }

    /// Adoption installs accounting only, after the durable domain succeeds.
    /// Registry publication remains the coordinator's atomic operation.
    func adoptMemory(_ staged: StagedDomainCommit) throws -> DomainSnapshot {
        try state.withLock { current in
            let plan = staged.plan
            guard kind == .memory, plan.identity === current.snapshot.identity,
                  plan.pages.baseTxid == current.snapshot.txid else {
                throw JedError("55006", "invalid or obsolete memory domain adoption")
            }
            try pager.adoptMemory(staged.pages)
            current = DomainStorageState(snapshot: plan.snapshot, catalogPages: plan.catalogPages,
                gistPages: plan.gistPages, livePages: plan.livePages, liveAtCompaction: plan.liveAtCompaction,
                freeGeneration: plan.freeGeneration, lastWritten: plan.written, catalogKnown: true, repairCatalogPages: plan.catalogPages.count, reclaim: plan.reclaim, freeChain: plan.freeChain)
            return current.snapshot
        }
    }

    /// Called while the owning memory core's commit boundary is held. All
    /// failure checks precede another domain's durable point.
    func admitMemory(_ staged: StagedDomainCommit) throws -> AdmittedMemoryDomainCommit {
        try state.withLock { current in
            let plan = staged.plan
            guard kind == .memory, plan.identity === current.snapshot.identity,
                  plan.pages.baseTxid == current.snapshot.txid else {
                throw JedError("55006", "invalid or obsolete staged memory domain")
            }
            return try AdmittedMemoryDomainCommit(plan: plan, pages: pager.admitMemory(staged.pages))
        }
    }
    /// Nonthrowing after pre-admission. The caller retains the same memory
    /// commit boundary and writer lease throughout durable commit/publication.
    func finishMemory(_ admitted: AdmittedMemoryDomainCommit) -> DomainSnapshot {
        state.withLock { current in
            pager.finishMemory(admitted.pages)
            current = admitted.accounting
            return current.snapshot
        }
    }

    func persistRemote(_ plan: PreparedDomainCommit) throws -> DomainSnapshot {
        try state.withLock { current in
            guard plan.identity === current.snapshot.identity, plan.pages.baseTxid == current.snapshot.txid else {
                throw JedError("08006", "remote domain commit is obsolete")
            }
            pool.invalidate(Set(plan.pages.body.map(\.index)).union(plan.pages.manifest.pages.map(\.pageIndex)))
            try pager.adoptRemoteCommit(plan.pages)
            var snapshot = plan.snapshot
            snapshot.finishPersistence(written: plan.written,
                remotePages: Dictionary(uniqueKeysWithValues: plan.pages.body.map { ($0.index, $0.bytes) }))
            current = DomainStorageState(snapshot: snapshot, catalogPages: plan.catalogPages,
                gistPages: plan.gistPages, livePages: plan.livePages, liveAtCompaction: plan.liveAtCompaction,
                freeGeneration: plan.freeGeneration, lastWritten: plan.written, catalogKnown: true, repairCatalogPages: plan.catalogPages.count, reclaim: plan.reclaim, freeChain: plan.freeChain)
            return current.snapshot
        }
    }

    /// Storage publication precedes DatabaseCore's registry-protected root swap.
    /// A fallback reader pinned in that interval is counted before the next reuse.
    func persist(_ plan: PreparedDomainCommit, synchronous: Bool = true,
                 syncDirectory: () throws -> Void = {}) throws -> DomainSnapshot {
        try state.withLock { current in
            guard plan.identity === current.snapshot.identity, plan.pages.baseTxid == current.snapshot.txid else {
                throw JedError("55006", "prepared domain commit is obsolete")
            }
            let invalidated = Set(plan.pages.body.map(\.index)).union(plan.pages.manifest.pages.map(\.pageIndex))
            pool.invalidate(invalidated)
            if kind == .file {
                try pager.commit(plan.pages, synchronous: synchronous) {
                    try durableDirectorySync(); try syncDirectory()
                }
            }
            else { try pager.commitMemory(plan.pages) }
            var snapshot = plan.snapshot
            snapshot.finishPersistence(written: plan.written)
            current = DomainStorageState(snapshot: snapshot, catalogPages: plan.catalogPages,
                gistPages: plan.gistPages, livePages: plan.livePages, liveAtCompaction: plan.liveAtCompaction,
                freeGeneration: plan.freeGeneration, lastWritten: plan.written, catalogKnown: true, repairCatalogPages: plan.catalogPages.count, reclaim: plan.reclaim, freeChain: plan.freeChain)
            return current.snapshot
        }
    }
}
