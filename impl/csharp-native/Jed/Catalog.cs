using System.Buffers.Binary;

namespace Jed;

internal sealed record CatalogColumn(string Name, TypeSpec Type, bool NotNull = false, SqlValue? Default = null,
    string? DefaultExpression = null, bool Identity = false, bool IdentityAlways = false, string? Collation = null,
    byte IntervalFields = 0)
{
    internal Collation? CollationData { get; init; }
    internal bool CollationSkew { get; init; }
    // generated-columns.md §6: a stored generated column's canonical expression text.
    // It is not a default; no default-applying path reads it.
    internal string? Generated { get; init; }
    internal CatalogHostDependency[]? GeneratedDependencies { get; init; }
    // §5: a virtual generated column (format v62 flag bit 0); its slot is always NULL.
    internal bool Virtual { get; init; }
}
internal sealed record CatalogHostDependency(string Name, SqlType[] Arguments, SqlType Result, string Component, uint Version)
{
    internal bool SqlDefinition { get; init; }
    internal string[] Roles { get; init; } = [""];
    // A spelling in place of a type reference (v85 or v91), result last.
    internal string?[]? Spellings { get; init; }
    internal string ArgumentName(int index) => Spellings?[index] ?? TypeDirectory.NameOf(Arguments[index]);
}
internal sealed record CatalogOpclass(SqlType Type, string Name, string Component, uint Version)
{
    internal static CatalogOpclass? Gin(SqlType type) => type.Host is { GinOpclass: { } op } host
        ? new(type, op.Name, op.ComponentId ?? host.ComponentId, op.Version ?? host.Version) : null;
    internal static CatalogOpclass? Resolve(SqlType type, string? name = null) => type.Host is { } host && host.SelectGist(name) is { Usable: true } op
        ? new(type, op.Name, op.ComponentId ?? host.ComponentId, op.Version) : null;
}
internal sealed record CatalogCheck(string Name, string Expression, CatalogHostDependency[]? HostDependencies = null);
internal sealed record CatalogIndexKey(int Column, string? Expression = null, byte Options = 0)
{
    internal Collation? CollationData { get; init; }
    internal bool CollationSkew { get; init; }
    internal TypeSpec? GistExpressionType { get; init; }
    internal TypeSpec GistType(CatalogTable table)
    {
        var spec = GistExpressionType ?? table.Columns[Column].Type;
        if (Opclass is null) return spec;
        var selected = CatalogOpclass.Resolve(spec.Type, Opclass.Name) == Opclass ? spec.Type.Host?.SelectGist(Opclass.Name) : HostGistOpclass.Missing;
        return spec with { SelectedGist = selected };
    }
    internal CatalogOpclass? Opclass { get; init; }
}
internal sealed record CatalogTimezoneDependency(string Name, string Version, uint Checksum);
internal sealed record CatalogIndex(string Name, CatalogIndexKey[] Keys, byte Kind = 0, uint Root = 0,
    bool Unique = false, bool IsConstraint = false, string? Predicate = null,
    CatalogHostDependency[]? HostDependencies = null, CatalogTimezoneDependency[]? TimezoneDependencies = null,
    bool DynamicTimezone = false)
{
    internal ReadOnlyMemory<byte> RootTag { get; init; }
    internal StorageTreeShape? Shape { get; init; }
    internal GistTree? Gist { get; init; }
    internal DatabaseDomain? Domain { get; init; }
}
internal sealed record CatalogForeignKey(string Name, int[] Columns, string Parent, int[] ParentColumns,
    byte OnDelete = 0, byte OnUpdate = 0, bool MatchFull = false);
