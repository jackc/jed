namespace Jed;

public enum HostGinMode { Any, All, Everything }
public sealed record HostGinQuery(IReadOnlyList<byte[]> Terms, HostGinMode Mode);

/// <summary>Host GIN terms are raw bytes. The engine frames and deduplicates them,
/// gathers candidate keys, then rechecks the original operator (host-types.md §7.4).</summary>
public sealed class HostGinOpclass
{
    public required string Name { get; init; }
    public string? ComponentId { get; init; }
    public uint? Version { get; init; }
    public required IReadOnlyList<(string Symbol, SqlType Right)> Operators { get; init; }
    public required Func<byte[], IReadOnlyList<byte[]>> ExtractValue { get; init; }
    public required Func<string, SqlValue, HostGinQuery> ExtractQuery { get; init; }
}

public sealed partial class DatabaseEnvironmentBuilder
{
    public DatabaseEnvironmentBuilder RegisterGinOpclass(string typeName, HostGinOpclass opclass)
    {
        ArgumentNullException.ThrowIfNull(opclass);
        var type = types.FirstOrDefault(t => t.Name == TextEncoding.FoldName(typeName))
            ?? throw new SqlException(SqlStates.UndefinedObject, $"type {typeName} does not exist");
        if (!components.Owns(component, type))
            throw new SqlException(SqlStates.InsufficientPrivilege, "a GIN operator class must own its indexed type");
        if (type.GinOpclass is not null)
            throw new SqlException(SqlStates.DuplicateObject, $"type {type.Name} already has a GIN operator class");
        if (string.IsNullOrEmpty(opclass.Name)) throw new SqlException(SqlStates.InvalidName, "a GIN operator class needs a name");
        if (opclass.ExtractValue is null || opclass.ExtractQuery is null || type.ClassRule is not null)
            throw new SqlException(SqlStates.InvalidParameterValue, "invalid GIN operator class");
        if (!type.Class.IsBytes && !type.Class.IsInteger && type.Class.Kind != HostClassKind.Bool)
            throw Errors.Unsupported($"a GIN operator class on host type {type.Name} of class {type.Class}");
        foreach (var (symbol, right) in opclass.Operators)
            if (!operators.Any(op => op.Symbol == symbol && op.Left == type.Type && op.Right == right))
                throw new SqlException(SqlStates.UndefinedFunction, $"operator {symbol}({type.Name}, {right.Name()}) is not a registered host operator");
        type.GinOpclass = opclass;
        components.Place(component, opclass);
        return this;
    }
}
