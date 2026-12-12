namespace Jed;

internal sealed record CatalogField(string Name, TypeSpec Type, bool NotNull = false, byte IntervalFields = 0);
internal sealed record CatalogComposite(string Name, CatalogField[] Fields);
// domain.md §7: a domain entry (catalog group 9). Base is the erased base spec with
// its own domain use (Direct for a domain over a domain, Element for one over d[]).
internal sealed record CatalogDomain(string Name, TypeSpec Base, string? NotNullName, string? Default, string? Collation, CatalogDomainCheck[] Checks);
internal sealed record CatalogDomainCheck(string Name, string Expression, bool NotValid, CatalogHostDependency[]? HostDependencies = null);
internal sealed record CatalogSequence(string Name, long Increment, long Minimum, long Maximum, long Start, long Cache,
    long LastValue, bool Cycle = false, bool IsCalled = false, string? OwnerTable = null, int OwnerColumn = 0);
internal sealed record CatalogCollation(string Name, string UnicodeVersion, string CldrVersion, string Description, bool IsDefault = false);
internal sealed record CatalogViewColumn(string Name, string? DefaultExpression = null);
internal sealed record CatalogViewDependency(byte Kind, string Name, string[] Columns);
internal sealed record CatalogView(string Name, CatalogViewColumn[] Columns, string Definition, CatalogViewDependency[] Dependencies,
    byte CheckOption = 0, bool SecurityBarrier = false, bool SecurityInvoker = false)
{
    // materialized-views.md §5: the view half of a materialized view; its rows are the same-named table.
    internal bool Materialized { get; init; }
    internal bool Populated { get; init; }
}
internal sealed record CatalogStatistic(byte Kind, string Table, int Column, byte Flags = 0, long AnalyzedRows = 0,
    long NullCount = 0, long WidthSum = 0, long DistinctCount = 0, uint SampleRows = 0, uint SampleNonnullRows = 0,
    int McvCount = 0, int HistogramCount = 0, long TermOccurrences = 0, long UntrackedTermRows = 0, int TermCount = 0,
    int ItemOrdinal = 0, uint SampleFrequency = 0, long RowCount = 0, byte[]? Value = null);

internal sealed class CatalogBuilder
{
    internal readonly List<CatalogTable> Tables = [];
    internal readonly List<CatalogComposite> Types = [];
    internal readonly List<CatalogSequence> Sequences = [];
    internal readonly List<CatalogCollation> Collations = [];
    internal readonly List<CatalogStatistic> Statistics = [];
    internal readonly List<CatalogView> Views = [];
    internal readonly List<EnumDefinition> Enums = [];
    internal readonly List<CatalogDomain> Domains = [];
    internal readonly List<CatalogDefinition> Definitions = [];
}