internal sealed record CatalogExclusion(string Name, string Index, int[] Columns, byte[] Operators, string?[]? Symbols = null);
internal sealed record CatalogTable(string Name, CatalogColumn[] Columns, int[] PrimaryKey,
    uint Root = 0, long RowCount = 0, CatalogCheck[]? Checks = null, CatalogIndex[]? Indexes = null,
    CatalogForeignKey[]? ForeignKeys = null, CatalogExclusion[]? Exclusions = null)
{
    // A committed single-leaf root retains its in-session records. Large values
    // written in this handle still own their resident payload until demotion.
    internal StorageRecord[]? ResidentRoot { get; init; }
    internal byte OnCommit { get; init; }
    internal ReadOnlyMemory<byte> RootTag { get; init; }
    internal StorageTreeShape? Shape { get; init; }
    internal DatabaseDomain? Domain { get; init; }
    internal StorageLeafSchema LeafSchema()
    {
        var keyOffsets = Enumerable.Repeat(-1, Columns.Length).ToArray(); var offset = 0;
        foreach (var ordinal in PrimaryKey)
        {
            var type = Columns[ordinal].Type.Type.Kind;
            if (type is not (SqlKind.I16 or SqlKind.I32 or SqlKind.I64 or SqlKind.Boolean or SqlKind.Uuid or
                SqlKind.Date or SqlKind.Timestamp or SqlKind.Timestamptz or SqlKind.Time)) break;
            keyOffsets[ordinal] = offset; offset += StoredValues.Width(Columns[ordinal].Type);
        }
        var fixedKey = PrimaryKey.Length == 0 ? 8 : 0;
        if (PrimaryKey.Length != 0)
        {
            foreach (var ordinal in PrimaryKey)
            {
                var type = Columns[ordinal].Type.Type.Kind;
                if (type is not (SqlKind.I16 or SqlKind.I32 or SqlKind.I64 or SqlKind.Boolean or SqlKind.Uuid or
                    SqlKind.Date or SqlKind.Timestamp or SqlKind.Timestamptz or SqlKind.Time or SqlKind.F32 or SqlKind.F64 or SqlKind.Interval))
                { fixedKey = 0; break; }
                fixedKey += StoredValues.Width(Columns[ordinal].Type);
            }
            if (fixedKey > ushort.MaxValue) fixedKey = 0;
        }
        return new(Columns.Select((column, index) => new StorageColumn(StoredValues.Width(column.Type), keyOffsets[index],
            (column.Type.Type.IsHost ? IntegerLayout(HostCarrier.UseClass(column.Type)) : IntegerLayout(column.Type.Type)) || column.Type.Type.Kind == SqlKind.Decimal && StoredValues.Width(column.Type) is > 0 and <= 8,
            column.Type.Type.Kind is SqlKind.Text or SqlKind.Bpchar or SqlKind.Bytea or SqlKind.Json or SqlKind.Jsonpath || column.Type.Type.IsHost && HostCarrier.UseClass(column.Type).Kind == HostClassKind.Varbytes,
            column.Type.Type.Kind == SqlKind.Array && IntegerLayout(column.Type.Type.Element!) ? StoredValues.Width(new(column.Type.Type.Element!)) : 0,
            column.Type.Type.Kind == SqlKind.Boolean || column.Type.Type.IsHost && HostCarrier.UseClass(column.Type).Kind == HostClassKind.Bool)).ToArray(), fixedKey);
    }
    // layout-classes.md §3: integer-class bodies (the integer types, temporal instants, integer-class
    // host types and bytes(2/4/8)) take kinds 1/6 as scalars and kind 4 as array elements (format v68).
    private static bool IntegerLayout(SqlType type) =>
        type.Kind is SqlKind.I16 or SqlKind.I32 or SqlKind.I64 or SqlKind.Date or SqlKind.Timestamp or SqlKind.Timestamptz or SqlKind.Time ||
        type.Host is { } host && IntegerLayout(host.Class);
    private static bool IntegerLayout(HostClass hostClass) =>
        hostClass is { Kind: HostClassKind.Int16 or HostClassKind.Int32 or HostClassKind.Int64 } or { Kind: HostClassKind.Bytes, Width: 2 or 4 or 8 };

    internal StorageRecord EncodeRow(IReadOnlyList<SqlValue> values, long rowid = 0)
    {
        if (values.Count != Columns.Length) throw new ArgumentException("row width differs from schema");
        var writer = new WireWriter();
        if (PrimaryKey.Length == 0) writer.Bytes(KeyEncoding.Integer(rowid, 8));
        else foreach (var ordinal in PrimaryKey) writer.Bytes(KeyEncoding.Encode(values[ordinal], collation: Columns[ordinal].CollationData, use: Columns[ordinal].Type));
        var cells = new byte[]?[values.Count];
        for (var i = 0; i < cells.Length; i++) cells[i] = StoredValues.Leaf(values[i], Columns[i].Type);
        return new(writer.ToArray(), cells);
    }

    internal SqlValue[] DecodeRow(StorageRecord record)
    {
        if (record.Cells.Length != Columns.Length) throw StorageFormat.Corrupt("row width differs from schema");
        var values = new SqlValue[Columns.Length];
        for (var i = 0; i < values.Length; i++)
            values[i] = record.Cells[i] is { } cell ? StoredValues.FromLeaf(cell.AsMemory(), Columns[i].Type) : SqlValue.Null(Columns[i].Type.Type);
        return values;
    }
}

