/// A visited set is local to one traversal. Even resident nodes occupy an
/// entry, so query memory and cost are independent of page residency.
internal final class GistVisit {
    let meter: CostMeter?
    var pages: Set<UInt32> = []
    private var held: Int64 = 0
    init(meter: CostMeter?) { self.meter = meter }
    func enter() throws {
        let bytes = GeneratedSpec.memoryEntry + 4
        try meter?.reserveQuery(bytes)
        held += bytes
    }
    func release() {
        meter?.resources.query.release(held)
        held = 0; pages.removeAll()
    }
    func load(_ target: GistNode, ops: [GistOpclass], depth: Int) throws -> GistNode {
        guard depth <= GistTree.maximumDepth else { throw JedError.corruption("excessively deep GiST") }
        guard let source = target.reference else { return target }
        return try source.node(ops: ops, bound: target.bound, depth: depth, visited: &pages)
    }
}

extension GistTree {
    static let descentCost = GeneratedSpec.costs.first { $0.id == "gist_descent" }!.weight
    var start: GistNode? { root ?? source.map { GistNode(reference: $0) } }

    /// Exact removal uses only containment. An opaque host cover can prune
    /// only when the registered union is canonical (host-types.md §7.1).
    private func covers(_ outer: [GistBound], _ inner: [GistBound]) throws -> Bool {
        for i in opclasses.indices where !opclasses[i].isHost {
            let merged = try opclasses[i].union(outer[i], inner[i])
            if try opclasses[i].compare(outer[i], merged) != 0 { return false }
        }
        for i in opclasses.indices where opclasses[i].host?.canonicalUnion == true {
            guard case .host(let cover) = outer[i], !cover.isEmpty else { continue }
            if case .host(let merged) = try opclasses[i].union(outer[i], inner[i]), merged != cover { return false }
        }
        return true
    }

    /// Copy only the successful path. All untouched slots retain their
    /// reference, including the authentication tag, through the next commit.
    func edit(_ key: [UInt8], inserting: Bool, capacity: Int, meter: CostMeter?) throws -> GistTree {
        let entry = try GistEntry.decode(key, opclasses: opclasses)
        let visits = GistVisit(meter: meter)
        defer { visits.release() }
        let payload = Int64(capacity)
        func enter(_ target: GistNode?, depth: Int) throws -> GistNode? {
            meter?.charge(1); try meter?.step()
            try meter?.reserveQuery(payload)
            do {
                try visits.enter()
                guard let target else { return nil }
                let node = try visits.load(target, ops: opclasses, depth: depth)
                if !node.isLeaf { meter?.charge(Self.descentCost); try meter?.step() }
                return node
            } catch { meter?.resources.query.release(payload); throw error }
        }
        func ordered(_ nodes: [GistNode]) throws -> [GistNode] {
            try nodes.sorted { try GistTuple.compare($0.bound, $1.bound, ops: opclasses) < 0 }
        }
        // nil is a miss. An empty replacement removes a child.
        func descend(_ target: GistNode?, depth: Int) throws -> [GistNode]? {
            let loaded = try enter(target, depth: depth)
            defer { meter?.resources.query.release(payload) }
            guard let node = loaded else {
                return inserting ? [try GistNode(entries: [entry], opclasses: opclasses)] : nil
            }
            if node.isLeaf {
                var rows = node.entries
                let index = try rows.firstIndex { try $0.storageKey == entry.storageKey && $0.leafKey(opclasses: opclasses) == key }
                if inserting {
                    guard index == nil else { throw JedError.corruption("duplicate GiST leaf entry") }
                    rows.append(entry)
                    try rows.sort { try Self.entryLess($0, $1, ops: opclasses) }
                } else {
                    guard let index else { return nil }
                    rows.remove(at: index)
                    if rows.isEmpty { return [] }
                }
                let split = rows.count > Self.fanout ? (rows.count + 1) / 2 : rows.count
                var result = [try GistNode(entries: Array(rows[..<split]), opclasses: opclasses, predecessor: node.predecessor)]
                if split < rows.count { result.append(try GistNode(entries: Array(rows[split...]), opclasses: opclasses)) }
                return result
            }
            var children = node.children
            var selected = 0
            if inserting {
                var best: [UInt8]?
                for index in children.indices {
                    let merged = try GistTuple.union(children[index].bound, entry.bound, ops: opclasses)
                    let bytes = try GistTuple.encode(merged, ops: opclasses)
                    if best == nil || bytes.lexicographicallyPrecedes(best!) { selected = index; best = bytes }
                }
            }
            for index in children.indices {
                if inserting {
                    if index != selected { continue }
                } else if try !covers(children[index].bound, entry.bound) { continue }
                guard let replacement = try descend(children[index], depth: depth + 1) else { continue }
                if replacement.isEmpty {
                    children.remove(at: index)
                    if children.isEmpty { return [] }
                } else {
                    children[index] = replacement[0]
                    if replacement.count > 1 { children.append(replacement[1]) }
                }
                children = try ordered(children)
                let split = children.count > Self.fanout ? (children.count + 1) / 2 : children.count
                var result = [try GistNode(children: Array(children[..<split]), opclasses: opclasses, predecessor: node.predecessor)]
                if split < children.count { result.append(try GistNode(children: Array(children[split...]), opclasses: opclasses)) }
                return result
            }
            return nil
        }
        guard let nodes = try descend(start, depth: 1) else { return self }
        visits.release()
        var top = nodes.count > 1 ? try GistNode(children: ordered(nodes), opclasses: opclasses) : nodes.first
        if !inserting {
            var depth = 1
            while let node = top, node.children.count == 1 {
                depth += 1
                top = try enter(node.children[0], depth: depth)
                meter?.resources.query.release(payload)
            }
        }
        return GistTree(opclasses: opclasses, root: top)
    }
}