// v56 catalog entries are (key, body) records of the catalog tree. A body is
// the v55 entry without its kind and name (and a statistic's key fields);
// the loader receives those from the decoded key (format.md *Catalog*).
internal static class CatalogObjectCodec
{
    internal static void Read(byte group, string name, ref WireReader reader, CatalogBuilder builder, TypeDirectory directory)
    {
        switch (group)
        {
            case 1:
            {
                var fields = new CatalogField[reader.U16()];
                if (fields.Length == 0) throw StorageFormat.Corrupt("empty composite type");
                var names = new HashSet<string>(StringComparer.Ordinal);
                for (var i = 0; i < fields.Length; i++)
                {
                    var field = CatalogTableCodec.Name(ref reader); if (!names.Add(field)) throw StorageFormat.Corrupt("duplicate composite field");
                    // v74: the field's whole type reference, then its flags byte.
                    var type = directory.ReadRest(ref reader, reader.Byte(), out var interval);
                    var flags = reader.Byte(); if ((flags & ~1) != 0) throw StorageFormat.Corrupt("invalid composite field flags");
                    fields[i] = new(field, type, (flags & 1) != 0, interval);
                }
                builder.Types.Add(new(name, fields)); break;
            }
            case 2:
            {
                var increment = Signed(ref reader); var minimum = Signed(ref reader); var maximum = Signed(ref reader);
                var start = Signed(ref reader); var cache = Signed(ref reader); var last = Signed(ref reader); var flags = reader.Byte();
                if ((flags & ~7) != 0 || increment == 0 || minimum > maximum || start < minimum || start > maximum ||
                    last < minimum || last > maximum || cache < 1) throw StorageFormat.Corrupt("invalid sequence parameters");
                var owner = (flags & 4) != 0 ? CatalogTableCodec.Name(ref reader) : null;
                var column = owner is not null ? reader.U16() : 0;
                builder.Sequences.Add(new(name, increment, minimum, maximum, start, cache, last, (flags & 1) != 0, (flags & 2) != 0, owner, column));
                break;
            }
            case 3:
            {
                var flags = reader.Byte(); if ((flags & ~1) != 0) throw StorageFormat.Corrupt("invalid collation flags");
                builder.Collations.Add(new(name, reader.String(), reader.String(), reader.String(), (flags & 1) != 0)); break;
            }
            case 7:
            {
                var columns = new CatalogViewColumn[reader.U16()];
                if (columns.Length == 0) throw StorageFormat.Corrupt("view has no columns");
                var names = new HashSet<string>(StringComparer.Ordinal);
                for (var i = 0; i < columns.Length; i++)
                {
                    var columnName = CatalogTableCodec.Name(ref reader); if (!names.Add(columnName)) throw StorageFormat.Corrupt("duplicate view column");
                    var flags = reader.Byte(); if ((flags & ~1) != 0) throw StorageFormat.Corrupt("invalid view column flags");
                    columns[i] = new(columnName, (flags & 1) != 0 ? LongString(ref reader) : null);
                }
                var definition = LongString(ref reader); var dependencies = new CatalogViewDependency[reader.U16()];
                var seen = new HashSet<(byte, string)>();
                for (var i = 0; i < dependencies.Length; i++)
                {
                    var dependencyKind = reader.Byte(); var dependencyName = CatalogTableCodec.Name(ref reader);
                    var referenced = new string[reader.U16()];
                    if (dependencyKind > 3 || dependencyKind != 0 && referenced.Length != 0 || !seen.Add((dependencyKind, dependencyName)))
                        throw StorageFormat.Corrupt("invalid view dependency");
                    names.Clear();
                    for (var c = 0; c < referenced.Length; c++)
                    { referenced[c] = CatalogTableCodec.Name(ref reader); if (!names.Add(referenced[c])) throw StorageFormat.Corrupt("duplicate view dependency column"); }
                    dependencies[i] = new(dependencyKind, dependencyName, referenced);
                }
                var check = reader.Byte(); var viewFlags = reader.Byte();
                if (check > 2 || (viewFlags & ~15) != 0) throw StorageFormat.Corrupt("invalid view options");
                var materialized = (viewFlags & 4) != 0;
                if ((viewFlags & 8) != 0 && !materialized) throw StorageFormat.Corrupt("a populated view that is not materialized");
                if (materialized && ((viewFlags & 3) != 0 || check != 0 || columns.Any(column => column.DefaultExpression is not null)))
                    throw StorageFormat.Corrupt("a materialized view with a view option or default");
                builder.Views.Add(new(name, columns, definition, dependencies, check, (viewFlags & 1) != 0, (viewFlags & 2) != 0) { Materialized = materialized, Populated = (viewFlags & 8) != 0 }); break;
            }
            case 8:
            {
                var count = reader.U32(); if (count > 1_000_000) throw StorageFormat.Corrupt("enum label count");
                var labels = new EnumLabel[count]; var seen = new HashSet<string>(StringComparer.Ordinal);
                for (var i = 0; i < labels.Length; i++)
                {
                    var length = reader.Byte(); if (length > EnumDefinition.MaxLabelBytes) throw StorageFormat.Corrupt("enum label too long");
                    var label = WireReader.Utf8(reader.Bytes(length)); if (!seen.Add(label)) throw StorageFormat.Corrupt("duplicate enum label");
                    var key = reader.Bytes(reader.Byte()).ToArray();
                    if (!EnumDefinition.ValidKey(key) || i > 0 && labels[i - 1].Key.AsSpan().SequenceCompareTo(key) >= 0) throw StorageFormat.Corrupt("invalid enum sort key");
                    labels[i] = new(label, key);
                }
                builder.Enums.Add(new(name, labels)); break;
            }
            case 9:
            {
                var baseSpec = directory.ReadRest(ref reader, reader.Byte(), out var interval);
                if (interval != 0) baseSpec = baseSpec with { IntervalFields = interval };
                var flags = reader.Byte(); if ((flags & ~7) != 0) throw StorageFormat.Corrupt("invalid domain flags");
                var notNull = (flags & 1) != 0 ? reader.String() : null;
                var defaultText = (flags & 2) != 0 ? reader.String() : null;
                var collation = (flags & 4) != 0 ? reader.String() : null;
                var checks = new CatalogDomainCheck[reader.U16()];
                for (var i = 0; i < checks.Length; i++)
                {
                    var checkName = reader.String(); var checkFlags = reader.Byte(); if ((checkFlags & ~3) != 0) throw StorageFormat.Corrupt("invalid domain check flags");
                    checks[i] = new(checkName, reader.String(), (checkFlags & 1) != 0,
                        (checkFlags & 2) == 0 ? null : CatalogTableCodec.HostDependencies(ref reader, directory));
                    if (i > 0 && Utf8NameComparer.Instance.Compare(checks[i - 1].Name, checkName) >= 0) throw StorageFormat.Corrupt("domain checks out of order");
                    if (checkName == notNull) throw StorageFormat.Corrupt("domain constraint name collision");
                }
                builder.Domains.Add(new(name, baseSpec, notNull, defaultText, collation, checks)); break;
            }
            default: throw StorageFormat.Corrupt("unknown catalog entry group");
        }
        reader.Finish();
    }

