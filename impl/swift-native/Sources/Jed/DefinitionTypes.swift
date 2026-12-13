extension TypeNamespace {
    /// Table row types are available to routine declarations. They are not
    /// entries in the nominal type directory and use the ordinary whole-row
    /// record descriptor.
    func signatures(_ image: CatalogImage) -> Self {
        var result = self
        for table in image.tables where !contains(name: table.name) {
            if let fields = try? table.columns.map({ TypeField(name: $0.name, descriptor: try $0.type.resolve(self)) }) {
                result.rows[table.name] = fields
            }
        }
        return result
    }
}

extension CatalogDefinition {
    func mentions(_ type: SQLText) -> Bool {
        let names = arguments + [result, attributes["stype"], attributes["mstype"]].compactMap { $0 }
            + columns.map(\.1) + (group == 14 ? [name] : [])
        return names.contains { $0 == type || $0.description == type.description + "[]" }
    }
}

extension DefinitionDDL {
    static func checkTypeChange(_ statement: SQLStatement, before: DomainSnapshot, after: inout DomainSnapshot,
                                settings: SessionSettings) throws {
        guard !before.catalog.definitions.isEmpty else { return }
        var image = after.catalog
        switch statement {
        case .drop(let drop) where ["type", "domain", "table"].contains(drop.object):
            let targets = drop.names.map(\.name)
            for definition in image.definitions where targets.contains(where: definition.mentions) {
                guard drop.cascade else { throw JedError("2BP01", "a routine depends on the type") }
                try requireUnused(definition, image: &image, snapshot: before, settings: settings, cascade: true, altering: false)
                image.definitions.removeAll { $0.group == definition.group && $0.key == definition.key }
            }
            if image.definitions.count != after.catalog.definitions.count {
                try after.updateCatalog(image, schemaChanged: true)
            }
        case .alterTable, .alterType:
            let original = before.types.signatures(before.catalog), updated = after.types.signatures(image)
            for definition in image.definitions where definition.group == 11 {
                if case .alterTable(let table) = statement, definition.mentions(table.name.name),
                   updated.rows[table.name.name] == nil {
                    throw JedError("0A000", "cannot rename a table used as a signature type")
                }
                let hosts = settings.environment.hosts
                guard hosts.scalarKernels[definition.implementation.description] != nil,
                      (try? definition.scalar(original, hosts: hosts)) != nil else { continue }
                if (try? definition.scalar(updated, hosts: hosts)) == nil {
                    throw JedError("2BP01", "a kernel requires the existing type shape")
                }
            }
        default: break
        }
    }
}
