namespace Jed;

// format.md *Type directory entry* (group 10, v74) and *Type reference*: the catalog names
// every scalar type through a per-file directory, one entry per type its references use,
// in ascending byte order of the name; a reference is code 26, the entry's rank and a typmod.
internal sealed class TypeDirectory
{
    internal const byte ScalarCode = 26;
    internal sealed record Preload(string Id, SqlKind Kind, byte Class, byte Width = 0, byte Flags = 0);
    // scalars.toml ids, layout_classes.toml class codes; bpchar's custom rules set bits 0-2,
    // json's and jsonpath's `none` equality and order bits 3-4.
    internal static readonly Preload[] Preloaded =
    [
        new("i16", SqlKind.I16, 2), new("i32", SqlKind.I32, 3), new("i64", SqlKind.I64, 4),
        new("date", SqlKind.Date, 3), new("time", SqlKind.Time, 4), new("timestamp", SqlKind.Timestamp, 4),
        new("timestamptz", SqlKind.Timestamptz, 4), new("boolean", SqlKind.Boolean, 1), new("f32", SqlKind.F32, 5),
        new("f64", SqlKind.F64, 6), new("text", SqlKind.Text, 0), new("bpchar", SqlKind.Bpchar, 0, Flags: 0x07),
        new("decimal", SqlKind.Decimal, 9), new("interval", SqlKind.Interval, 8), new("bytea", SqlKind.Bytea, 0),
        new("uuid", SqlKind.Uuid, 7, 16), new("json", SqlKind.Json, 0, Flags: 0x18), new("jsonb", SqlKind.Jsonb, 10),
        new("jsonpath", SqlKind.Jsonpath, 0, Flags: 0x18),
    ];
    private static readonly SqlKind[] RangeElements = [SqlKind.I32, SqlKind.I64, SqlKind.Decimal, SqlKind.Timestamp, SqlKind.Timestamptz, SqlKind.Date];

    internal sealed class Entry(string name, SqlType type)
    {
        internal string Name { get; } = name;
        internal SqlType Type { get; } = type;
        internal SortedDictionary<int, HostClass> Pairs { get; } = [];
    }
    private readonly Dictionary<string, Entry> byName = new(StringComparer.Ordinal);
    private Entry[] ordered = [];
    private Dictionary<string, int> indices = new(StringComparer.Ordinal);
    internal IReadOnlyList<Entry> Entries => ordered;

    internal static string NameOf(SqlType scalar) => scalar.Host is { } host ? host.Name
        : Preloaded.FirstOrDefault(item => item.Kind == scalar.Kind)?.Id ?? throw Errors.Type("type cannot be stored");
    internal static Preload? PreloadOf(string name) => Preloaded.FirstOrDefault(item => item.Id == name);

