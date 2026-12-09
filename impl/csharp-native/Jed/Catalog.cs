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
}
internal sealed record CatalogHostDependency(string Name, byte[] Arguments, byte Result, string Component, uint Version);
internal sealed record CatalogCheck(string Name, string Expression, CatalogHostDependency[]? HostDependencies = null);
internal sealed record CatalogIndexKey(int Column, string? Expression = null, byte Options = 0)
{
    internal Collation? CollationData { get; init; }
    internal bool CollationSkew { get; init; }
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
internal sealed record CatalogExclusion(string Name, string Index, int[] Columns, byte[] Operators);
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
                SqlKind.Date or SqlKind.Timestamp or SqlKind.Timestamptz)) break;
            keyOffsets[ordinal] = offset; offset += StoredValues.Width(Columns[ordinal].Type);
        }
        var fixedKey = PrimaryKey.Length == 0 ? 8 : 0;
        if (PrimaryKey.Length != 0)
        {
            foreach (var ordinal in PrimaryKey)
            {
                var type = Columns[ordinal].Type.Type.Kind;
                if (type is not (SqlKind.I16 or SqlKind.I32 or SqlKind.I64 or SqlKind.Boolean or SqlKind.Uuid or
                    SqlKind.Date or SqlKind.Timestamp or SqlKind.Timestamptz or SqlKind.F32 or SqlKind.F64 or SqlKind.Interval))
                { fixedKey = 0; break; }
                fixedKey += StoredValues.Width(Columns[ordinal].Type);
            }
            if (fixedKey > ushort.MaxValue) fixedKey = 0;
        }
        return new(Columns.Select((column, index) => new StorageColumn(StoredValues.Width(column.Type), keyOffsets[index],
            column.Type.Type.Kind is SqlKind.I16 or SqlKind.I32 or SqlKind.I64 or SqlKind.Date or SqlKind.Timestamp or SqlKind.Timestamptz or SqlKind.Decimal,
            column.Type.Type.Kind is SqlKind.Text or SqlKind.Bytea or SqlKind.Json,
            column.Type.Type.Kind == SqlKind.Array && column.Type.Type.Element!.IsInteger() ? StoredValues.Width(new(column.Type.Type.Element!)) : 0)).ToArray(), fixedKey);
    }

    internal StorageRecord EncodeRow(IReadOnlyList<SqlValue> values, long rowid = 0)
    {
        if (values.Count != Columns.Length) throw new ArgumentException("row width differs from schema");
        var writer = new WireWriter();
        if (PrimaryKey.Length == 0) writer.Bytes(KeyEncoding.Integer(rowid, 8));
        else foreach (var ordinal in PrimaryKey) writer.Bytes(KeyEncoding.Encode(values[ordinal], collation: Columns[ordinal].CollationData));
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
    internal bool HasTypeName(string name) => (Types ?? []).Any(type => type.Name == name) || (Enums ?? []).Any(item => item.Name == name);

    internal SqlType? NamedType(string name)
    {
        if ((Enums ?? []).FirstOrDefault(item => item.Name == name) is { } enumType) return SqlType.Enum(enumType);
        var composite = (Types ?? []).FirstOrDefault(type => type.Name == name);
        if (composite is null) return TypeParent?.NamedType(name);
        return SqlType.Composite(name, composite.Fields.Select(field => new SqlField(field.Name, field.Type.Type, field.NotNull,
            field.Type.Precision, field.Type.Scale, field.Type.Length, field.IntervalFields)));
    }
    internal Catalog BindTypes()
    {
        var definitions = (Types ?? []).ToDictionary(type => type.Name, StringComparer.Ordinal);
        var resolved = new Dictionary<string, SqlType>(StringComparer.Ordinal);
        SqlType Bind(SqlType type, int depth)
        {
            if (depth > 128) throw StorageFormat.Corrupt("composite dependency nesting limit");
            if (type.Kind == SqlKind.Array) return SqlType.Array(Bind(type.Element!, depth + 1));
            if (type.Kind == SqlKind.Enum) return SqlType.Enum(FindEnum(type.Identity!) ?? throw StorageFormat.Corrupt("missing enum type"));
            if (type.Kind != SqlKind.Composite) return type;
            var name = type.Identity!;
            if (resolved.TryGetValue(name, out var existing)) return existing;
            if (!definitions.TryGetValue(name, out var definition)) throw StorageFormat.Corrupt("missing composite type");
            var result = SqlType.Composite(name, definition.Fields.Select(field => new SqlField(field.Name, Bind(field.Type.Type, depth + 1), field.NotNull,
                field.Type.Precision, field.Type.Scale, field.Type.Length, field.IntervalFields)));
            resolved.Add(name, result); return result;
        }
        foreach (var name in definitions.Keys) _ = Bind(SqlType.Composite(name), 0);
        return this with
        {
            Types = (Types ?? []).Select(type => type with { Fields = type.Fields.Select(field => field with { Type = field.Type with { Type = Bind(field.Type.Type, 0) } }).ToArray() }).ToArray(),
            Tables = Tables.Select(table => table with { Columns = table.Columns.Select(column => column with { Type = column.Type with { Type = Bind(column.Type.Type, 0) } }).ToArray() }).ToArray()
        };
    }

    internal static ValueTask<Catalog> ReadAsync(StoragePager pager, StorageMeta meta, CancellationToken cancellationToken = default) => ReadAsync(pager, meta, default, cancellationToken);
    internal static ValueTask<Catalog> ReadAsync(StoragePager pager, StorageEncryptedMeta meta, CancellationToken cancellationToken = default) => ReadAsync(pager, meta.Header, meta.RootTag, cancellationToken);
    private static async ValueTask<Catalog> ReadAsync(StoragePager pager, StorageMeta meta, ReadOnlyMemory<byte> rootTag, CancellationToken cancellationToken)
    {
        var (shape, entries) = await CatalogTree.ReadAsync(pager, meta, rootTag, cancellationToken).ConfigureAwait(false);
        var builder = CatalogTree.Parse(entries, meta, pager.Encrypted);
        var catalog = new Catalog(builder.Tables.ToArray(), builder.Types.ToArray(),
            builder.Sequences.ToArray(), builder.Collations.ToArray(), builder.Statistics.ToArray(), builder.Views.ToArray())
        { TreeShape = shape, TreeEntries = entries, Enums = builder.Enums.ToArray() };
        catalog.Validate();
        try { return catalog.BindTypes(); }
        catch (SqlException error) when (error.SqlState == SqlStates.ProgramLimitExceeded) { throw StorageFormat.Corrupt("composite nesting exceeds format limit"); }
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