    internal static List<CatalogEntry> Entries(Catalog catalog, bool encrypted = false)
    {
        var entries = new List<CatalogEntry> { new(CatalogTree.DatabaseKey, []) };
        var directory = TypeDirectory.Build(catalog);
        foreach (var definition in catalog.Definitions) entries.Add(definition.Entry());
        foreach (var entry in directory.Entries) entries.Add(new(CatalogTree.Key(10, entry.Name), TypeDirectory.Body(entry)));
        foreach (var composite in catalog.Types ?? [])
        {
            var writer = new WireWriter(); CatalogTableCodec.Count(writer, composite.Fields.Length);
            foreach (var field in composite.Fields)
            {
                writer.String(field.Name); directory.Write(writer, field.Type, field.IntervalFields);
                writer.Byte(field.NotNull ? (byte)1 : (byte)0);
            }
            entries.Add(new(CatalogTree.Key(1, composite.Name), writer.ToArray()));
        }
        foreach (var sequence in catalog.Sequences ?? [])
        {
            var writer = new WireWriter();
            foreach (var value in new[] { sequence.Increment, sequence.Minimum, sequence.Maximum, sequence.Start, sequence.Cache, sequence.LastValue })
                writer.U64(unchecked((ulong)value));
            writer.Byte((byte)((sequence.Cycle ? 1 : 0) | (sequence.IsCalled ? 2 : 0) | (sequence.OwnerTable is not null ? 4 : 0)));
            if (sequence.OwnerTable is not null) { writer.String(sequence.OwnerTable); CatalogTableCodec.Count(writer, sequence.OwnerColumn); }
            entries.Add(new(CatalogTree.Key(2, sequence.Name), writer.ToArray()));
        }
        foreach (var collation in catalog.Collations ?? [])
        {
            var writer = new WireWriter(); writer.Byte(collation.IsDefault ? (byte)1 : (byte)0);
            writer.String(collation.UnicodeVersion); writer.String(collation.CldrVersion); writer.String(collation.Description);
            entries.Add(new(CatalogTree.Key(3, collation.Name), writer.ToArray()));
        }
        foreach (var table in catalog.Tables)
        {
            entries.Add(new(CatalogTree.Key(4, table.Name), CatalogTableCodec.Write(table, directory)));
            entries.Add(new(CatalogTree.Key(5, table.Name), CatalogTableCodec.WriteState(table, encrypted)));
        }
        foreach (var statistic in catalog.Statistics ?? [])
            entries.Add(new(CatalogTree.Key(6, statistic.Table, statistic.Column, statistic.Kind, statistic.ItemOrdinal), WriteStatistic(statistic)));
        foreach (var view in catalog.Views ?? [])
        {
            var writer = new WireWriter(); CatalogTableCodec.Count(writer, view.Columns.Length);
            foreach (var column in view.Columns)
            {
                writer.String(column.Name); writer.Byte(column.DefaultExpression is null ? (byte)0 : (byte)1);
                if (column.DefaultExpression is { } expression) LongString(writer, expression);
            }
            LongString(writer, view.Definition); CatalogTableCodec.Count(writer, view.Dependencies.Length);
            foreach (var dependency in view.Dependencies.OrderBy(dep => dep.Name, Utf8NameComparer.Instance).ThenBy(dep => dep.Kind))
            {
                writer.Byte(dependency.Kind); writer.String(dependency.Name); CatalogTableCodec.Count(writer, dependency.Columns.Length);
                foreach (var column in dependency.Columns.Order(Utf8NameComparer.Instance)) writer.String(column);
            }
            writer.Byte(view.CheckOption); writer.Byte((byte)((view.SecurityBarrier ? 1 : 0) | (view.SecurityInvoker ? 2 : 0) | (view.Materialized ? 4 : 0) | (view.Populated ? 8 : 0)));
            entries.Add(new(CatalogTree.Key(7, view.Name), writer.ToArray()));
        }
        foreach (var definition in catalog.Enums ?? [])
        {
            var writer = new WireWriter(); writer.U32((uint)definition.Labels.Length);
            foreach (var label in definition.Labels)
            {
                var bytes = TextEncoding.Utf8.GetBytes(label.Label);
                writer.Byte((byte)bytes.Length); writer.Bytes(bytes); writer.Byte((byte)label.Key.Length); writer.Bytes(label.Key);
            }
            entries.Add(new(CatalogTree.Key(8, definition.Name), writer.ToArray()));
        }
        foreach (var domain in catalog.Domains ?? [])
        {
            var writer = new WireWriter(); directory.Write(writer, domain.Base, domain.Base.IntervalFields);
            writer.Byte((byte)((domain.NotNullName is not null ? 1 : 0) | (domain.Default is not null ? 2 : 0) | (domain.Collation is not null ? 4 : 0)));
            if (domain.NotNullName is { } notNull) writer.String(notNull);
            if (domain.Default is { } defaultText) writer.String(defaultText);
            if (domain.Collation is { } collation) writer.String(collation);
            CatalogTableCodec.Count(writer, domain.Checks.Length);
            foreach (var check in domain.Checks.OrderBy(check => check.Name, Utf8NameComparer.Instance))
            {
                writer.String(check.Name);
                writer.Byte((byte)((check.NotValid ? 1 : 0) | (check.HostDependencies is null ? 0 : 2)));
                writer.String(check.Expression);
                if (check.HostDependencies is { } hosts) CatalogTableCodec.HostDependencies(writer, hosts, directory);
            }
            entries.Add(new(CatalogTree.Key(9, domain.Name), writer.ToArray()));
        }
        // Keys are unique per group (names are unique), so key order is total.
        entries.Sort(static (left, right) => left.Key.AsSpan().SequenceCompareTo(right.Key));
        for (var i = 1; i < entries.Count; i++)
            if (entries[i - 1].Key.AsSpan().SequenceEqual(entries[i].Key)) throw StorageFormat.Corrupt("duplicate catalog entry key");
        return entries;
    }