internal sealed partial record Catalog(CatalogTable[] Tables, CatalogComposite[]? Types = null,
    CatalogSequence[]? Sequences = null, CatalogCollation[]? Collations = null,
    CatalogStatistic[]? Statistics = null, CatalogView[]? Views = null)
{
    // v56: the committed catalog tree's retained interior shape and its
    // entries, which a commit diffs against (format.md *Catalog*, *Commit*).
    internal StorageTreeShape? TreeShape { get; init; }
    internal CatalogEntry[]? TreeEntries { get; init; }
    internal Catalog() : this([]) { }
    // enum.md §4: enum types (catalog group 8), each its current label table.
    internal EnumDefinition[]? Enums { get; init; }
    internal EnumDefinition? FindEnum(string name) => (Enums ?? []).FirstOrDefault(item => item.Name == name) ?? TypeParent?.FindEnum(name);
    internal bool HasTypeName(string name) => (Types ?? []).Any(type => type.Name == name) || (Enums ?? []).Any(item => item.Name == name) || (Domains ?? []).Any(item => item.Name == name);
    // domain.md: domains (catalog group 9).
    internal CatalogDefinition[] Definitions { get; init; } = [];
    internal CatalogDomain[]? Domains { get; init; }
    internal bool AnyDomains => Domains is { Length: > 0 } || TypeParent?.AnyDomains == true;
    internal CatalogDomain? FindDomain(string name) => (Domains ?? []).FirstOrDefault(item => item.Name == name) ?? TypeParent?.FindDomain(name);
    // A domain name read as its erased base spec (no use recorded); null for any other name.
    internal TypeSpec? DomainSpec(string name) => FindDomain(name) is { } domain ? domain.Base with { Domain = null, Plan = null } : null;
    internal TypeSpec ParseType(string text) => SqlTypes.ParseSpec(text, name => NamedType(name) ??
        (AttachedMain?.NamedType(name) is not null ? throw Errors.Unsupported("a user-defined type in an attached database") : null), name => DomainSpec(name) ??
        (AttachedMain?.FindDomain(name) is not null ? throw Errors.Unsupported("a domain in an attached database") : null), FindHostType);
    // host-types.md §2: a host type is found after the built-in types, before the database's own.
    internal HostType? FindHostType(string name) => BoundEnvironment?.Hosts.Find(name);
    // A cast target: its spec plus the compiled domain check plan (domain.md §3, §4.6).
    internal TypeSpec CastType(string text, TemporalContext? context)
    {
        var spec = ParseType(text);
        return AnyDomains && DomainPlan.For(spec, this, context) is { } plan ? spec with { Plan = plan } : spec;
    }

    internal SqlType? NamedType(string name)
    {
        if ((Enums ?? []).FirstOrDefault(item => item.Name == name) is { } enumType) return SqlType.Enum(enumType);
        var composite = (Types ?? []).FirstOrDefault(type => type.Name == name);
        if (composite is null) return TypeParent?.NamedType(name);
        return SqlType.Composite(name, composite.Fields.Select(field => new SqlField(field.Name, field.Type.Type, field.NotNull,
            field.Type.Precision, field.Type.Scale, field.Type.Length, field.IntervalFields) { Domain = field.Type.Domain, Typmod = field.Type.Typmod }));
    }
    internal Catalog BindTypes()
    {
        var definitions = (Types ?? []).ToDictionary(type => type.Name, StringComparer.Ordinal);
        var domains = (Domains ?? []).ToDictionary(domain => domain.Name, StringComparer.Ordinal);
        var resolved = new Dictionary<string, SqlType>(StringComparer.Ordinal);
        var erased = new Dictionary<string, TypeSpec>(StringComparer.Ordinal);
        var erasing = new HashSet<string>(StringComparer.Ordinal);
        SqlType Bind(SqlType type, int depth)
        {
            if (depth > 128) throw StorageFormat.Corrupt("composite dependency nesting limit");
            if (type.Kind == SqlKind.Array) return SqlType.Array(Bind(type.Element!, depth + 1));
            if (type.Kind == SqlKind.Enum) return SqlType.Enum(FindEnum(type.Identity!) ?? throw StorageFormat.Corrupt("missing enum type"));
            if (type.Kind != SqlKind.Composite) return type;
            var name = type.Identity!;
            if (resolved.TryGetValue(name, out var existing)) return existing;
            if (!definitions.TryGetValue(name, out var definition))
            {
                if (name != "record" && TypeParent?.NamedType(name) is { Kind: SqlKind.Composite } inherited) return inherited;
                throw StorageFormat.Corrupt("missing composite type");
            }
            var result = SqlType.Composite(name, definition.Fields.Select(field =>
            {
                var spec = BindSpec(field.Type, depth + 1);
                return new SqlField(field.Name, spec.Type, field.NotNull, spec.Precision, spec.Scale, spec.Length, field.IntervalFields) { Domain = spec.Domain, Typmod = spec.Typmod };
            }));
            resolved.Add(name, result); return result;
        }
        // domain.md §7: a domain's erased base, following code-22 references (a cycle or dangling name is corrupt).
        TypeSpec Erase(string name, int depth)
        {
            if (erased.TryGetValue(name, out var done)) return done;
            if (!domains.TryGetValue(name, out var domain))
            {
                if (TypeParent?.DomainSpec(name) is { } inherited) return inherited;
                throw StorageFormat.Corrupt("missing domain");
            }
            if (!erasing.Add(name)) throw StorageFormat.Corrupt("domain base cycle");
            var result = BindSpec(domain.Base, depth + 1) with { Domain = null };
            erasing.Remove(name); erased[name] = result; return result;
        }
        TypeSpec BindSpec(TypeSpec spec, int depth)
        {
            if (depth > 128) throw StorageFormat.Corrupt("composite dependency nesting limit");
            if (spec.Domain is not { } use) return spec with { Type = Bind(spec.Type, depth) };
            var baseSpec = Erase(use.Name, depth);
            if (!use.Element) return baseSpec with { Domain = use };
            if (baseSpec.Type.Kind == SqlKind.Array) throw StorageFormat.Corrupt("array of a domain over an array");
            return baseSpec with { Type = SqlType.Array(baseSpec.Type), Domain = use };
        }
        foreach (var name in domains.Keys) _ = Erase(name, 0);
        foreach (var name in definitions.Keys) _ = Bind(SqlType.Composite(name), 0);
        return this with
        {
            Domains = Domains is null ? null : Domains.Select(domain => domain with { Base = BindSpec(domain.Base, 0) }).ToArray(),
            Types = (Types ?? []).Select(type => type with { Fields = type.Fields.Select(field => field with { Type = BindSpec(field.Type, 0) }).ToArray() }).ToArray(),
            Tables = Tables.Select(table => table with { Columns = table.Columns.Select(column => column with { Type = BindSpec(column.Type, 0) }).ToArray() }).ToArray()
        };
    }

    internal static ValueTask<Catalog> ReadAsync(StoragePager pager, StorageMeta meta, CancellationToken cancellationToken = default, HostRegistry? hosts = null) => ReadAsync(pager, meta, default, cancellationToken, hosts);
    internal static ValueTask<Catalog> ReadAsync(StoragePager pager, StorageEncryptedMeta meta, CancellationToken cancellationToken = default, HostRegistry? hosts = null) => ReadAsync(pager, meta.Header, meta.RootTag, cancellationToken, hosts);
    private static async ValueTask<Catalog> ReadAsync(StoragePager pager, StorageMeta meta, ReadOnlyMemory<byte> rootTag, CancellationToken cancellationToken, HostRegistry? hosts)
    {
        var (shape, entries) = await CatalogTree.ReadAsync(pager, meta, rootTag, cancellationToken).ConfigureAwait(false);
        var builder = CatalogTree.Parse(entries, meta, pager.Encrypted, hosts);
        var catalog = new Catalog(builder.Tables.ToArray(), builder.Types.ToArray(),
            builder.Sequences.ToArray(), builder.Collations.ToArray(), builder.Statistics.ToArray(), builder.Views.ToArray())
        { TreeShape = shape, TreeEntries = entries, Definitions = builder.Definitions.ToArray(), Enums = builder.Enums.ToArray(), Domains = builder.Domains.Count == 0 ? null : builder.Domains.ToArray() };
        Catalog bound;
        try { bound = catalog.BindTypes(); }
        catch (SqlException error) when (error.SqlState == SqlStates.ProgramLimitExceeded) { throw StorageFormat.Corrupt("composite nesting exceeds format limit"); }
        // Validation decodes statistic values, so an enum column's type needs its labels bound first.
        bound.Validate();
        return bound;
    }

    // The entries of this catalog in key order; validation precedes encoding.
    internal List<CatalogEntry> Entries(bool encrypted)
    {
        Validate();
        return CatalogObjectCodec.Entries(this, encrypted);
    }

    private void Validate()
    {
        CatalogValidation.Validate(this);
        var tables = new Dictionary<string, CatalogTable>(StringComparer.Ordinal);
        foreach (var table in Tables)
            if (!tables.TryAdd(table.Name, table)) throw StorageFormat.Corrupt("duplicate table name");
        foreach (var table in tables.Values)
            foreach (var foreign in table.ForeignKeys ?? [])
            {
                if (!tables.TryGetValue(foreign.Parent, out var parent) || foreign.ParentColumns.Length != foreign.Columns.Length)
                    throw StorageFormat.Corrupt("missing foreign-key target");
                for (var i = 0; i < foreign.Columns.Length; i++)
                    if (foreign.ParentColumns[i] < 0 || foreign.ParentColumns[i] >= parent.Columns.Length ||
                        !CatalogValidation.ForeignKeyTypes(table.Columns[foreign.Columns[i]].Type.Type, parent.Columns[foreign.ParentColumns[i]].Type.Type))
                        throw StorageFormat.Corrupt("foreign-key target column mismatch");
            }
    }
}

internal sealed class Utf8NameComparer : IComparer<string>
{
    internal static readonly Utf8NameComparer Instance = new();
    public int Compare(string? left, string? right) => TextEncoding.Utf8.GetBytes(left ?? "").AsSpan().SequenceCompareTo(TextEncoding.Utf8.GetBytes(right ?? ""));
}
