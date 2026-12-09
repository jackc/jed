/// The backward secondary-index walk (indexes.md §11.1): backward over tie
/// groups — runs of entries whose key bytes before the storage-key suffix are
/// equal — and forward within each, so ties still break PK-ascending as the
/// eager stable sort does. A reverse cursor finds a group's highest entry and
/// runs on to the first entry of the next group; a forward range scan
/// `[group prefix, highest entry]` then emits the group. Only two keys are
/// held, never a group's rows.
internal struct TieGroupCursor {
    private let store: TableStore
    private let intervals: [ScanInterval]
    private let types: [TypeDescriptor]
    private let options: [UInt8]
    private var position = 0
    private var reverse: TreeCursor?
    private var pending: [UInt8]?
    private var group: TreeCursor?

    /// `intervals` in ascending order; they are taken high to low. A bound
    /// never splits a tie group.
    init(store: TableStore, intervals: [ScanInterval], types: [TypeDescriptor], options: [UInt8]) {
        self.store = store; self.intervals = intervals.reversed(); self.types = types; self.options = options
    }
    mutating func next() throws -> PackedRecord? {
        while true {
            if group != nil {
                if let row = try group?.next() { return row }
                group?.close(); group = nil
            }
            let highest: [UInt8]
            if let held = pending { highest = held; pending = nil }
            else {
                if reverse == nil {
                    guard position < intervals.count else { return nil }
                    let interval = intervals[position]; position += 1
                    reverse = store.cursor(lower: interval.lower, upper: interval.upper, descending: true)
                }
                guard let entry = try reverse?.next() else { reverse?.close(); reverse = nil; continue }
                highest = entry.key
            }
            let prefix = Array(highest.prefix(try IndexKeyBoundary.prefix(highest, types: types, options: options).count))
            while let entry = try reverse?.next() {
                if !entry.key.starts(with: prefix) { pending = entry.key; break }
            }
            if pending == nil { reverse?.close(); reverse = nil }
            group = store.cursor(lower: TreeBound(prefix), upper: TreeBound(highest), descending: false)
        }
    }
    mutating func close() {
        reverse?.close(); reverse = nil; group?.close(); group = nil; pending = nil; position = intervals.count
    }
}