    internal static CatalogStatistic ReadStatistic(string table, int column, byte kind, int item, ref WireReader reader)
    {
        if (kind > 3) throw StorageFormat.Corrupt("unknown statistic kind");
        CatalogStatistic result;
        if (kind == 0)
        {
            if (item != 0) throw StorageFormat.Corrupt("statistic summary has an item ordinal");
            var flags = reader.Byte(); var analyzed = Nonnegative(ref reader); var nulls = Nonnegative(ref reader);
            var width = Nonnegative(ref reader); var distinct = Nonnegative(ref reader); var sample = reader.U32(); var nonnull = reader.U32();
            var mcv = reader.U16(); var histogram = reader.U16();
            long occurrences = 0, untracked = 0; var terms = 0;
            if ((flags & 4) != 0) { occurrences = Nonnegative(ref reader); untracked = Nonnegative(ref reader); terms = reader.U16(); }
            if ((flags & ~7) != 0 || nulls > analyzed || distinct > analyzed - nulls || (flags & 2) == 0 && (distinct != 0 || mcv != 0 || histogram != 0) ||
                sample > Math.Min(analyzed, 30000) || nonnull > sample || mcv > 100 || histogram is 1 or > 101 || terms > 100 || untracked > analyzed - nulls)
                throw StorageFormat.Corrupt("invalid statistic summary");
            result = new(kind, table, column, flags, analyzed, nulls, width, distinct, sample, nonnull, mcv, histogram, occurrences, untracked, terms);
        }
        else
        {
            var frequency = kind == 1 ? reader.U32() : 0;
            var rows = kind == 3 ? Nonnegative(ref reader) : 0;
            var length = reader.U16(); if (length is < 1 or > 128) throw StorageFormat.Corrupt("invalid statistic value length");
            var value = reader.Bytes(length).ToArray();
            if (kind != 3 && value[0] != 0) throw StorageFormat.Corrupt("statistic value is not nonnull inline");
            result = new(kind, table, column, ItemOrdinal: item, SampleFrequency: frequency, RowCount: rows, Value: value);
        }
        reader.Finish();
        return result;
    }