    // ---- writing --------------------------------------------------------------------------
    internal static TypeDirectory Build(Catalog catalog)
    {
        var directory = new TypeDirectory();
        foreach (var table in catalog.Tables) foreach (var column in table.Columns) directory.Collect(column.Type, column.IntervalFields);
        foreach (var composite in catalog.Types ?? []) foreach (var field in composite.Fields) directory.Collect(field.Type, field.IntervalFields);
        foreach (var domain in catalog.Domains ?? [])
        {
            directory.Collect(domain.Base, domain.Base.IntervalFields);
            foreach (var check in domain.Checks) directory.CollectDependencies(check.HostDependencies);
        }
        foreach (var table in catalog.Tables)
        {
            foreach (var check in table.Checks ?? []) directory.CollectDependencies(check.HostDependencies);
            foreach (var column in table.Columns) directory.CollectDependencies(column.GeneratedDependencies);
            foreach (var index in table.Indexes ?? [])
            {
                directory.CollectDependencies(index.HostDependencies);
                foreach (var key in index.Keys)
                {
                    if (key.GistExpressionType is { } descriptor) directory.Collect(descriptor, 0);
                    if (key.Opclass is { } opclass) directory.Add(opclass.Type, -1);
                }
            }
        }
        directory.Freeze();
        return directory;
    }
    private void CollectDependencies(CatalogHostDependency[]? dependencies)
    {
        foreach (var dependency in dependencies ?? [])
            for (var i = 0; i <= dependency.Arguments.Length; i++)
            {
                var type = i == dependency.Arguments.Length ? dependency.Result : dependency.Arguments[i];
                if (dependency.Spellings?[i] is null && type != SqlType.Unknown) Add(type, -1);
            }
    }
    private void Collect(TypeSpec spec, byte intervalFields)
    {
        if (spec.Domain is not null) return;
        var type = spec.Type;
        switch (type.Kind)
        {
            case SqlKind.Composite or SqlKind.Enum: return;
            case SqlKind.Array:
                if (type.Element!.Kind is SqlKind.Composite or SqlKind.Enum) return;
                Add(type.Element, Typmod(type.Element, spec, intervalFields)); return;
            case SqlKind.Range: Add(type.Element!, -1); return;
            default: Add(type, Typmod(type, spec, intervalFields)); return;
        }
    }
    private void Add(SqlType scalar, int typmod)
    {
        var name = NameOf(scalar);
        if (!byName.TryGetValue(name, out var entry)) byName.Add(name, entry = new(name, scalar));
        else if (entry.Type.Host is { } recorded && scalar.Host is { } hostUse &&
            !ReferenceEquals(recorded, hostUse) && !HostDependencies.SameIdentity(recorded, hostUse))
            throw new SqlException(SqlStates.CollationVersionMismatch, "conflicting versions of type " + name);
        // A typmod whose class-rule class is not the entry's class is a pair (layout-classes.md §13.7 7i).
        if (scalar.Host is { Unavailable: not null } placeholder)
        {
            if (typmod >= 0 && placeholder.RecordedPairs.TryGetValue(typmod, out var recorded)) entry.Pairs[typmod] = recorded;
            return;
        }
        if (scalar.Host is { ClassRule: not null } host && typmod >= 0 && HostTypmods.UseClass(host, typmod) is var use && use != host.Class)
            entry.Pairs[typmod] = use;
    }
    private void Freeze()
    {
        ordered = byName.Values.OrderBy(entry => entry.Name, Utf8NameComparer.Instance).ToArray();
        if (ordered.Length > ushort.MaxValue) throw Errors.Unsupported("a catalog naming more than 65535 scalar types");
        indices = ordered.Select((entry, index) => (entry.Name, index)).ToDictionary(item => item.Name, item => item.index, StringComparer.Ordinal);
    }

    internal static int Typmod(SqlType scalar, TypeSpec spec, byte intervalFields)
    {
        if (scalar.IsHost) return spec.Typmod ?? -1;
        switch (scalar.Kind)
        {
            case SqlKind.Text or SqlKind.Bpchar: return spec.Length is { } length and > 0 ? length : -1;
            case SqlKind.Decimal: return spec.Precision is { } p and > 0 ? (p << 16) | ((spec.Scale ?? 0) & 0xFFFF) : -1;
            case SqlKind.Timestamp or SqlKind.Timestamptz or SqlKind.Time: return spec.Precision ?? -1;
            case SqlKind.Interval:
            {
                int fields = intervalFields != 0 ? intervalFields : spec.IntervalFields;
                return fields == 0 && spec.Precision is null ? -1 : (fields << 16) | (spec.Precision ?? 0xFFFF);
            }
            default: return -1;
        }
    }

