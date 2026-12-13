internal enum AlterColumnType {
    /// Type-changing an input can select a different overload. Recheck its
    /// volatility and refresh dependencies even when the table has no rows.
    /// Expressions with unchanged inputs keep their original bindings.
    static func readmitExpressions(table: inout CatalogTable, changed: Set<SQLText>, snapshot: DomainSnapshot,
                                   settings: SessionSettings, context: ExpressionContext) throws {
        let name = table.name
        func affected(_ definition: CatalogExpression) throws -> Bool {
            try changed.contains { try AlterColumnDDL.uses(definition, column: $0, table: name) }
        }
        for i in table.checks.indices where try affected(table.checks[i].expression) {
            guard let syntax = table.checks[i].expression.parsed else { throw JedError("XX003", "stored check expression cannot be parsed") }
            let resolver = try CatalogDDL.resolver(snapshot: snapshot, settings: settings, context: context, table: table)
            let value = try resolver.resolve(syntax, expected: TypeDescriptor(.scalar(.boolean)))
            table.checks[i].hosts = try StoredExpressionDependencies.hosts([value], environment: settings.environment)
        }
        for i in table.indexes.indices where table.indexes[i].kind != 1 {
            let index = table.indexes[i]
            var definitions = index.keys.compactMap { key -> CatalogExpression? in
                if case .expression(let definition) = key { return definition }
                return nil
            }
            if let predicate = index.predicate { definitions.append(predicate) }
            guard try definitions.contains(where: affected) else { continue }
            var ordinary = index
            ordinary.kind = 0
            let definition = try OrderedIndexPlan.resolve(table: table, index: ordinary, snapshot: snapshot,
                settings: settings, context: context, orderedKeys: index.kind == 0, readmit: true)
            if index.kind == 2 {
                var stored = index.expressionTypes.makeIterator()
                for (key, descriptor) in zip(index.keys, definition.types) {
                    guard case .expression = key else { continue }
                    guard let type = stored.next(), try CatalogTypeUse(type).resolve([:]).type == descriptor.type else {
                        throw JedError("0A000", "cannot change the result type of a GiST expression key")
                    }
                }
            }
            table.indexes[i] = definition.index
            table.indexes[i].kind = index.kind
        }
    }

    static func apply(_ ordinal: Int, target syntax: SQLTypeSyntax, using: SQLExpression?, table: inout CatalogTable,
                      image: inout CatalogImage, source: SQLText, snapshot: DomainSnapshot, settings: SessionSettings,
                      context: ExpressionContext, preparationCost: inout Int64) throws -> ResolvedExpression {
        let old = table.columns[ordinal]
        var target = try TypeRules.resolve(syntax, composites: snapshot.types)
        if ExpressionCollation.collatable(target.type) { target.collation = image.collations.first(where: \.isDefault)?.name }
        if table.primaryKey.contains(ordinal) { try KeyEncoding.validateType(target.type) }
        if old.identity != nil {
            guard case .scalar(let scalar) = target.type, scalar.integerWidth != nil, target.domain == nil else {
                throw JedError("22023", "identity column type must be smallint, integer, or bigint")
            }
        }
        let column = SQLExpression(kind: .column(qualifier: nil, name: old.name), span: syntax.span, position: syntax.span.position)
        // Without USING the base conversion is explicit, but the character
        // length is a separate assignment, including each array element.
        let assignLength = using == nil && target.textLimit != nil && target.domain == nil
        var baseSyntax = syntax
        if assignLength { baseSyntax.modifiers = [] }
        let conversion = SQLExpression(kind: .cast(using ?? column, baseSyntax), span: syntax.span, position: syntax.span.position)
        let resolver = try CatalogDDL.resolver(snapshot: snapshot, settings: settings, context: context, table: table)
        var expression = try resolver.resolve(conversion)
        if assignLength {
            expression = ResolvedExpression(type: target, node: .cast(expression, target, .assignment), position: syntax.span.position)
        }
        var replacement = old; replacement.type = try CatalogSQL.typeUse(target)
        switch old.defaultValue {
        case .none: break
        case .constant(let value):
            // Resolve through a typed column, preserving the ordinary explicit
            // cast charge even though the saved default value is a constant.
            var cast = try resolver.resolve(SQLExpression(kind: .cast(column, baseSyntax), span: syntax.span, position: syntax.span.position))
            // A domain target converts the constant to its erased base; the
            // domain's constraints apply when the default is applied (domain.md §4).
            if case .domainCheck(let inner, _) = cast.node { cast = inner }
            let meter = CostMeter(limit: context.meter.limit, lifetime: context.meter.lifetime,
                resources: context.meter.resources, cancellation: context.meter.cancellation)
            var execution = ExpressionContext(meter: meter, timezone: context.scalar.timezone, column: { _ in value })
            execution.scalar = context.scalar; execution.scalar.meter = meter; execution.collatedKey = context.collatedKey
            let converted = try execution.evaluate(cast)
            if target.domain != nil || { if case .enumType = target.type { return true }; return false }() {
                // An enum or domain column keeps no constant default: the
                // converted value becomes its literal's expression default.
                var base = target; base.domain = nil
                replacement.defaultValue = converted.isNull ? nil : .expression(CatalogExpression(try ViewOptions.literal(converted, type: base)))
            } else {
                replacement.defaultValue = .constant(converted)
            }
            preparationCost = saturatingAdd(preparationCost, meter.accrued)
        case .expression(let stored):
            guard let parsed = stored.parsed else { throw JedError("XX003", "stored default expression cannot be parsed") }
            let empty = try CatalogDDL.resolver(snapshot: snapshot, settings: settings, context: context)
            _ = try empty.resolve(SQLExpression(kind: .cast(parsed, baseSyntax), span: syntax.span, position: syntax.span.position))
            let typeText: SQLText
            if assignLength {
                // An old default is converted to the base type now. The
                // column's storage check applies its length when inserted.
                let base = try TypeRules.resolve(baseSyntax, composites: snapshot.types)
                typeText = try SQLText(base.type.name)
            } else {
                typeText = try CatalogSQL.render(Array(source.utf8[syntax.span.byteStart..<syntax.span.byteEnd]))
            }
            replacement.defaultValue = .expression(CatalogExpression(SQLText(validatedUTF8:
                Array("cast ( ".utf8) + stored.text.utf8 + Array(" as ".utf8) + typeText.utf8 + Array(" )".utf8))))
        }
        if old.identity != nil {
            guard case .scalar(let before) = old.type.type, case .scalar(let after) = target.type,
                  case .expression(let defaultValue) = old.defaultValue,
                  let slot = image.sequences.firstIndex(where: {
                      $0.owner?.table == table.name && $0.owner?.column == ordinal && SequenceReferences.contains($0.name, in: defaultValue.text)
                  }) else { throw JedError.corruption("identity column has no owned sequence") }
            image.sequences[slot] = try retype(image.sequences[slot], from: before, to: after)
        }
        table.columns[ordinal] = replacement
        return expression
    }
    private static func retype(_ original: CatalogSequence, from: ScalarType, to: ScalarType) throws -> CatalogSequence {
        func bounds(_ type: ScalarType) throws -> (Int64, Int64) {
            switch type {
            case .i16: return (Int64(Int16.min), Int64(Int16.max))
            case .i32: return (Int64(Int32.min), Int64(Int32.max))
            case .i64: return (.min, .max)
            default: throw JedError("22023", "identity column type must be smallint, integer, or bigint")
            }
        }
        let old = try bounds(from), new = try bounds(to)
        var result = original
        if original.increment > 0 {
            if result.maximum == old.1 { result.maximum = new.1 }
        } else if result.minimum == old.0 { result.minimum = new.0 }
        guard result.minimum >= new.0, result.maximum <= new.1, result.minimum < result.maximum,
              result.start >= result.minimum, result.start <= result.maximum,
              result.last >= result.minimum, result.last <= result.maximum else {
            throw JedError("22023", "sequence values are outside the new identity type bounds")
        }
        return result
    }
    /// A default follows the destination type. A nondefault must still
    /// exist under its recorded name, even on a repeated key (host-types §7.3).
    static func refreshGistClasses(table: inout CatalogTable, original: CatalogTable, changed: Set<Int>,
                                   snapshot: DomainSnapshot, environment: Environment) throws {
        let oldTypes = try original.columns.map { try $0.type.resolve(snapshot.types) }
        for i in table.indexes.indices where table.indexes[i].kind == 1 {
            let index = table.indexes[i]
            let columns = GinScanPlan.keyColumns(index)
            guard columns.contains(where: changed.contains) else { continue }
            var dependencies: [CatalogIndex.OpclassDependency] = []
            for column in columns {
                let target = try table.columns[column].type.resolve(snapshot.types)
                if case .host(let host) = target.type, let op = host.gin {
                    dependencies.append(.init(type: host, name: try SQLText(op.name), component: op.componentID ?? host.componentID,
                                              version: op.version ?? host.version))
                }
            }
            table.indexes[i].opclasses = dependencies
        }
        for i in table.indexes.indices where table.indexes[i].kind == 2 {
            let index = table.indexes[i]
            guard index.keys.contains(where: { if case .column(let col) = $0 { return changed.contains(col) }; return false }),
                  let old = original.indexes.first(where: { $0.name == index.name }) else { continue }
            let previous = try old.gistOpclasses(oldTypes)
            var dependencies: [CatalogIndex.OpclassDependency] = []
            for (k, key) in index.keys.enumerated() {
                var target = previous[k].type
                if case .column(let column) = key { target = try table.columns[column].type.resolve(snapshot.types) }
                var name: SQLText?
                if case .host(let source) = previous[k].type.type,
                   let selected = previous[k].host?.name, selected != source.gist?.name {
                    name = try SQLText(selected)
                }
                if case .host(let host) = target.type, let op = host.gistClass(name) {
                    dependencies.append(.init(type: host, name: try SQLText(op.name), component: op.componentID ?? host.componentID,
                                              version: op.version ?? host.version))
                } else if name != nil { throw JedError("42704", "GiST operator class unavailable on destination type") }
            }
            table.indexes[i].opclasses = dependencies
            _ = try table.exclusionOperators(index.name, environment: environment)
        }
    }
    static func validateEndState(table: CatalogTable, changed: Set<Int>, image: CatalogImage,
                                 snapshot: DomainSnapshot) throws {
        for index in table.indexes {
            for key in index.keys {
                guard case .column(let ordinal) = key, changed.contains(ordinal) else { continue }
                let type = try table.columns[ordinal].type.resolve(snapshot.types)
                switch index.kind {
                case 0: try KeyEncoding.validateType(type.type)
                case 1: _ = try GinOpclass(type: type)
                case 2: _ = try GistOpclass(type: type)
                default: throw JedError.corruption("invalid index kind")
                }
            }
        }
        for child in image.tables {
            for foreign in child.foreignKeys where child.name == table.name || foreign.referencedTable == table.name {
                guard let parent = image.tables.first(where: { $0.name == foreign.referencedTable }) else { throw JedError.corruption("foreign key parent is missing") }
                for (local, remote) in zip(foreign.columns, foreign.referencedColumns) {
                    guard try CatalogDDL.foreignKeyPair(child.columns[local].type.resolve(snapshot.types).type,
                                                        parent.columns[remote].type.resolve(snapshot.types).type) else {
                        throw JedError("42804", "foreign key constraint cannot be implemented: incompatible key column types")
                    }
                }
            }
        }
    }
}
