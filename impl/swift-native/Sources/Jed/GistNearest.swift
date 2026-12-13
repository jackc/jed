/// A retained plan contains only registration and expression identities. The
/// probe, prepared lower bound, queues and page references are per execution.
internal struct GistNearest {
    let index: SQLText
    let strategy: HostGistOpclass.Ordering
    let probe: ResolvedExpression
    let count: Int64

    static func resolve(_ plan: SelectPlan, settings: SessionSettings, context: ExpressionContext) -> GistNearest? {
        guard let table = plan.sourceTable, let snapshot = plan.sourceSnapshot, let store = plan.store,
              plan.sourceDomain.map(DomainNames.isAttachment) != true, plan.relation == nil,
              !plan.distinct, plan.distinctOn == nil, plan.window == nil, plan.aggregation == nil,
              let limit = plan.limit, limit > 0, plan.offset <= Int64.max - limit,
              let first = plan.order.first, !first.descending, !first.nullsFirst,
              case .call(let call) = first.expression.node, call.hostOperator, call.arguments.count == 2,
              call.nullBehavior == "propagates", FunctionResolver.text(call.metadata.metadata, "volatility") == "immutable",
              plan.order.count - 1 <= table.primaryKey.count,
              plan.predicate.map({ PushdownSafety.predicate($0, parameters: settings.planningParameters,
                  planningProbe: settings.planningProbe) }) ?? true else { return nil }
        for (offset, term) in plan.order.dropFirst().enumerated() {
            let column = table.primaryKey[offset]
            guard !term.descending, case .column(column) = term.expression.node,
                  (term.type.collation?.description ?? "C") == (store.tree.types[column].collation?.description ?? "C") else { return nil }
        }
        for index in table.indexes.sorted(by: { $0.name < $1.name }) where index.kind == 2 && index.keys.count == 1 && index.predicate == nil {
            guard let host = snapshot.gistTrees[index.name]?.opclasses.first?.host, !host.ordering.isEmpty else { continue }
            var ordinary = index; ordinary.kind = 0
            let definition: OrderedIndexPlan
            do {
                try CatalogEnvironment.checkIndex(index, table: table, image: snapshot.catalog, environment: settings.environment,
                    borrowedTypes: snapshot.borrowedTypes, rowTypes: store.tree.types)
                definition = try OrderedIndexPlan.resolve(table: table, index: ordinary, snapshot: snapshot,
                    settings: settings, context: context, orderedKeys: false)
            } catch { continue }
            for side in 0...1 where ExpressionIdentity.sameIndexKey(definition.keys[0], call.arguments[side]) {
                let operand = call.arguments[1 - side]
                let symbol: String, function: UInt64
                if side == 0, let id = call.hostID { symbol = call.name; function = id }
                else {
                    guard let reversed = GistScanPlan.commutator(call),
                          let op = settings.environment.hosts.operators(reversed).first(where: {
                              $0.left.type == call.arguments[1].type?.type && $0.right.type == operand.type?.type
                          }) else { continue }
                    symbol = reversed; function = op.function
                }
                guard let strategy = host.ordering.first(where: { $0.symbol == symbol && $0.function == function }) else { continue }
                if case .outerColumn = operand.node {} else {
                    guard FunctionResolver.isConstant(operand), PushdownSafety.value(operand) else { continue }
                }
                return GistNearest(index: index.name, strategy: strategy, probe: operand, count: limit + plan.offset)
            }
        }
        return nil
    }

    static func selected(_ plan: SelectPlan, parameters: [SQLValue]?, context: ExpressionContext) throws -> GistNearest? {
        guard let choice = plan.gistNearest,
              try !plan.scan.hasKnownContradiction(parameters: parameters, collatedKey: context.collatedKey, planningProbe: context.planningProbe) else { return nil }
        if let access = plan.chosenAccess, case .full = access.path { return choice }
        return plan.chosenAccess == nil && plan.scan.accessPredicate == nil ? choice : nil
    }

    private struct Item {
        let distance: Double
        let key: [UInt8]
        var node: GistNode?
        var depth = 0
        var serial = 0
        var row: [SQLValue]?
        var bytes: Int64 { GeneratedSpec.memoryEntry + Int64(key.count) + (row.map { MemorySizes.row($0) } ?? 0) }
        // SQL sorts every NaN after +infinity and treats both zeros as equal.
        static func less(_ a: Double, _ b: Double) -> Bool { a < b || (!a.isNaN && b.isNaN) }
        static func before(_ a: Item, _ b: Item) -> Bool {
            if less(a.distance, b.distance) { return true }
            if less(b.distance, a.distance) { return false }
            if (a.node == nil) != (b.node == nil) { return a.node != nil }
            return a.node == nil ? a.key.lexicographicallyPrecedes(b.key) : a.serial < b.serial
        }
    }
    private struct Queue {
        let maximum: Bool
        var items: [Item] = []
        func precedes(_ a: Item, _ b: Item) -> Bool { maximum ? Item.before(b,a) : Item.before(a,b) }
        mutating func add(_ item: Item, meter: CostMeter) throws {
            try meter.reserveQuery(item.bytes)
            var child = items.count
            items.append(item)
            while child > 0 {
                let parent = (child - 1) / 2
                if !precedes(items[child], items[parent]) { break }
                items.swapAt(parent, child); child = parent
            }
        }
        @discardableResult mutating func pop(_ meter: CostMeter) -> Item {
            items.swapAt(0, items.count - 1)
            let item = items.removeLast()
            meter.resources.query.release(item.bytes)
            var parent = 0
            while parent < items.count / 2 {
                var child = parent * 2 + 1
                if child + 1 < items.count, precedes(items[child + 1], items[child]) { child += 1 }
                if !precedes(items[child], items[parent]) { break }
                items.swapAt(child, parent); parent = child
            }
            return item
        }
        mutating func clear(_ meter: CostMeter) {
            while let value = items.popLast() { meter.resources.query.release(value.bytes) }
        }
    }