    // A type reference: its code, then the rest; `flags` is a column's flags byte, which sits
    // between the code and the rest (format.md *Table definition entry*).
    internal static byte Code(TypeSpec spec)
    {
        if (spec.Domain is { } use) return use.Element ? (byte)15 : (byte)22;
        return spec.Type.Kind switch { SqlKind.Composite => 14, SqlKind.Array => 15, SqlKind.Range => 17, SqlKind.Enum => 21, _ => ScalarCode };
    }
    internal void Write(WireWriter writer, TypeSpec spec, byte intervalFields, byte? flags = null)
    {
        var code = Code(spec); writer.Byte(code);
        if (flags is { } value) writer.Byte(value);
        WriteRest(writer, spec, intervalFields, code);
    }
    private void WriteRest(WireWriter writer, TypeSpec spec, byte intervalFields, byte code)
    {
        if (spec.Domain is { } use)
        {
            if (use.Element) writer.Byte(22);
            writer.String(use.Name); return;
        }
        switch (code)
        {
            case 14 or 21: writer.String(spec.Type.Identity!); return;
            case 15:
            {
                var element = spec.Type.Element!;
                if (element.Kind is SqlKind.Composite or SqlKind.Enum) { writer.Byte(element.Kind == SqlKind.Composite ? (byte)14 : (byte)21); writer.String(element.Identity!); return; }
                WriteScalar(writer, element, Typmod(element, spec, intervalFields)); return;
            }
            case 17: WriteScalar(writer, spec.Type.Element!, -1); return;
            default:
                writer.U16((ushort)Index(spec.Type)); writer.U32(unchecked((uint)Typmod(spec.Type, spec, intervalFields))); return;
        }
    }
    internal void WriteScalar(WireWriter writer, SqlType scalar, int typmod)
    {
        writer.Byte(ScalarCode); writer.U16((ushort)Index(scalar)); writer.U32(unchecked((uint)typmod));
    }
    private int Index(SqlType scalar) => indices.TryGetValue(NameOf(scalar), out var index) ? index : throw new InvalidOperationException("type missing from directory: " + NameOf(scalar));

    internal static byte[] Body(Entry entry)
    {
        var writer = new WireWriter();
        if (entry.Type.Host is { Unavailable: not null } placeholder)
        {
            // host-types.md §9: an unavailable entry is written back as the file recorded it.
            writer.String(placeholder.ComponentId); writer.U32(placeholder.Version);
            writer.Byte((byte)placeholder.Class.Kind); if (placeholder.Class.Kind == HostClassKind.Bytes) writer.Byte((byte)placeholder.Class.Width);
            writer.Byte((byte)((placeholder.RecordedFlags & ~0x20) | (entry.Pairs.Count != 0 ? 0x20 : 0)));
            if (entry.Pairs.Count != 0)
            {
                writer.U16((ushort)entry.Pairs.Count);
                foreach (var (typmod, use) in entry.Pairs)
                {
                    writer.U32((uint)typmod); writer.Byte((byte)use.Kind);
                    if (use.Kind == HostClassKind.Bytes) writer.Byte((byte)use.Width);
                }
            }
            return writer.ToArray();
        }
        if (entry.Type.Host is { } host)
        {
            writer.String(host.ComponentId); writer.U32(host.Version);
            writer.Byte((byte)host.Class.Kind); if (host.Class.Kind == HostClassKind.Bytes) writer.Byte((byte)host.Class.Width);
            var kind = host.CustomKey is not null ? 0x07 : host.IsNotComparable ? 0x18 : 0;
            var gist = host.GistOpclass is not null || host.Gist is not null ? 0x40 : 0;
            writer.Byte((byte)(kind | gist | (host.NumericStorage ? 0x80 : 0) | (entry.Pairs.Count != 0 ? 0x20 : 0)));
            if (entry.Pairs.Count != 0)
            {
                writer.U16((ushort)entry.Pairs.Count);
                foreach (var (typmod, use) in entry.Pairs)
                {
                    writer.U32((uint)typmod); writer.Byte((byte)use.Kind);
                    if (use.Kind == HostClassKind.Bytes) writer.Byte((byte)use.Width);
                }
            }
            return writer.ToArray();
        }
        var preload = PreloadOf(entry.Name)!;
        writer.U16(0); writer.U32(1); writer.Byte(preload.Class);
        if (preload.Class == 7) writer.Byte(preload.Width);
        writer.Byte(preload.Flags);
        return writer.ToArray();
    }

    // ---- reading --------------------------------------------------------------------------
    internal sealed record Resolved(string Name, SqlType Type, int[] PairTypmods)
    {
        // The entry's recorded identity, for a placeholder (host-types.md §9).
        internal string Component { get; init; } = "";
        internal uint Version { get; init; }
        internal HostClass Class { get; init; }
        internal byte ClassCode { get; init; }
        internal byte Flags { get; init; }
        internal Dictionary<int, HostClass> Pairs { get; init; } = [];
        internal SqlType Placeholder(string reason) => HostType.Placeholder(Name, Component, Version, Class, Flags, Pairs, reason).Type;
    }
    private readonly List<Resolved> read = [];
    private readonly HashSet<int> used = [];
    private readonly Dictionary<int, HashSet<int>> usedTypmods = [];

