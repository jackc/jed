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
        foreach (var domain in catalog.Domains ?? []) directory.Collect(domain.Base, domain.Base.IntervalFields);
        foreach (var table in catalog.Tables)
        {
            foreach (var check in table.Checks ?? []) directory.CollectDependencies(check.HostDependencies);
            foreach (var index in table.Indexes ?? []) directory.CollectDependencies(index.HostDependencies);
        }
        directory.Freeze();
        return directory;
    }
    private void CollectDependencies(CatalogHostDependency[]? dependencies)
    {
        foreach (var dependency in dependencies ?? [])
            foreach (var type in dependency.Arguments.Append(dependency.Result)) Add(type, -1);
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
        // A typmod whose class-rule class is not the entry's class is a pair (layout-classes.md §13.7 7i).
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
        if (entry.Type.Host is { } host)
        {
            writer.String(host.ComponentId); writer.U32(host.Version);
            writer.Byte((byte)host.Class.Kind); if (host.Class.Kind == HostClassKind.Bytes) writer.Byte((byte)host.Class.Width);
            var kind = host.CustomKey is not null ? 0x07 : host.IsNotComparable ? 0x18 : 0;
            var gist = host.GistOpclass is not null || host.Gist is not null ? 0x40 : 0;
            writer.Byte((byte)(kind | gist | (entry.Pairs.Count != 0 ? 0x20 : 0)));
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
    internal sealed record Resolved(string Name, SqlType Type, int[] PairTypmods);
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
            if ((flags & 0x80) != 0 || kind is not (0 or 0x07 or 0x18) || kind != 0 && classCode != 0 ||
                (flags & 0x40) != 0 && classCode is 1 or 2 or 3 or 4 || (flags & 0x20) != 0 && (kind != 0 || (flags & 0x40) != 0))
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
            SqlType type;
            if (component.Length == 0)
            {
                var preload = PreloadOf(name);
                if (preload is null || version != 1 || preload.Class != classCode || preload.Width != width || preload.Flags != flags)
                    throw new SqlException(SqlStates.DataCorrupted, $"type {name} in the file's type directory is not available");
                type = ScalarCatalog.Facts.First(fact => fact.Type.Kind == preload.Kind).Type;
            }
            else
            {
                if (!HostType.ValidName.IsMatch(name) || name.Length > 63 || PreloadOf(name) is not null || classCode is 5 or 6 or 8 or 9 or 10)
                    throw StorageFormat.Corrupt("invalid host type directory entry");
                var host = hosts?.Find(name);
                var expectedKind = host is null ? -1 : host.CustomKey is not null ? 0x07 : host.IsNotComparable ? 0x18 : 0;
                if (host is null || host.ComponentId != component || host.Version != version || (byte)host.Class.Kind != classCode ||
                    (classCode == 7 && host.Class.Width != width) || expectedKind != kind || ((flags & 0x40) != 0) != (host.GistOpclass is not null || host.Gist is not null) ||
                    pairs.Any(pair => HostTypmods.UseClass(host, pair.Typmod) != pair.Class))
                    throw new SqlException(SqlStates.DataCorrupted, $"host type {name} is not available");
                type = host.Type;
            }
            directory.read.Add(new(name, type, pairs.Select(pair => pair.Typmod).ToArray()));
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
            if (!host.HasTypmod) throw StorageFormat.Corrupt("typmod on a host type without one");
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
