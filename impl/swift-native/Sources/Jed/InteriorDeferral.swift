/// Allocation-independent deferral/fold decision. Published tree nodes are never
/// changed: serialization builds a new resident skeleton over retained pages.
/// Steps 1–4 (format.md *Deferral*) run over the table and index trees; the
/// catalog tree (v56) is planned in a second step once the other trees are
/// allocated and the catalog is edited (`planCatalog`).
internal struct InteriorDeferral: Sendable {
    var entries: [PageRemap] = []
    var retained: Set<UInt32> = []
    var rewrite: Set<UInt32> = []
    var folding = false
    /// Deferral applies to this commit (a file domain).
    var enabled = false
    /// The list after steps 1–4: the kept entries and the additions.
    var planned: Set<RemapKey> = []
    /// The migration page `M` (0: none).
    var migrate: UInt32 = 0
    var capacity = 0

    static func trees(_ snapshot: DomainSnapshot) -> [BPlusTree] {
        snapshot.tables.keys.sorted().flatMap { name -> [BPlusTree] in
            let table = snapshot.catalog.tables.first { $0.name == name }!
            return [snapshot.tables[name]!.tree] + table.indexes.filter { $0.kind != 2 }
                .sorted { $0.name < $1.name }.map { snapshot.indexes[$0.name]!.tree }
        }
    }

    static func plan(_ snapshot: DomainSnapshot, previous: DomainStorageState, meta: MetaPage,
                     free: [UInt32], enabled: Bool, synchronous: Bool) -> InteriorDeferral {
        var result = InteriorDeferral(entries: meta.remaps)
        result.enabled = enabled
        result.capacity = PageRemap.capacity(pageSize: meta.pageSize, encrypted: meta.encrypted)
        var kept: Set<UInt32> = [], additions: Set<RemapKey> = []
        let migrate = meta.pageCount >= 3 && free.last != meta.pageCount - 1 && free.contains(where: { $0 < meta.pageCount - 1 })
            ? meta.pageCount - 1 : 0
        result.migrate = migrate
        func visit(_ child: TreeChild) -> Bool {
            if let reference = child.reference { kept.insert(reference.index); return false }
            guard case .resident(let node) = child, !node.isLeaf else { return true }
            var moved: [Int] = []
            for (slot, child) in node.children.enumerated() { if visit(child) { moved.append(slot) } }
            guard enabled, let origin = node.origin, origin.index != migrate else { return true }
            result.retained.insert(origin.index)
            for slot in moved { additions.insert(RemapKey(parent: origin.index, slot: UInt16(slot))) }
            return false
        }
        for tree in trees(snapshot) { if let root = tree.root { _ = visit(root) } }
        var retired: Set<UInt32> = []
        func retire(_ child: TreeChild) {
            guard let reference = child.reference, !kept.contains(reference.index),
                  case .resident(let node) = child, !node.isLeaf else { return }
            if !result.retained.contains(reference.index) { retired.insert(reference.index) }
            for child in node.children { retire(child) }
        }
        for tree in trees(previous.snapshot) { if let root = tree.root { retire(root) } }
        result.entries.removeAll { retired.contains($0.parent) }
        let keys = Set(result.entries.map { RemapKey(parent: $0.parent, slot: $0.slot) }).union(additions)
        if !enabled || keys.count > result.capacity {
            result.folding = true; result.entries = []; result.retained = []
            let stale = Set(meta.remaps.map(\.parent))
            func fold(_ child: TreeChild) -> Bool {
                guard case .resident(let node) = child, !node.isLeaf else { return false }
                var changed = node.reference.map { stale.contains($0.index) } ?? false
                for child in node.children { if fold(child) { changed = true } }
                if changed, let reference = node.reference { result.rewrite.insert(reference.index) }
                return changed
            }
            // A fold writes the catalog tree's stale interiors fresh too.
            var folded = trees(snapshot)
            if let catalog = snapshot.catalogTree { folded.append(catalog) }
            for tree in folded { if let root = tree.root { _ = fold(root) } }
        } else {
            result.planned = keys
        }
        return result
    }

    /// The catalog tree's second planning step (format.md *Deferral* steps
    /// 6–7): its dirty interiors take the retention rule; the entries of a
    /// committed catalog parent the commit retires leave the list; and if the
    /// catalog's entries would take the list past capacity, the catalog tree
    /// retains nothing and the other trees keep their plan. Returns the plan
    /// for serializing the catalog tree and the parents whose entries leave.
    func planCatalog(_ tree: BPlusTree, previous: BPlusTree?) -> (deferral: InteriorDeferral, dropped: Set<UInt32>) {
        guard enabled, !folding else { return (self, []) }
        var result = self
        var kept: Set<UInt32> = [], retain: Set<UInt32> = [], additions: Set<RemapKey> = []
        func visit(_ child: TreeChild) -> Bool {
            if let reference = child.reference { kept.insert(reference.index); return false }
            guard case .resident(let node) = child, !node.isLeaf else { return true }
            var moved: [Int] = []
            for (slot, child) in node.children.enumerated() { if visit(child) { moved.append(slot) } }
            guard let origin = node.origin, origin.index != migrate else { return true }
            retain.insert(origin.index)
            for slot in moved { additions.insert(RemapKey(parent: origin.index, slot: UInt16(slot))) }
            return false
        }
        if let root = tree.root { _ = visit(root) }
        var reached: Set<UInt32> = []
        func retire(_ child: TreeChild) {
            guard let reference = child.reference, !kept.contains(reference.index),
                  case .resident(let node) = child, !node.isLeaf else { return }
            reached.insert(reference.index)
            for child in node.children { retire(child) }
        }
        if let root = previous?.root { retire(root) }
        let dropped = reached.subtracting(retain)
        let keys = planned.filter { !dropped.contains($0.parent) }
        if keys.union(additions).count > capacity {
            result.entries.removeAll { reached.contains($0.parent) }
            result.planned = planned.filter { !reached.contains($0.parent) }
            return (result, reached)
        }
        result.entries.removeAll { dropped.contains($0.parent) }
        result.planned = keys.union(additions)
        result.retained.formUnion(retain)
        return (result, dropped)
    }
}

internal struct RemapKey: Hashable, Sendable {
    let parent: UInt32
    let slot: UInt16
}
