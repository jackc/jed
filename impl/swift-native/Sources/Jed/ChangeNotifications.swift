import Foundation
import Synchronization

/// One database's share of a commit, as the commit hook receives it
/// (spec/design/change-notifications.md §2).
public struct CommitEvent: Sendable, Equatable {
    /// `main` or the attachment's name.
    public let database: String
    /// The database's txid after the commit.
    public let txid: UInt64
    /// The tables and materialized views the commit changed, sorted by bytes;
    /// nil when the handle could not learn them (another process's commit).
    public let tables: [String]?
    /// The commit changed the database's catalog; true when `tables` is nil.
    public let schemaChanged: Bool
    public init(database: String, txid: UInt64, tables: [String]?, schemaChanged: Bool) {
        self.database = database; self.txid = txid; self.tables = tables
        self.schemaChanged = schemaChanged || tables == nil
    }
}

/// A local commit's event before its txid is known.
internal struct PendingCommitEvent: Sendable {
    let database: String
    let tables: [String]
    let schemaChanged: Bool
}

/// A commit's table set as `commit_end` and `commit_notice` carry it
/// (spec/pageservice/README.md §3.5).
internal struct CommitTableSet: Sendable, Equatable {
    static let schemaChangedFlag: UInt8 = 1
    static let tablesUnknownFlag: UInt8 = 2
    var flags: UInt8
    var tables: [String]
    static let unknown = CommitTableSet(flags: schemaChangedFlag | tablesUnknownFlag, tables: [])
    var known: Bool { flags & Self.tablesUnknownFlag == 0 }
    var schemaChanged: Bool { flags & Self.schemaChangedFlag != 0 }

    /// The wire form of a local commit's event: unknown when a notice carrying
    /// it would exceed max_frame_length.
    init(_ event: PendingCommitEvent) {
        // code, request id, txid, flags and the list count.
        var size = 1 + 4 + 8 + 1 + 4
        for table in event.tables { size += 4 + table.utf8.count }
        if size > PageServiceProtocol.maxFrameLength { self = .unknown; return }
        flags = event.schemaChanged ? Self.schemaChangedFlag : 0
        tables = event.tables
    }
    init(flags: UInt8, tables: [String]) { self.flags = flags; self.tables = tables }

    /// Check C's table-set rule: names strictly ascending by bytes, none
    /// empty, and none when the set is unknown; reserved flag bits are zero.
    func validate() throws {
        guard flags & ~UInt8(3) == 0 else { throw PageServiceProtocol.violation("commit table set has reserved flag bits") }
        if !known, !tables.isEmpty { throw PageServiceProtocol.violation("commit_end lists tables for an unknown table set") }
        for table in tables where table.isEmpty { throw PageServiceProtocol.violation("commit_end lists an empty table name") }
        for index in tables.indices.dropFirst() {
            guard Array(tables[index - 1].utf8).lexicographicallyPrecedes(Array(tables[index].utf8)) else {
                throw PageServiceProtocol.violation("commit_end's table set is not strictly ascending")
            }
        }
    }
}

/// A handle's notification state (change-notifications.md §4) behind one lock,
/// with its fast-path flag: a handle without a hook tests one atomic.
internal final class CommitNotifier: Sendable {
    typealias Hook = @Sendable (CommitEvent) throws -> Void
    private struct State {
        var hook: Hook?
        var queue: [CommitEvent] = []
        var delivering = false
        /// Per database, the newest txid the hook has been (or will be) told of.
        var seen: [String: UInt64] = [:]
        /// The connection whose watch covers main (0: none).
        var watcher: UInt64 = 0
    }
    private let on = Atomic<Bool>(false)
    private let state = Mutex(State())

    var enabled: Bool { on.load(ordering: .acquiring) }