    internal static TypeDirectory Read(IEnumerable<(string Name, byte[] Body)> entries, HostRegistry? hosts)
    {
        var directory = new TypeDirectory();
        foreach (var (name, body) in entries)
        {
            var reader = new WireReader(body);
            var component = reader.String(); var version = reader.U32(); var classCode = reader.Byte();
            if (classCode > 10) throw StorageFormat.Corrupt("unknown layout class code");
            byte width = 0;
            if (classCode == 7) { width = reader.Byte(); if (width == 0) throw StorageFormat.Corrupt("zero bytes class width"); }
            var flags = reader.Byte(); var kind = flags & 0x1F;
            if ((flags & 0x80) != 0 && (classCode != 9 || component.Length == 0) || kind is not (0 or 0x07 or 0x18) || kind != 0 && classCode != 0 ||
                (flags & 0x40) != 0 && classCode is not (0 or 1 or 2 or 3 or 4 or 7) || (flags & 0x20) != 0 && (kind != 0 || (flags & 0x40) != 0))
                throw StorageFormat.Corrupt("invalid type directory flags");
            var pairs = new List<(int Typmod, HostClass Class)>();
            if ((flags & 0x20) != 0)
            {
                var count = reader.U16(); if (count == 0) throw StorageFormat.Corrupt("empty type directory pairs");
                for (var i = 0; i < count; i++)
                {
                    var typmod = unchecked((int)reader.U32()); var pairClass = reader.Byte(); byte pairWidth = 0;
                    if (pairClass == 7) { pairWidth = reader.Byte(); if (pairWidth == 0) throw StorageFormat.Corrupt("zero bytes class width"); }
                    if (typmod < 0 || pairs.Count != 0 && pairs[^1].Typmod >= typmod || pairClass == classCode && pairWidth == width ||
                        pairClass is not (0 or 1 or 2 or 3 or 4 or 7) || Lane(pairClass) != Lane(classCode))
                        throw StorageFormat.Corrupt("invalid type directory pair");
                    pairs.Add((typmod, new HostClass((HostClassKind)pairClass, pairWidth)));
                }
            }
            reader.Finish();
            var entry = new Resolved(name, SqlType.Unknown, pairs.Select(pair => pair.Typmod).ToArray())
            {
                Component = component, Version = version, ClassCode = classCode, Flags = (byte)flags,
                Class = new HostClass((HostClassKind)classCode, width),
                Pairs = pairs.ToDictionary(pair => pair.Typmod, pair => pair.Class),
            };
            var gist = (flags & 0x40) != 0;
            SqlType type;
            if (component.Length == 0)
            {
                var preload = PreloadOf(name);
                if (preload is not null && version == 1 && preload.Class == classCode && preload.Width == width && preload.Flags == flags && pairs.Count == 0)
                    type = ScalarCatalog.Facts.First(fact => fact.Type.Kind == preload.Kind).Type;
                else
                {
                    // host-types.md §9: a preloaded entry that does not match the running jed is unavailable,
                    // and one whose class no host type could claim fails the open.
                    var reason = preload is null ? "it is not a type of this version of jed"
                        : version != 1 ? $"the database was written with version {version}, but version 1 is preloaded"
                        : $"the database was written with layout {HostType.LayoutName(classCode, width, gist, kind)}, but layout {HostType.LayoutName(preload.Class, preload.Width, false, preload.Flags & 0x1F)} is preloaded";
                    if (classCode is not (0 or 1 or 2 or 3 or 4 or 7)) throw new SqlException(SqlStates.CollationVersionMismatch, $"type \"{name}\" is not available: {reason}");
                    type = entry.Placeholder(reason);
                }
            }
            else
            {
                if (!HostType.ValidName.IsMatch(name) || name.Length > 63 || PreloadOf(name) is not null)
                    throw StorageFormat.Corrupt("invalid host type directory entry");
                var host = hosts?.Find(name);
                var registeredKind = host is null ? -1 : host.CustomKey is not null ? 0x07 : host.IsNotComparable ? 0x18 : 0;
                var registeredGist = host is not null && (host.GistOpclass is not null || host.Gist is not null);
                string? reason = null;
                if (host is null) reason = "it is not registered";
                else if (host.ComponentId != component || host.Version != version)
                    reason = $"the database was written with component \"{component}\" version {version}, but component \"{host.ComponentId}\" version {host.Version} is registered";
                else if ((byte)host.Class.Kind != classCode || classCode == 7 && host.Class.Width != width || registeredKind != kind || registeredGist != gist)
                    reason = $"the database was written with layout {HostType.LayoutName(classCode, width, gist, kind)}, but layout {HostType.LayoutName((byte)host.Class.Kind, host.Class.Width, registeredGist, registeredKind)} is registered";
                else if (host.NumericStorage != ((flags & 0x80) != 0)) reason = "decimal storage modifier mismatch";
                else foreach (var (typmod, pairClass) in pairs)
                    if (UseMismatch(host, typmod, pairClass) is { } mismatch) { reason = mismatch; break; }
                type = reason is null ? host!.Type : entry.Placeholder(reason);
            }
            directory.read.Add(entry with { Type = type });
        }
        return directory;
    }
    private static int Lane(byte classCode) => classCode switch { 2 or 3 or 4 => 1, 0 or 7 => 2, 1 => 3, _ => 0 };

