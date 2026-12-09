/// The 2BP01 dependent-object Detail (error-fields.md §9.11): PostgreSQL's
/// reportDependentObjects lists every object a drop would have to remove with
/// it, one `{dependent} depends on {referenced}` line each. The walk is
/// depth-first from the dropped object; siblings are ordered by their
/// description's bytes (PostgreSQL orders them by OID, §9.7); an object reached
/// twice is listed once, at its first place; at most 100 lines are listed.
internal struct DependentObjects {
    /// A table column the walk lists: the catalog it lives in and its ordinal.
    struct ColumnReference {
        let image: Int
        let table: CatalogTable
        let ordinal: Int
    }
    enum Kind { case leaf, view(SQLText), column(ColumnReference), domain(SQLText) }
    struct Object { let description: String; let kind: Kind }
    struct Edge { let object: Object; let via: String }

    /// The dropped object's own catalog first, then the temporary catalog
    /// whose private views and tables may read it.
    let images: [CatalogImage]
    var seen: Set<String>
    var lines: [String] = []
    /// The domains a DROP TYPE / DROP DOMAIN drops, which a listed domain's
    /// walk skips like the dropped one's.
    var dropping: Set<SQLText> = []

    init(images: [CatalogImage], roots: [String]) {
        self.images = images; seen = Set(roots)
    }

    static func quoted(_ name: SQLText) -> String { TextFunctions.quoteIdentifier(name).description }

    /// Siblings in description byte order, each followed at once by its own dependents.
    mutating func add(_ edges: [Edge]) {
        let sorted = edges.enumerated().sorted {
            let a = Array($0.element.object.description.utf8), b = Array($1.element.object.description.utf8)
            return a == b ? $0.offset < $1.offset : a.lexicographicallyPrecedes(b)
        }.map(\.element)
        for edge in sorted where seen.insert(edge.object.description).inserted {
            lines.append(edge.object.description + " depends on " + edge.via)
            switch edge.object.kind {
            case .leaf: break
            case .view(let name): add(viewDependents(name, via: edge.object.description))
            case .column(let column): add(columnDependents(column, via: edge.object.description))
            case .domain(let name): add(typeDependents(name))
            }
        }
    }

    /// The lines: at most 100, the rest summarized as PostgreSQL does; nil when none.
    var detail: String? {
        if lines.isEmpty { return nil }
        if lines.count <= 100 { return lines.joined(separator: "\n") }
        let rest = lines.count - 100
        return lines[..<100].joined(separator: "\n") + "\nand \(rest) other \(rest == 1 ? "object" : "objects") (see server log for list)"
    }

    // --- descriptions ----------------------------------------------------

    var views: [CatalogView] { images.flatMap(\.views) }
    func viewObject(_ view: CatalogView) -> Object {
        Object(description: (view.materialized ? "materialized view " : "view ") + Self.quoted(view.name), kind: .view(view.name))
    }
    /// A materialized view's table half is described as the materialized view.
    func relationWord(_ table: SQLText, image: Int) -> String {
        images[image].isMaterializedTable(table) ? "materialized view" : "table"
    }
    func columnObject(_ column: ColumnReference) -> Object {
        Object(description: "column \(column.table.columns[column.ordinal].name) of \(relationWord(column.table.name, image: column.image)) \(Self.quoted(column.table.name))",
               kind: .column(column))
    }
    static func constraint(_ name: SQLText, table: SQLText) -> Object {
        Object(description: "constraint \(name) on table \(quoted(table))", kind: .leaf)
    }
    static func defaultValue(_ column: SQLText, relation: String, _ name: SQLText) -> String {
        "default value for column \(column) of \(relation) \(quoted(name))"
    }
    static func reads(_ expression: CatalogExpression, _ column: SQLText, table: SQLText) -> Bool {
        (try? AlterColumnDDL.uses(expression, column: column, table: table)) ?? false
    }

