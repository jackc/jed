namespace Jed;

internal static class CatalogTableCodec
{
    // v56: a table definition body (format.md *Table definition entry*). Its
    // name comes from the entry key; roots and the row count are state.
    internal static CatalogTable Read(string name, ref WireReader reader, TypeDirectory directory, IReadOnlyDictionary<string, TypeSpec> domains)
    {
        SqlType KeyType(TypeSpec spec)
        {
            for (var depth = 0; spec.Domain is { Element: false } use; depth++)
                if (depth > 128 || !domains.TryGetValue(use.Name, out spec!))
                    throw StorageFormat.Corrupt("missing or cyclic domain in index key");
            return spec.Type;
        }
        var columnCount = reader.U16();
        var columns = new CatalogColumn[columnCount]; var names = new HashSet<string>(StringComparer.Ordinal);
        for (var i = 0; i < columns.Length; i++)
        {
            var columnName = Name(ref reader); if (!names.Add(columnName)) throw StorageFormat.Corrupt("duplicate column name");
            var code = reader.Byte(); var flags = reader.Byte();
            if ((flags & 0x01) != 0 && (flags & 128) == 0 || (flags & 12) == 12 || ((flags & 32) != 0 && (flags & 16) == 0) ||
                ((flags & 16) != 0 && (code != TypeDirectory.ScalarCode || (flags & 10) != 10))) throw StorageFormat.Corrupt("invalid column flags");
            // v55 bit 7 is_generated: requires bit 3 (its text), excludes bits 2 and 4.
            var generated = (flags & 128) != 0;
            if (generated && ((flags & 8) == 0 || (flags & 20) != 0)) throw StorageFormat.Corrupt("invalid generated column flags");
            var spec = directory.ReadRest(ref reader, code, out var intervalFields);
            var textual = spec.Domain is not null || spec.Type.Kind is SqlKind.Text or SqlKind.Bpchar && !spec.Type.IsHost;
            var textualArray = spec.Type.Kind == SqlKind.Array && (spec.Domain is not null || spec.Type.Element!.Kind is SqlKind.Text or SqlKind.Bpchar && !spec.Type.Element.IsHost);
            if (code is 14 or 21 && (flags & ~138) != 0 || code == 22 && (flags & ~202) != 0 || code is 15 or 17 && ((flags & ~(code == 15 && textualArray ? 203 : 139)) != 0 || ((flags & 8) != 0) != generated) ||
                code == TypeDirectory.ScalarCode && spec.Type.IsHost && (flags & 112) != 0 ||
                (flags & 16) != 0 && spec.Type.Kind is not (SqlKind.I16 or SqlKind.I32 or SqlKind.I64) ||
                (flags & 64) != 0 && !(textual || textualArray))
                throw StorageFormat.Corrupt("invalid column flags for its type");
            SqlValue? defaultValue = (flags & 4) != 0 ? StoredValues.Decode(ref reader, spec.Type) : (SqlValue?)null;
            var defaultExpression = (flags & 8) != 0 ? reader.String() : null;
            var generationFlags = generated ? reader.Byte() : 0;
            if (generationFlags > 1 || generationFlags != 0 && (flags & 1) != 0)
                throw StorageFormat.Corrupt("invalid generated dependencies");
            var generationPins = generationFlags == 0 ? null : HostDependencies(ref reader, directory);
            var collation = (flags & 64) != 0 ? Name(ref reader) : null;
            columns[i] = new(columnName, spec, (flags & 2) != 0, defaultValue, generated ? null : defaultExpression,
                (flags & 16) != 0, (flags & 32) != 0, collation, intervalFields) { Generated = generated ? defaultExpression : null, GeneratedDependencies = generationPins, Virtual = (flags & 1) != 0 };
        }
        var primaryKey = Ordinals(ref reader, columns.Length, allowEmpty: true, distinct: true);
        var checks = new CatalogCheck[reader.U16()];
        for (var i = 0; i < checks.Length; i++)
        {
            var checkName = Name(ref reader); var expression = reader.String(); var flags = reader.Byte();
            if ((flags & ~1) != 0) throw StorageFormat.Corrupt("invalid check flags");
            checks[i] = new(checkName, expression, (flags & 1) != 0 ? HostDependencies(ref reader, directory) : null);
        }
        var indexes = new CatalogIndex[reader.U16()];
        for (var i = 0; i < indexes.Length; i++)
        {
            var indexName = Name(ref reader); var keys = new CatalogIndexKey[reader.U16()];
            if (keys.Length == 0) throw StorageFormat.Corrupt("index has no keys");
            for (var k = 0; k < keys.Length; k++)
            {
                var ordinal = reader.U16();
                if (ordinal == ushort.MaxValue) keys[k] = new(-1, reader.String());
                else if (ordinal < columnCount) keys[k] = new(ordinal);
                else throw StorageFormat.Corrupt("index column out of bounds");
            }
            var flags = reader.Byte(); var kind = reader.Byte();
            if ((flags & 128) != 0 || kind > 2 || kind == 0 && (flags & 64) != 0 ||
                kind == 1 && ((flags & 63) != 0 || keys.Any(key => key.Expression is not null)) ||
                kind == 2 && (flags & 49) != 0 || (flags & 32) != 0 && (flags & 1) == 0)
                throw StorageFormat.Corrupt("invalid index metadata");
            if (kind == 2)
            {
                for (var k = 0; k < keys.Length; k++)
                {
                    if (keys[k].Expression is null) continue;
                    var code = reader.Byte();
                    if (code is not (17 or TypeDirectory.ScalarCode)) throw StorageFormat.Corrupt("invalid GiST expression type");
                    var descriptor = directory.ReadRest(ref reader, code, out var interval);
                    if (TypeDirectory.Typmod(descriptor.Type, descriptor, interval) != -1)
                        throw StorageFormat.Corrupt("GiST expression with modifier");
                    try { GistBounds.ValidateType(descriptor.Type); }
                    catch (SqlException) { throw StorageFormat.Corrupt("unsupported GiST expression result"); }
                    keys[k] = keys[k] with { GistExpressionType = descriptor };
                }
            }
            var predicate = (flags & 2) != 0 ? reader.String() : null;
            var hosts = (flags & 4) != 0 ? HostDependencies(ref reader, directory) : null;
            CatalogTimezoneDependency[]? zones = null; var dynamic = false;
            if ((flags & 8) != 0)
            {
                var dynamicFlag = reader.Byte(); if (dynamicFlag > 1) throw StorageFormat.Corrupt("invalid timezone dependency flags");
                dynamic = dynamicFlag == 1; zones = new CatalogTimezoneDependency[reader.U16()];
                if (!dynamic && zones.Length == 0) throw StorageFormat.Corrupt("empty static timezone dependencies");
                string? prior = null;
                for (var z = 0; z < zones.Length; z++)
                {
                    var zone = Name(ref reader); var version = Name(ref reader); var checksum = reader.U32();
                    if (prior is not null && Utf8NameComparer.Instance.Compare(prior, zone) >= 0) throw StorageFormat.Corrupt("unordered timezone dependencies");
                    prior = zone; zones[z] = new(zone, version, checksum);
                }
            }
            if ((flags & 16) != 0)
            {
                var nonzero = false;
                for (var k = 0; k < keys.Length; k++)
                {
                    var option = reader.Byte(); if ((option & ~3) != 0) throw StorageFormat.Corrupt("reserved index key option");
                    keys[k] = keys[k] with { Options = option }; nonzero |= option != 0;
                }
                if (!nonzero) throw StorageFormat.Corrupt("redundant default index options");
            }
            var dependencies = (flags & 64) == 0 ? 0 : reader.U16();
            if (dependencies > keys.Length || (flags & 64) != 0 && dependencies == 0)
                throw StorageFormat.Corrupt("invalid operator class count");
            if (kind is 1 or 2)
            {
                for (var k = 0; k < keys.Length; k++)
                {
                    var type = keys[k].GistExpressionType?.Type ?? KeyType(columns[keys[k].Column].Type);
                    if (kind == 2 ? type.Host?.GistOpclass is null : !type.IsHost) continue;
                    if (dependencies-- <= 0 || ReadReference(ref reader, directory) != type)
                        throw StorageFormat.Corrupt("invalid operator class dependency");
                    keys[k] = keys[k] with { Opclass = new(type, Name(ref reader), Name(ref reader), reader.U32()) };
                }
                if (dependencies != 0) throw StorageFormat.Corrupt("unused operator class dependency");
            }
            indexes[i] = new(indexName, keys, kind, 0, (flags & 1) != 0, (flags & 32) != 0, predicate, hosts, zones, dynamic);
        }
        var foreignKeys = new CatalogForeignKey[reader.U16()];
        for (var i = 0; i < foreignKeys.Length; i++)
        {
            var foreignName = Name(ref reader); var local = Ordinals(ref reader, columnCount, false, false);
            var parent = Name(ref reader); var remote = Ordinals(ref reader, ushort.MaxValue, false, false);
            var actions = reader.Byte();
            if (local.Length != remote.Length || (actions & 128) != 0 || (actions & 7) > 4 || ((actions >> 3) & 7) > 4)
                throw StorageFormat.Corrupt("invalid foreign-key actions");
            foreignKeys[i] = new(foreignName, local, parent, remote, (byte)(actions & 7), (byte)((actions >> 3) & 7), (actions & 64) != 0);
        }
        var exclusions = new CatalogExclusion[reader.U16()];
        for (var i = 0; i < exclusions.Length; i++)
        {
            var exclusionName = Name(ref reader); var indexName = Name(ref reader); var count = reader.U16();
            if (count == 0) throw StorageFormat.Corrupt("exclusion has no elements");
            var elements = new int[count]; var operators = new byte[count]; var symbols = new string?[count];
            for (var e = 0; e < count; e++)
            {
                elements[e] = reader.U16(); operators[e] = reader.Byte();
                if (elements[e] >= columnCount || operators[e] > 2) throw StorageFormat.Corrupt("invalid exclusion element");
                if (operators[e] == 2)
                {
                    symbols[e] = Name(ref reader);
                    var type = ReadReference(ref reader, directory);
                    if (type.Host?.GistOpclass is null || KeyType(columns[elements[e]].Type) != type)
                        throw StorageFormat.Corrupt("invalid exclusion host operator");
                }
            }
            var backing = indexes.FirstOrDefault(index => index.Name == indexName);
            if (backing is null || backing.Unique || backing.Kind == 1 || backing.Keys.Any(key => key.Expression is not null) || backing.Kind == 0 && operators.Any(op => op != 1))
                throw StorageFormat.Corrupt("invalid exclusion backing index");
            exclusions[i] = new(exclusionName, indexName, elements, operators, symbols);
        }
        reader.Finish();
        return new(name, columns, primaryKey, 0, 0, checks, indexes, foreignKeys, exclusions);
    }

