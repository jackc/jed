namespace Jed;

// Catalog groups 11–14 use type spellings. They never consume a type-directory
// entry. The key repeats the signature, including the empty left prefix slot.
internal abstract record CatalogDefinition(byte Group, string Key)
{
    internal abstract void Write(WireWriter writer);
    internal CatalogEntry Entry()
    {
        var writer = new WireWriter();
        Write(writer);
        return new(CatalogTree.Key(Group, Key), writer.ToArray());
    }
    internal static CatalogDefinition Read(byte group, string key, ref WireReader reader)
    {
        var name = CatalogTableCodec.Name(ref reader);
        CatalogDefinition definition = group switch
        {
            11 => CatalogFunction.Read(name, ref reader),
            12 => new CatalogOperator(name, reader.String(), CatalogTableCodec.Name(ref reader),
                CatalogTableCodec.Name(ref reader), reader.String(), reader.String(), reader.Byte()),
            13 => CatalogAggregate.Read(name, ref reader),
            14 => new CatalogCast(name, CatalogTableCodec.Name(ref reader), CatalogTableCodec.Name(ref reader), reader.Byte()),
            _ => throw StorageFormat.Corrupt("invalid definition group")
        };
        reader.Finish();
        if (definition.Key != key || definition is CatalogOperator { Restrict: > 2 } or CatalogCast { Context: > 2 })
            throw StorageFormat.Corrupt("invalid catalog definition");
        return definition;
    }
}

internal sealed record CatalogParameter(string Type, string? Name, string? Default, bool Variadic);
internal sealed record CatalogFunction(string Name, CatalogParameter[] Parameters, string Result, byte Returns,
    (string Name, string Type)[] Columns, string Kernel, uint Version)
    : CatalogDefinition(11, Name + "(" + string.Join(',', Parameters.Select(p => p.Type)) + ")")
{
    internal static CatalogFunction Read(string name, ref WireReader reader)
    {
        var args = new CatalogParameter[reader.U16()];
        for (var i = 0; i < args.Length; i++)
        {
            var flags = reader.Byte();
            if (flags > 7) throw StorageFormat.Corrupt("invalid function parameter flags");
            var parameter = (flags & 2) != 0 ? CatalogTableCodec.Name(ref reader) : null;
            var type = CatalogTableCodec.Name(ref reader);
            args[i] = new(type, parameter, (flags & 4) != 0 ? reader.String() : null, (flags & 1) != 0);
        }
        var result = reader.String(); var returns = reader.Byte();
        if (returns > 3 || (returns == 2) != (result.Length == 0))
            throw StorageFormat.Corrupt("invalid function result");
        var columns = new (string Name, string Type)[returns == 2 ? reader.U16() : 0];
        if (returns == 2 && columns.Length == 0) throw StorageFormat.Corrupt("empty function table");
        for (var i = 0; i < columns.Length; i++)
            columns[i] = (CatalogTableCodec.Name(ref reader), CatalogTableCodec.Name(ref reader));
        return new(name, args, result, returns, columns, CatalogTableCodec.Name(ref reader), reader.U32());
    }
    internal override void Write(WireWriter writer)
    {
        writer.String(Name); CatalogTableCodec.Count(writer, Parameters.Length);
        foreach (var p in Parameters)
        {
            writer.Byte((byte)((p.Variadic ? 1 : 0) | (p.Name is null ? 0 : 2) | (p.Default is null ? 0 : 4)));
            if (p.Name is not null) writer.String(p.Name);
            writer.String(p.Type);
            if (p.Default is not null) writer.String(p.Default);
        }
        writer.String(Result); writer.Byte(Returns);
        if (Returns == 2)
        {
            CatalogTableCodec.Count(writer, Columns.Length);
            foreach (var column in Columns) { writer.String(column.Name); writer.String(column.Type); }
        }
        writer.String(Kernel); writer.U32(Version);
    }
}

internal sealed record CatalogOperator(string Symbol, string Left, string Right, string Function,
    string Commutator, string Negator, byte Restrict) : CatalogDefinition(12, $"{Symbol}({Left},{Right})")
{
    internal override void Write(WireWriter writer)
    {
        writer.String(Symbol); writer.String(Left); writer.String(Right); writer.String(Function);
        writer.String(Commutator); writer.String(Negator); writer.Byte(Restrict);
    }
}
internal sealed record CatalogCast(string Source, string Target, string Function, byte Context)
    : CatalogDefinition(14, $"{Source},{Target}")
{
    internal override void Write(WireWriter writer)
    {
        writer.String(Source); writer.String(Target); writer.String(Function); writer.Byte(Context);
    }
}

internal sealed record CatalogAggregate(string Name, string[] Arguments, string Transition, string State, string Final,
    byte Flags, string? Kernel, string? Initial, string[]? Moving, string? MovingInitial, string? Combine, ushort? Direct)
    : CatalogDefinition(13, Name + "(" + string.Join(',', Arguments) + ")")
{
    internal static CatalogAggregate Read(string name, ref WireReader reader)
    {
        var args = new string[reader.U16()];
        for (var i = 0; i < args.Length; i++) args[i] = CatalogTableCodec.Name(ref reader);
        var transition = reader.String(); var state = reader.String(); var final = reader.String(); var flags = reader.Byte();
        if ((flags & 128) != 0 ? flags != 128 || transition != "" || state != "" || final != "" :
            transition == "" || state == "" || (flags & 6) == 4 || (flags & 48) == 32 || (flags & 18) == 18)
            throw StorageFormat.Corrupt("invalid aggregate flags");
        var kernel = flags == 128 ? CatalogTableCodec.Name(ref reader) : null;
        var initial = (flags & 1) != 0 ? CatalogObjectCodec.LongString(ref reader) : null;
        string[]? moving = (flags & 2) != 0 ? [CatalogTableCodec.Name(ref reader), CatalogTableCodec.Name(ref reader),
            CatalogTableCodec.Name(ref reader), reader.String()] : null;
        var movingInitial = (flags & 4) != 0 ? CatalogObjectCodec.LongString(ref reader) : null;
        var combine = (flags & 8) != 0 ? CatalogTableCodec.Name(ref reader) : null;
        ushort? direct = (flags & 16) != 0 ? reader.U16() : null;
        if (direct is { } n && (n >= args.Length || (flags & 32) != 0 &&
            (n < args.Length - n || !args.AsSpan(n).SequenceEqual(args.AsSpan(2 * n - args.Length, args.Length - n)))))
            throw StorageFormat.Corrupt("invalid aggregate direct arguments");
        return new(name, args, transition, state, final, flags, kernel, initial, moving, movingInitial, combine, direct);
    }

    internal override void Write(WireWriter writer)
    {
        writer.String(Name); CatalogTableCodec.Count(writer, Arguments.Length);
        foreach (var arg in Arguments) writer.String(arg);
        writer.String(Transition); writer.String(State); writer.String(Final); writer.Byte(Flags);
        if (Kernel is not null) writer.String(Kernel);
        if (Initial is not null) CatalogObjectCodec.LongString(writer, Initial);
        if (Moving is not null) foreach (var part in Moving) writer.String(part);
        if (MovingInitial is not null) CatalogObjectCodec.LongString(writer, MovingInitial);
        if (Combine is not null) writer.String(Combine);
        if (Direct is { } n) writer.U16(n);
    }
}