    // --- who depends on what (§9.11) ------------------------------------------

    /// The views and materialized views reading the view `name`.
    func viewDependents(_ name: SQLText, via: String) -> [Edge] {
        views.filter { $0.dependencies.contains { $0.kind == 1 && $0.name == name } }.map { Edge(object: viewObject($0), via: via) }
    }
    /// The views naming (kind, name), only those reading `column` when given.
    func viewsReading(kind: UInt8, _ name: SQLText, column: SQLText? = nil, via: String) -> [Edge] {
        views.filter { view in
            view.dependencies.contains { $0.kind == kind && $0.name == name && (column.map($0.columns.contains) ?? true) }
        }.map { Edge(object: viewObject($0), via: via) }
    }
    /// The views reading a sequence the table owns (by `column`, or any).
    func ownedSequenceViews(_ table: SQLText, image: Int, column: Int? = nil) -> [Edge] {
        images[image].sequences.sorted { $0.name < $1.name }.filter {
            $0.owner?.table == table && (column == nil || $0.owner?.column == column)
        }.flatMap { viewsReading(kind: 2, $0.name, via: "sequence " + Self.quoted($0.name)) }
    }
    /// A column's dependents: generated columns reading it, views reading it,
    /// foreign keys referencing it (a self-reference not also declared on it),
    /// an EXCLUDE whose predicate (not element) reads it, and the views
    /// reading a sequence it owns.
    func columnDependents(_ column: ColumnReference, via: String) -> [Edge] {
        let table = column.table, ordinal = column.ordinal, name = table.columns[ordinal].name
        var output: [Edge] = []
        for (index, other) in table.columns.enumerated() where index != ordinal {
            if let generated = other.generated, Self.reads(generated, name, table: table.name) {
                output.append(Edge(object: columnObject(ColumnReference(image: column.image, table: table, ordinal: index)), via: via))
            }
        }
        output += viewsReading(kind: 0, table.name, column: name, via: via)
        for other in images[column.image].tables where other.name != table.name {
            for foreign in other.foreignKeys where foreign.referencedTable == table.name && foreign.referencedColumns.contains(ordinal) {
                output.append(Edge(object: Self.constraint(foreign.name, table: other.name), via: via))
            }
        }
        for foreign in table.foreignKeys where foreign.referencedTable == table.name
            && foreign.referencedColumns.contains(ordinal) && !foreign.columns.contains(ordinal) {
            output.append(Edge(object: Self.constraint(foreign.name, table: table.name), via: via))
        }
        for exclusion in table.exclusions where !exclusion.elements.contains(where: { $0.column == ordinal }) {
            for index in table.indexes where index.name == exclusion.index {
                if let predicate = index.predicate, Self.reads(predicate, name, table: table.name) {
                    output.append(Edge(object: Self.constraint(exclusion.name, table: table.name), via: via))
                }
            }
        }
        return output + ownedSequenceViews(table.name, image: column.image, column: ordinal)
    }
    /// A table's dependents: the views reading it, other tables' foreign keys
    /// referencing it (a table the statement drops excluded), and the views
    /// reading a sequence it owns.
    func tableDependents(_ table: CatalogTable, image: Int, dropping: Set<SQLText>) -> [Edge] {
        let via = "table " + Self.quoted(table.name)
        var output = viewsReading(kind: 0, table.name, via: via)
        for other in images[image].tables where other.name != table.name && !dropping.contains(other.name) {
            for foreign in other.foreignKeys where foreign.referencedTable == table.name {
                output.append(Edge(object: Self.constraint(foreign.name, table: other.name), via: via))
            }
        }
        return output + ownedSequenceViews(table.name, image: image)
    }
    /// The type a use names: an array's element, a domain by its own name only.
    static func userType(_ type: CatalogType) -> SQLText? {
        switch type {
        case .composite(let name), .enumType(let name), .domain(let name): name
        case .array(let element): userType(element)
        default: nil
        }
    }
    /// A composite, enum or domain type's dependents: columns of it, composite
    /// fields of it, domains over it, stored expressions naming it (except a
    /// listed column's own default and generation expression and the CHECKs
    /// and indexes reading a listed column, which go with the column), and
    /// the views reading it.
    func typeDependents(_ name: SQLText) -> [Edge] {
        let via = "type " + Self.quoted(name), target: Set<SQLText> = [name]
        func names(_ expression: CatalogExpression) -> Bool { StoredTypeReferences.names(expression, target) }
        var output: [Edge] = []
        for (imageIndex, image) in images.enumerated() {
            for table in image.tables.sorted(by: { $0.name < $1.name }) {
                // A materialized view's own columns are reached through the
                // column it reads, or as a view naming the type.
                let materialized = image.isMaterializedTable(table.name)
                var listed = Array(repeating: false, count: table.columns.count)
                for (ordinal, column) in table.columns.enumerated() where !materialized && Self.userType(column.type.type) == name {
                    listed[ordinal] = true
                    output.append(Edge(object: columnObject(ColumnReference(image: imageIndex, table: table, ordinal: ordinal)), via: via))
                }
                func readsListed(_ expression: CatalogExpression) -> Bool {
                    expression.parsed != nil && table.columns.indices.contains { listed[$0] && Self.reads(expression, table.columns[$0].name, table: table.name) }
                }
                for (ordinal, column) in table.columns.enumerated() where !listed[ordinal] {
                    if case .expression(let expression) = column.defaultValue, names(expression) {
                        output.append(Edge(object: Object(description: Self.defaultValue(column.name, relation: relationWord(table.name, image: imageIndex), table.name), kind: .leaf), via: via))
                    }
                    if let generated = column.generated, names(generated) {
                        output.append(Edge(object: columnObject(ColumnReference(image: imageIndex, table: table, ordinal: ordinal)), via: via))
                    }
                }
                for check in table.checks where names(check.expression) && !readsListed(check.expression) {
                    output.append(Edge(object: Self.constraint(check.name, table: table.name), via: via))
                }
                for index in table.indexes {
                    var hit = false, reads = false
                    for key in index.keys {
                        switch key {
                        case .column(let ordinal): reads = reads || (listed.indices.contains(ordinal) && listed[ordinal])
                        case .expression(let expression): hit = hit || names(expression); reads = reads || readsListed(expression)
                        }
                    }
                    if let predicate = index.predicate { hit = hit || names(predicate); reads = reads || readsListed(predicate) }
                    if hit && !reads { output.append(Edge(object: Object(description: "index " + Self.quoted(index.name), kind: .leaf), via: via)) }
                }
            }
            for composite in image.composites.sorted(by: { $0.name < $1.name }) {
                for field in composite.fields where Self.userType(field.type.type) == name {
                    output.append(Edge(object: Object(description: "column \(field.name) of composite type \(Self.quoted(composite.name))", kind: .leaf), via: via))
                }
            }
            for domain in image.domains.sorted(by: { $0.name < $1.name }) where domain.name != name && !dropping.contains(domain.name) {
                let over = Self.userType(domain.base.type) == name
                if over || domain.defaultExpression.map(names) == true {
                    output.append(Edge(object: Object(description: "type " + Self.quoted(domain.name), kind: .domain(domain.name)), via: via))
                }
                for check in domain.checks where names(check.expression) {
                    output.append(Edge(object: Object(description: "constraint \(check.name)", kind: .leaf), via: via))
                }
            }
        }
        return output + viewsReading(kind: 3, name, via: via)
    }
    /// A sequence's dependents: the column defaults naming it (its owning
    /// column's too, unless `withOwner` is false) and the views reading it.
    func sequenceDependents(_ sequence: CatalogSequence, withOwner: Bool) -> [Edge] {
        let via = "sequence " + Self.quoted(sequence.name)
        var output: [Edge] = [], ownerDescription: String?
        if let owner = sequence.owner, let table = images[0].tables.first(where: { $0.name == owner.table }), table.columns.indices.contains(owner.column) {
            ownerDescription = Self.defaultValue(table.columns[owner.column].name, relation: relationWord(table.name, image: 0), table.name)
        }
        for (imageIndex, image) in images.enumerated() {
            for table in image.tables.sorted(by: { $0.name < $1.name }) {
                for column in table.columns {
                    guard case .expression(let expression) = column.defaultValue,
                          SequenceReferences.contains(sequence.name, in: expression.text) else { continue }
                    let description = Self.defaultValue(column.name, relation: relationWord(table.name, image: imageIndex), table.name)
                    if withOwner || description != ownerDescription { output.append(Edge(object: Object(description: description, kind: .leaf), via: via)) }
                }
            }
            for view in image.views {
                for column in view.columns {
                    if let text = column.defaultText, SequenceReferences.contains(sequence.name, in: text) {
                        output.append(Edge(object: Object(description: Self.defaultValue(column.name, relation: "view", view.name), kind: .leaf), via: via))
                    }
                }
            }
        }
        return output + viewsReading(kind: 2, sequence.name, via: via)
    }