    /// Installs, replaces or removes the hook. A new hook starts from
    /// `current`; removing it discards the queue.
    func setHook(_ hook: Hook?, current: [(String, UInt64)]) {
        state.withLock { state in
            state.queue = []; state.seen = [:]; state.watcher = 0
            if hook != nil { for (name, txid) in current { state.seen[name] = txid } }
            state.hook = hook
            on.store(hook != nil, ordering: .releasing)
        }
    }
    func attached(_ name: String, txid: UInt64) {
        guard enabled else { return }
        state.withLock { $0.seen[name] = txid }
    }
    func detached(_ name: String) {
        guard enabled else { return }
        state.withLock { _ = $0.seen.removeValue(forKey: name) }
    }
    /// A commit the hook is not told of (a maintenance commit, a compaction)
    /// moved `database` to `txid`: no later begin reports it.
    func advanced(_ database: String, txid: UInt64) {
        guard enabled else { return }
        state.withLock { state in if txid > state.seen[database, default: 0] { state.seen[database] = txid } }
    }
    /// Queues a local commit's events once durable, before its roots are
    /// visible. An event already reported at its txid is dropped.
    func committed(_ events: [PendingCommitEvent], txids: [UInt64]) {
        guard enabled, !events.isEmpty else { return }
        state.withLock { state in
            guard state.hook != nil else { return }
            for (event, txid) in zip(events, txids) where txid > state.seen[event.database, default: 0] {
                state.seen[event.database] = txid
                state.queue.append(CommitEvent(database: event.database, txid: txid, tables: event.tables,
                                               schemaChanged: event.schemaChanged))
            }
        }
    }
    /// Queues an event another process's commit produced (an owner's client
    /// commit, a watcher's notice), unless already told of `txid`.
    func foreign(_ database: String, txid: UInt64, set: CommitTableSet) {
        guard enabled else { return }
        state.withLock { state in
            guard state.hook != nil, txid > state.seen[database, default: 0] else { return }
            state.seen[database] = txid
            state.queue.append(CommitEvent(database: database, txid: txid, tables: set.known ? set.tables : nil,
                                           schemaChanged: set.schemaChanged))
        }
    }
    /// Main's watch took effect at `txid`. With `reportGap` (a reconnect) the
    /// commits up to it fold into one unknown-tables event.
    func watchStarted(txid: UInt64, reportGap: Bool, connection: UInt64) {
        guard enabled else { return }
        state.withLock { state in
            guard state.hook != nil else { return }
            state.watcher = connection
            guard txid > state.seen["main", default: 0] else { return }
            state.seen["main"] = txid
            if reportGap { state.queue.append(CommitEvent(database: "main", txid: txid, tables: nil, schemaChanged: true)) }
        }
    }
    func watchEnded() { state.withLock { $0.watcher = 0 } }
    func watchEnded(by connection: UInt64) {
        state.withLock { state in if state.watcher == connection { state.watcher = 0 } }
    }
    /// A begin pinned these databases (main first, then attachments by name):
    /// each newer than told of queues one unknown-tables event.
    func observed(_ pinned: [(String, UInt64)]) {
        guard enabled else { return }
        state.withLock { state in
            guard state.hook != nil else { return }
            for (name, txid) in pinned {
                if state.watcher != 0 && name == "main" { continue }
                guard let seen = state.seen[name] else { state.seen[name] = txid; continue }
                guard txid > seen else { continue }
                state.seen[name] = txid
                state.queue.append(CommitEvent(database: name, txid: txid, tables: nil, schemaChanged: true))
            }
        }
    }
    /// Delivers the queue on a thread of its own: events that arrive with no
    /// call to deliver them. A failing hook ends only this delivery.
    func deliverAsync() {
        guard enabled else { return }
        let idle = state.withLock { $0.delivering || $0.queue.isEmpty || $0.hook == nil }
        guard !idle else { return }
        Thread.detachNewThread { [self] in try? deliver() }
    }
    /// Delivers the queue one event at a time with no lock held, unless another
    /// delivery is in progress (it delivers these too). A throwing hook's error
    /// propagates; the events after it stay queued.
    func deliver() throws {
        guard enabled else { return }
        let start = state.withLock { state -> Bool in
            guard !state.delivering, !state.queue.isEmpty else { return false }
            state.delivering = true; return true
        }
        guard start else { return }
        var finished = false
        defer { if !finished { state.withLock { $0.delivering = false } } }
        while true {
            let next = state.withLock { state -> (Hook, CommitEvent)? in
                guard let hook = state.hook, !state.queue.isEmpty else {
                    state.queue = []; state.delivering = false; return nil
                }
                return (hook, state.queue.removeFirst())
            }
            guard let (hook, event) = next else { finished = true; return }
            try hook(event)
        }
    }
}