    // v56 table state entry: root_data_page [tag] row_count, then one root
    // [tag] per index in the definition's index order. No count is stored.
    internal static CatalogTable ReadState(CatalogTable table, ReadOnlySpan<byte> body, StorageMeta meta, bool encrypted)
    {
        var indexes = (table.Indexes ?? []).ToArray(); var pointer = encrypted ? 20 : 4;
        if (body.Length != 8 + pointer * (1 + indexes.Length)) throw StorageFormat.Corrupt("invalid table state length");
        var reader = new WireReader(body);
        var rootPage = reader.U32(); var tableTag = encrypted ? reader.Bytes(16).ToArray() : []; var rawCount = reader.U64();
        if (encrypted && (rootPage == 0 ? !StorageFormat.IsZero(tableTag) : rootPage < 4)) throw StorageFormat.Corrupt("invalid bound table root");
        if (rawCount > long.MaxValue || (rootPage == 0) != (rawCount == 0) ||
            (rootPage != 0 && !StorageFormat.BodyPointer(rootPage, meta.PageCount)) || rawCount > (ulong)meta.PageCount * (uint)(meta.PageSize - 16))
            throw StorageFormat.Corrupt("invalid table root or row count");
        for (var i = 0; i < indexes.Length; i++)
        {
            var root = reader.U32(); var rootTag = encrypted ? reader.Bytes(16).ToArray() : [];
            if (encrypted && (root == 0 ? !StorageFormat.IsZero(rootTag) : root < 4)) throw StorageFormat.Corrupt("invalid bound index root");
            if (root != 0 && !StorageFormat.BodyPointer(root, meta.PageCount)) throw StorageFormat.Corrupt("invalid index metadata");
            indexes[i] = indexes[i] with { Root = root, RootTag = rootTag };
        }
        reader.Finish();
        return table with { Root = rootPage, RowCount = (long)rawCount, RootTag = tableTag, Indexes = table.Indexes is null ? null : indexes };
    }