    private static byte[] WriteStatistic(CatalogStatistic item)
    {
        var writer = new WireWriter();
        if (item.Kind == 0)
        {
            writer.Byte(item.Flags);
            foreach (var value in new[] { item.AnalyzedRows, item.NullCount, item.WidthSum, item.DistinctCount }) writer.U64(checked((ulong)value));
            writer.U32(item.SampleRows); writer.U32(item.SampleNonnullRows); CatalogTableCodec.Count(writer, item.McvCount); CatalogTableCodec.Count(writer, item.HistogramCount);
            if ((item.Flags & 4) != 0) { writer.U64((ulong)item.TermOccurrences); writer.U64((ulong)item.UntrackedTermRows); CatalogTableCodec.Count(writer, item.TermCount); }
        }
        else
        {
            if (item.Kind == 1) writer.U32(item.SampleFrequency);
            if (item.Kind == 3) writer.U64((ulong)item.RowCount);
            CatalogTableCodec.Count(writer, item.Value!.Length); writer.Bytes(item.Value);
        }
        return writer.ToArray();
    }

    private static long Signed(ref WireReader reader) => unchecked((long)reader.U64());
    private static long Nonnegative(ref WireReader reader)
    {
        var value = reader.U64(); if (value > long.MaxValue) throw StorageFormat.Corrupt("negative statistic count"); return (long)value;
    }
    internal static string LongString(ref WireReader reader)
    {
        var length = reader.U32(); if (length > int.MaxValue) throw StorageFormat.Corrupt("catalog string too large"); return WireReader.Utf8(reader.Bytes((int)length));
    }
    internal static void LongString(WireWriter writer, string value)
    {
        var bytes = TextEncoding.Utf8.GetBytes(value); writer.U32((uint)bytes.Length); writer.Bytes(bytes);
    }
}