extension DomainSnapshot {
    /// The relations whose row store differs from `base`'s (§2.1), plus those
    /// created or dropped (a rename is both), sorted by bytes.
    func changedRelations(base: DomainSnapshot) -> [String] {
        var names: [String] = []
        for (name, store) in tables {
            if let old = base.tables[name], old.revision === store.revision { continue }
            names.append(name.description)
        }
        for name in base.tables.keys where tables[name] == nil { names.append(name.description) }
        return names.sorted { Array($0.utf8).lexicographicallyPrecedes(Array($1.utf8)) }
    }
    func pendingEvent(_ database: String, base: DomainSnapshot) -> PendingCommitEvent {
        PendingCommitEvent(database: database, tables: changedRelations(base: base),
                           schemaChanged: catalogRevision !== base.catalogRevision)
    }
}

/// A serving connection's unwritten commit notices (README §3.8). Pushed under
/// the registry lock that pins; written apart from the committing path by a
/// writer thread, or inline by the publishing thread (the simulator). The
/// connection's replies flush it first, so a watcher always reads a commit's
/// notice before any reply at or past that commit.
internal final class ServiceNoticeQueue: @unchecked Sendable {
    let connection: UInt64
    private let condition = NSCondition()
    private var notices: [(txid: UInt64, set: CommitTableSet)] = []
    private var stopped = false, writing = false
    private let inline: Bool
    /// Writes taken notices under the connection's send lock; false ends it.
    private let write: @Sendable (_ take: () -> [(txid: UInt64, set: CommitTableSet)]) -> Bool

    init(connection: UInt64, inline: Bool,
         write: @escaping @Sendable (_ take: () -> [(txid: UInt64, set: CommitTableSet)]) -> Bool) {
        self.connection = connection; self.inline = inline; self.write = write
    }
    func push(txid: UInt64, set: CommitTableSet) {
        condition.lock(); defer { condition.unlock() }
        guard !stopped else { return }
        notices.append((txid, set))
        if notices.count > PageServiceProtocol.maxQueuedNotices {
            notices = [(notices.last!.txid, .unknown)]
        }
    }
    /// Takes every queued notice; called under the connection's send lock.
    func take() -> [(txid: UInt64, set: CommitTableSet)] {
        condition.lock(); defer { condition.unlock() }
        let taken = notices; notices = []; return taken
    }
    func clear() { condition.lock(); notices = []; condition.unlock() }
    /// Writes the queue now (inline), or signals the writer thread.
    func wake() {
        if inline { _ = write(take) ; return }
        condition.lock(); condition.signal(); condition.unlock()
    }
    func startWriter() {
        guard !inline else { return }
        condition.lock()
        guard !writing, !stopped else { condition.unlock(); return }
        writing = true; condition.unlock()
        Thread.detachNewThread { [self] in
            while true {
                condition.lock()
                while notices.isEmpty && !stopped { condition.wait() }
                let done = stopped; condition.unlock()
                if done || !write(take) { return }
            }
        }
    }
    func stop() {
        condition.lock(); stopped = true; notices = []; condition.broadcast(); condition.unlock()
    }
}