    internal static byte[] WriteState(CatalogTable table, bool encrypted)
    {
        var writer = new WireWriter();
        writer.U32(table.Root); if (encrypted) WriteTag(writer, table.Root, table.RootTag.Span);
        writer.U64(checked((ulong)table.RowCount));
        foreach (var index in (table.Indexes ?? []).OrderBy(index => index.Name, Utf8NameComparer.Instance))
        {
            writer.U32(index.Root); if (encrypted) WriteTag(writer, index.Root, index.RootTag.Span);
        }
        return writer.ToArray();
    }

    internal static byte[] Write(CatalogTable table, TypeDirectory directory)
    {
        var writer = new WireWriter(); Count(writer, table.Columns.Length);
        foreach (var column in table.Columns)
        {
            writer.String(column.Name);
            var flags = (column.NotNull ? 2 : 0) | (column.Default is not null ? 4 : 0) | (column.DefaultExpression is not null || column.Generated is not null ? 8 : 0) |
                (column.Identity ? 16 : 0) | (column.IdentityAlways ? 32 : 0) | (column.Collation is not null ? 64 : 0) | (column.Generated is not null ? 128 : 0) | (column.Virtual ? 1 : 0);
            directory.Write(writer, column.Type, column.IntervalFields, (byte)flags);
            if (column.Default is { } value) writer.Bytes(StoredValues.Encode(value));
            if ((column.DefaultExpression ?? column.Generated) is { } expression) writer.String(expression);
            if (column.Generated is not null)
            {
                writer.Byte((byte)(column.GeneratedDependencies is null ? 0 : 1));
                if (column.GeneratedDependencies is { } hosts) HostDependencies(writer, hosts, directory);
            }
            if (column.Collation is { } collation) writer.String(collation);
        }
        Ordinals(writer, table.PrimaryKey);
        var checks = (table.Checks ?? []).OrderBy(check => check.Name, Utf8NameComparer.Instance).ToArray(); Count(writer, checks.Length);
        foreach (var check in checks)
        {
            writer.String(check.Name); writer.String(check.Expression); writer.Byte((byte)((check.HostDependencies?.Length ?? 0) > 0 ? 1 : 0));
            if (check.HostDependencies is { Length: > 0 } hosts) HostDependencies(writer, hosts, directory);
        }
        var indexes = (table.Indexes ?? []).OrderBy(index => index.Name, Utf8NameComparer.Instance).ToArray(); Count(writer, indexes.Length);
        foreach (var index in indexes)
        {
            writer.String(index.Name); Count(writer, index.Keys.Length);
            foreach (var key in index.Keys)
            {
                if (key.Expression is { } expression) { writer.U16(ushort.MaxValue); writer.String(expression); }
                else Count(writer, key.Column);
            }
            var opclasses = index.Keys.Select(key => key.Opclass).OfType<CatalogOpclass>().ToArray();
            var flags = (opclasses.Length == 0 ? 0 : 64) | (index.Unique ? 1 : 0) | (index.Predicate is not null ? 2 : 0) | ((index.HostDependencies?.Length ?? 0) > 0 ? 4 : 0) |
                (index.TimezoneDependencies is not null ? 8 : 0) | (index.Keys.Any(key => key.Options != 0) ? 16 : 0) | (index.IsConstraint ? 32 : 0);
            writer.Byte((byte)flags); writer.Byte(index.Kind);
            if (index.Kind == 2)
                foreach (var key in index.Keys)
                    if (key.GistExpressionType is { } descriptor) directory.Write(writer, descriptor, 0);
            if (index.Predicate is { } predicate) writer.String(predicate);
            if ((flags & 4) != 0) HostDependencies(writer, index.HostDependencies!, directory);
            if (index.TimezoneDependencies is { } zones)
            {
                writer.Byte(index.DynamicTimezone ? (byte)1 : (byte)0); Count(writer, zones.Length);
                foreach (var zone in zones.OrderBy(zone => zone.Name, Utf8NameComparer.Instance))
                { writer.String(zone.Name); writer.String(zone.Version); writer.U32(zone.Checksum); }
            }
            if ((flags & 16) != 0) foreach (var key in index.Keys) writer.Byte(key.Options);
            if (opclasses.Length != 0)
            {
                Count(writer, opclasses.Length);
                foreach (var opclass in opclasses)
                {
                    directory.WriteScalar(writer, opclass.Type, -1);
                    writer.String(opclass.Name); writer.String(opclass.Component); writer.U32(opclass.Version);
                }
            }
        }
        var foreignKeys = (table.ForeignKeys ?? []).OrderBy(key => key.Name, Utf8NameComparer.Instance).ToArray(); Count(writer, foreignKeys.Length);
        foreach (var foreign in foreignKeys)
        {
            writer.String(foreign.Name); Ordinals(writer, foreign.Columns); writer.String(foreign.Parent); Ordinals(writer, foreign.ParentColumns);
            writer.Byte((byte)(foreign.OnDelete | (foreign.OnUpdate << 3) | (foreign.MatchFull ? 64 : 0)));
        }
        var exclusions = (table.Exclusions ?? []).OrderBy(exclusion => exclusion.Name, Utf8NameComparer.Instance).ToArray(); Count(writer, exclusions.Length);
        foreach (var exclusion in exclusions)
        {
            writer.String(exclusion.Name); writer.String(exclusion.Index); Count(writer, exclusion.Columns.Length);
            for (var i = 0; i < exclusion.Columns.Length; i++)
            {
                Count(writer, exclusion.Columns[i]); writer.Byte(exclusion.Operators[i]);
                if (exclusion.Operators[i] == 2)
                {
                    writer.String(exclusion.Symbols![i]!);
                    directory.WriteScalar(writer, table.Columns[exclusion.Columns[i]].Type.Type, -1);
                }
            }
        }
        return writer.ToArray();
    }
    private static void WriteTag(WireWriter writer, uint page, ReadOnlySpan<byte> tag)
    {
        if (page == 0) { writer.Bytes(new byte[16]); return; }
        if (page < 4 || tag.Length != 16) throw new ArgumentException("nonzero encrypted catalog root requires a bound tag");
        writer.Bytes(tag);
    }