    // --- the Details of each drop ----------------------------------------------

    /// DROP TABLE, walked in reverse statement order (PostgreSQL reports its deletion list backwards).
    static func tables(_ targets: [SQLText], images: [CatalogImage]) -> String? {
        var walker = DependentObjects(images: images, roots: targets.map { "table " + quoted($0) })
        for name in targets.reversed() {
            guard let table = images[0].tables.first(where: { $0.name == name }) else { continue }
            walker.add(walker.tableDependents(table, image: 0, dropping: Set(targets)))
        }
        return walker.detail
    }
    /// DROP VIEW / DROP MATERIALIZED VIEW, walked in reverse statement order.
    static func views(_ targets: [SQLText], images: [CatalogImage]) -> String? {
        var walker = DependentObjects(images: images, roots: [])
        let objects = targets.compactMap { name in images[0].views.first { $0.name == name }.map(walker.viewObject) }
        walker.seen = Set(objects.map(\.description))
        for object in objects.reversed() {
            guard case .view(let name) = object.kind else { continue }
            walker.add(walker.viewDependents(name, via: object.description))
        }
        return walker.detail
    }
    static func column(_ table: CatalogTable, ordinal: Int, images: [CatalogImage]) -> String? {
        var walker = DependentObjects(images: images, roots: [])
        let column = ColumnReference(image: 0, table: table, ordinal: ordinal), object = walker.columnObject(column)
        walker.seen = [object.description]
        walker.add(walker.columnDependents(column, via: object.description))
        return walker.detail
    }
    static func type(_ name: SQLText, dropping: Set<SQLText>, images: [CatalogImage]) -> String? {
        var walker = DependentObjects(images: images, roots: ["type " + quoted(name)])
        walker.dropping = dropping
        walker.add(walker.typeDependents(name))
        return walker.detail
    }
    static func sequence(_ sequence: CatalogSequence, withOwner: Bool, images: [CatalogImage]) -> String? {
        var walker = DependentObjects(images: images, roots: ["sequence " + quoted(sequence.name)])
        walker.add(walker.sequenceDependents(sequence, withOwner: withOwner))
        return walker.detail
    }
    /// A primary key, unique constraint or unique index named `index`: the
    /// foreign keys (name, referencing table) whose referenced columns it backs.
    static func key(_ index: SQLText, foreignKeys: [(name: SQLText, table: SQLText)]) -> String? {
        let via = "index " + quoted(index)
        var walker = DependentObjects(images: [], roots: [via])
        walker.add(foreignKeys.map { Edge(object: constraint($0.name, table: $0.table), via: via) })
        return walker.detail
    }
}