    func gather(_ plan: SelectPlan, context: ExpressionContext, emit: ([SQLValue]) throws -> Void) throws {
        guard let store = plan.store, let tree = plan.sourceSnapshot?.gistTrees[index] else { throw JedError.corruption("missing nearest GiST tree") }
        let meter = context.meter
        var unmetered = context
        unmetered.meter = CostMeter(resources: meter.resources, cancellation: meter.cancellation)
        unmetered.scalar.meter = unmetered.meter
        let value = try unmetered.evaluate(probe)
        let check = value.isNull ? nil : strategy.prepare(value)
        let visits = GistVisit(meter: meter)
        var open = Queue(maximum: false), winners = Queue(maximum: true)
        defer { visits.release(); open.clear(meter); winners.clear(meter) }
        var serial = 0
        func bound(_ parts: [GistBound], child: Bool) throws -> Double {
            guard let first = parts.first, case .host(let bytes) = first else { throw JedError.corruption("invalid GiST distance bound") }
            if child && bytes.isEmpty { return -.infinity }
            meter.charge(1)
            guard let lower = check?(bytes), !lower.isNaN else { return -.infinity }
            return lower
        }
        func read(_ record: PackedRecord) throws -> ([SQLValue], Double?)? {
            meter.charge(1); try meter.step()
            let input = ScanRecord(record, types: store.tree.types, pager: store.tree.pool?.pager)
            var row = Array(repeating: SQLValue.null, count: store.tree.types.count)
            for i in plan.touched { row[i] = try input.value(i) }
            var frame = context; frame.column = input.value
            if let predicate = plan.predicate, try !context.profile(plan.profileIdentity, .filter, { try frame.matches(predicate) }) { return nil }
            if value.isNull { return (row,nil) }
            let exact = try frame.evaluate(plan.order[0].expression)
            if case .f64(let bits) = exact { return (row,Double(bitPattern: bits)) }
            if exact.isNull { return (row,nil) }
            throw JedError("42804", "distance operator did not return f64")
        }
        if !value.isNull, let root = tree.start {
            try open.add(Item(distance: -.infinity, key: [], node: root, depth: 1), meter: meter)
        }
        while let next = open.items.first {
            if Int64(winners.items.count) == count, Item.less(winners.items[0].distance, next.distance) { break }
            try meter.step()
            let item = open.pop(meter)
            if let target = item.node {
                meter.charge(1)
                try visits.enter()
                let node = try visits.load(target, ops: tree.opclasses, depth: item.depth)
                if !node.isLeaf { meter.charge(GistTree.descentCost) }
                for child in node.children {
                    serial += 1
                    try open.add(Item(distance: try bound(child.bound, child: true), key: [], node: child, depth: item.depth + 1, serial: serial), meter: meter)
                }
                for entry in node.entries {
                    try open.add(Item(distance: try bound(entry.bound, child: false), key: entry.storageKey), meter: meter)
                }
                try meter.guardCost()
            } else {
                let point = try ScanCost.point(item.key, store: store, touched: plan.touched)
                meter.charge(point.units)
                guard let (row, exact) = try read(point.record), let exact else { continue }
                let winner = Item(distance: exact, key: item.key, row: row)
                if Int64(winners.items.count) == count {
                    guard Item.before(winner, winners.items[0]) else { continue }
                    winners.pop(meter)
                }
                try winners.add(winner, meter: meter)
            }
        }
        open.clear(meter); visits.release()
        var position: Int64 = 0
        winners.items.sort { Item.before($1, $0) }
        while let item = winners.items.popLast() {
            meter.resources.query.release(item.bytes)
            if position >= plan.offset, let row = item.row { try emit(row) }
            position += 1
        }
        if position < count {
            try ScanCost.charge(store, touched: plan.touched, meter: meter)
            var cursor = store.cursor(); defer { cursor.close() }
            while position < count, let record = try cursor.next() {
                guard let (row, exact) = try read(record), exact == nil else { continue }
                if position >= plan.offset { try emit(row) }
                position += 1
            }
        }
    }
}