    private static SqlType ReadReference(ref WireReader reader, TypeDirectory directory)
    {
        if (reader.Byte() != TypeDirectory.ScalarCode) throw StorageFormat.Corrupt("invalid dependency type");
        var (type, typmod) = directory.ReadScalar(ref reader);
        if (typmod != -1) throw StorageFormat.Corrupt("typmod in dependency type");
        return type;
    }

    // v91. A role records how a particular signature entered the expression.
    internal static CatalogHostDependency[] HostDependencies(ref WireReader reader, TypeDirectory directory)
    {
        var entries = new CatalogHostDependency[reader.U16()];
        if (entries.Length == 0) throw StorageFormat.Corrupt("empty host dependency list");
        for (var i = 0; i < entries.Length; i++)
        {
            var name = Name(ref reader); var arguments = new SqlType[reader.U16()];
            var spellings = new string?[arguments.Length + 1];
            SqlType Signature(ref WireReader input, int position)
            {
                var code = input.Byte();
                if (code == 27) { spellings[position] = Name(ref input); return SqlType.Unknown; }
                if (code != TypeDirectory.ScalarCode) throw StorageFormat.Corrupt("invalid host dependency type");
                var (type, typmod) = directory.ReadScalar(ref input);
                if (typmod != -1) throw StorageFormat.Corrupt("typmod in dependency type");
                return type;
            }
            for (var a = 0; a < arguments.Length; a++) arguments[a] = Signature(ref reader, a);
            var result = Signature(ref reader, arguments.Length);
            var component = Name(ref reader); var version = reader.U32(); var origin = reader.Byte();
            if (origin > 1 || origin == 1 && spellings.Any(slot => slot is null)) throw StorageFormat.Corrupt("invalid binding origin or signature");
            var roles = new string[reader.U16()];
            if (roles.Length == 0) throw StorageFormat.Corrupt("empty binding role list");
            for (var r = 0; r < roles.Length; r++)
            {
                var role = reader.String();
                if (role is not ("" or "::") && !Lexer.OperatorSymbol(role) ||
                    r > 0 && Utf8NameComparer.Instance.Compare(roles[r - 1], role) >= 0)
                    throw StorageFormat.Corrupt("invalid binding role");
                roles[r] = role;
            }
            entries[i] = new(name, arguments, result, component, version)
                { SqlDefinition = origin == 1, Roles = roles, Spellings = spellings.Any(slot => slot is not null) ? spellings : null };
            if (i > 0 && Jed.HostDependencies.Order.Instance.Compare(entries[i - 1], entries[i]) >= 0) throw StorageFormat.Corrupt("unordered host dependencies");
        }
        return entries;
    }
    internal static void HostDependencies(WireWriter writer, CatalogHostDependency[] entries, TypeDirectory directory)
    {
        Count(writer, entries.Length);
        foreach (var dependency in entries.OrderBy(entry => entry, Jed.HostDependencies.Order.Instance))
        {
            writer.String(dependency.Name); Count(writer, dependency.Arguments.Length);
            var position = 0;
            foreach (var type in dependency.Arguments.Append(dependency.Result))
            {
                if (dependency.Spellings?[position++] is { } spelling) { writer.Byte(27); writer.String(spelling); }
                else directory.WriteScalar(writer, type, -1);
            }
            writer.String(dependency.Component); writer.U32(dependency.Version);
            writer.Byte((byte)(dependency.SqlDefinition ? 1 : 0)); Count(writer, dependency.Roles.Length);
            foreach (var role in dependency.Roles) writer.String(role);
        }
    }
    private static int[] Ordinals(ref WireReader reader, int columns, bool allowEmpty, bool distinct)
    {
        var result = new int[reader.U16()];
        if (!allowEmpty && result.Length == 0) throw StorageFormat.Corrupt("empty column list");
        var seen = new HashSet<int>();
        for (var i = 0; i < result.Length; i++)
        {
            result[i] = reader.U16();
            if (result[i] >= columns || distinct && !seen.Add(result[i])) throw StorageFormat.Corrupt("invalid column ordinal");
        }
        return result;
    }
    private static void Ordinals(WireWriter writer, int[] ordinals)
    {
        Count(writer, ordinals.Length); foreach (var ordinal in ordinals) Count(writer, ordinal);
    }
    internal static string Name(ref WireReader reader)
    {
        var name = reader.String();
        if (name.Length == 0 || name.Contains('\0')) throw StorageFormat.Corrupt("invalid empty or NUL catalog name");
        return name;
    }
    internal static void Count(WireWriter writer, int value)
    {
        if (value < 0 || value > ushort.MaxValue) throw Errors.Unsupported("catalog count or ordinal out of range");
        writer.U16((ushort)value);
    }
}