    internal static bool IsScalarCode(byte code) => code == ScalarCode;
    internal (SqlType Type, int Typmod) ReadScalar(ref WireReader reader)
    {
        var index = reader.U16(); var typmod = unchecked((int)reader.U32());
        if (index >= read.Count || typmod < -1) throw StorageFormat.Corrupt("invalid type reference");
        used.Add(index);
        if (typmod >= 0 && (read[index].Flags & 128) != 0 &&
            ((typmod >> 16) is < 1 or > 1000 || unchecked((short)typmod) is < -1000 or > 1000))
            throw StorageFormat.Corrupt("invalid decimal class modifier");
        if (typmod >= 0) { if (!usedTypmods.TryGetValue(index, out var set)) usedTypmods.Add(index, set = []); set.Add(typmod); }
        return (read[index].Type, typmod);
    }
    // The spec a scalar reference names; `XX001` for a typmod its type does not pack.
    internal static TypeSpec Apply(SqlType scalar, int typmod, out byte intervalFields)
    {
        intervalFields = 0;
        if (typmod == -1) return new(scalar);
        if (scalar.Host is { } host)
        {
            // host-types.md §9: a typmod on a type registered without one makes the entry unavailable
            // (decided once every reference is read); an unavailable type keeps its recorded typmod.
            if (host.NumericStorage && (typmod >> 16 is < 1 or > 1000 || unchecked((short)typmod) is < -1000 or > 1000))
                throw StorageFormat.Corrupt("invalid host decimal typmod");

            return new(scalar) { Typmod = typmod };
        }
        switch (scalar.Kind)
        {
            case SqlKind.Text or SqlKind.Bpchar:
                if (typmod is < 1 or > 10485760) throw StorageFormat.Corrupt("invalid character length");
                return new(scalar, Length: typmod);
            case SqlKind.Decimal:
            {
                var precision = typmod >> 16; var scale = unchecked((short)(typmod & 0xFFFF));
                if (precision is < 1 or > 1000 || scale is < -1000 or > 1000) throw StorageFormat.Corrupt("invalid decimal typmod");
                return new(scalar, precision, scale);
            }
            case SqlKind.Timestamp or SqlKind.Timestamptz or SqlKind.Time:
                if (typmod > 6) throw StorageFormat.Corrupt("invalid temporal precision");
                return new(scalar, typmod);
            case SqlKind.Interval:
            {
                var fields = typmod >> 16; var precision = typmod & 0xFFFF;
                if (fields > 13 || precision != 0xFFFF && (precision > 6 || fields is not (0 or 6 or 10 or 12 or 13)))
                    throw StorageFormat.Corrupt("invalid interval typmod");
                intervalFields = (byte)fields;
                return new(scalar, precision == 0xFFFF ? null : precision, IntervalFields: intervalFields);
            }
            default: throw StorageFormat.Corrupt("typmod on a type without one");
        }
    }
    internal TypeSpec ReadRest(ref WireReader reader, byte code, out byte intervalFields)
    {
        intervalFields = 0;
        switch (code)
        {
            case 22: return new(SqlType.I32) { Domain = new(CatalogTableCodec.Name(ref reader), false) };
            case 14: return new(SqlType.Composite(CatalogTableCodec.Name(ref reader)));
            case 21: return new(SqlType.Enum(new EnumDefinition(CatalogTableCodec.Name(ref reader), [])));
            case 15:
            {
                var element = reader.Byte();
                if (element == 22) return new(SqlType.Array(SqlType.I32)) { Domain = new(CatalogTableCodec.Name(ref reader), true) };
                if (element == 14) return new(SqlType.Array(SqlType.Composite(CatalogTableCodec.Name(ref reader))));
                if (element == 21) return new(SqlType.Array(SqlType.Enum(new EnumDefinition(CatalogTableCodec.Name(ref reader), []))));
                if (element != ScalarCode) throw StorageFormat.Corrupt("invalid array element type");
                var (scalar, typmod) = ReadScalar(ref reader);
                var spec = Apply(scalar, typmod, out intervalFields);
                return spec with { Type = SqlType.Array(scalar) };
            }
            case 17:
            {
                if (reader.Byte() != ScalarCode) throw StorageFormat.Corrupt("invalid range element type");
                var (scalar, typmod) = ReadScalar(ref reader);
                // host-types.md §9: a range over an unavailable type cannot be represented.
                if (scalar.Host is { Unavailable: not null } unavailable && unavailable.ComponentId.Length == 0) throw unavailable.UnavailableError();
                if (typmod != -1 || scalar.IsHost || !RangeElements.Contains(scalar.Kind)) throw StorageFormat.Corrupt("invalid range element type");
                var range = RangeCatalog.Facts.First(fact => fact.Element.Kind == scalar.Kind);
                return new(SqlType.Range(range.Element));
            }
            case ScalarCode:
            {
                var (scalar, typmod) = ReadScalar(ref reader);
                return Apply(scalar, typmod, out intervalFields);
            }
            default: throw StorageFormat.Corrupt("invalid type code");
        }
    }
    // host-types.md §9: the reason a use of registered type `host` with `typmod`, recorded in class
    // `recorded`, makes the type unavailable, or null when the registration gives that class.
    private static string? UseMismatch(HostType host, int typmod, HostClass recorded)
    {
        if (!host.HasTypmod) return "the database was written with a type modifier, but the registered type takes none";
        HostClass? use;
        try { use = HostTypmods.UseClass(host, typmod); } catch (SqlException) { use = null; }
        if (use == recorded) return null;
        var shown = use ?? host.Class;
        var gist = host.GistOpclass is not null || host.Gist is not null; var kind = host.CustomKey is not null ? 0x07 : host.IsNotComparable ? 0x18 : 0;
        return $"the database was written with layout {HostType.LayoutName((byte)recorded.Kind, recorded.Width, gist, kind)}, but layout {HostType.LayoutName((byte)shown.Kind, shown.Width, gist, kind)} is registered";
    }
    // host-types.md §9: after every reference is read, a registered entry whose typmod uses the
    // registration would store in another class becomes unavailable. True when an entry changed, so
    // the catalog is read again with the placeholder bound.
    internal bool ApplyUseVerdicts()
    {
        var changed = false;
        for (var i = 0; i < read.Count; i++)
        {
            if (read[i].Type.Host is not { Unavailable: null } host || read[i].Component.Length == 0) continue;
            if (!usedTypmods.TryGetValue(i, out var typmods)) continue;
            foreach (var typmod in typmods.Order())
            {
                var recorded = read[i].Pairs.TryGetValue(typmod, out var pair) ? pair : read[i].Class;
                if (UseMismatch(host, typmod, recorded) is { } reason) { read[i] = read[i] with { Type = read[i].Placeholder(reason) }; changed = true; break; }
            }
        }
        used.Clear(); usedTypmods.Clear();
        return changed;
    }
    // format.md: an entry no reference uses, or a pair for a typmod no reference uses, is XX001.
    internal void VerifyUsed()
    {
        for (var i = 0; i < read.Count; i++)
        {
            if (!used.Contains(i)) throw StorageFormat.Corrupt("unused type directory entry");
            foreach (var typmod in read[i].PairTypmods)
                if (!usedTypmods.TryGetValue(i, out var set) || !set.Contains(typmod)) throw StorageFormat.Corrupt("unused type directory pair");
        }
    }
}
