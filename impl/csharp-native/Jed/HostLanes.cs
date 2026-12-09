using System.Text;

namespace Jed;

/// <summary>The lane forms of extensibility.md §4.2.1 *Lane kernels*.</summary>
public enum HostLaneForm { Bool, Int16, Int32, Int64, Float32, Float64, Fixed, Var }

/// <summary>A run of values of one layout class, in a typed column with no per-value boxing.</summary>
public sealed class HostLane
{
    public HostLaneForm Form { get; }
    public int Count { get; }
    public bool[] Bool { get; init; } = [];
    public short[] Int16 { get; init; } = [];
    public int[] Int32 { get; init; } = [];
    public long[] Int64 { get; init; } = [];
    public float[] Float32 { get; init; } = [];
    public double[] Float64 { get; init; } = [];
    /// <summary>The bytes of a fixed lane (Count × Stride) or the blob of a var lane.</summary>
    public byte[] Bytes { get; init; } = [];
    public int Stride { get; init; }
    /// <summary>The end offsets of a var lane's rows in <see cref="Bytes"/>.</summary>
    public uint[] Ends { get; init; } = [];
    internal HostLane(HostLaneForm form, int count) { Form = form; Count = count; }
    /// <summary>Row <paramref name="row"/> of a fixed or var lane.</summary>
    public ReadOnlySpan<byte> Row(int row) => Form == HostLaneForm.Fixed
        ? Bytes.AsSpan(row * Stride, Stride)
        : Bytes.AsSpan(row == 0 ? 0 : (int)Ends[row - 1], (int)(Ends[row] - (row == 0 ? 0 : Ends[row - 1])));
}

/// <summary>The output lane a lane kernel fills, with room for Count rows.</summary>
public sealed class HostLaneOutput
{
    public HostLaneForm Form { get; }
    public int Count { get; }
    public bool[] Bool { get; } = [];
    public short[] Int16 { get; } = [];
    public int[] Int32 { get; } = [];
    public long[] Int64 { get; } = [];
    public float[] Float32 { get; } = [];
    public double[] Float64 { get; } = [];
    public byte[] Bytes { get; } = [];
    public int Stride { get; }
    /// <summary>A var lane's rows, one byte string each.</summary>
    public byte[][] Var { get; } = [];
    internal HostLaneOutput(HostLaneForm form, int count, int stride)
    {
        Form = form; Count = count; Stride = stride;
        switch (form)
        {
            case HostLaneForm.Bool: Bool = new bool[count]; break;
            case HostLaneForm.Int16: Int16 = new short[count]; break;
            case HostLaneForm.Int32: Int32 = new int[count]; break;
            case HostLaneForm.Int64: Int64 = new long[count]; break;
            case HostLaneForm.Float32: Float32 = new float[count]; break;
            case HostLaneForm.Float64: Float64 = new double[count]; break;
            case HostLaneForm.Fixed: Bytes = new byte[count * stride]; break;
            default: Var = new byte[count][]; for (var i = 0; i < count; i++) Var[i] = []; break;
        }
    }
}

/// <summary>A lane kernel failing at a row (rows before it stand).</summary>
public sealed class HostLaneException(int row, Exception error) : Exception(error.Message, error)
{
    public int Row { get; } = row;
    public Exception Error { get; } = error;
}

public delegate void HostLaneKernel(IReadOnlyList<HostLane> arguments, HostLaneOutput output);

internal static class HostLanes
{
    internal static HostLaneForm? FormOf(SqlType type)
    {
        if (type.Host is { } host) return host.Class.Kind switch
        {
            HostClassKind.Bool => HostLaneForm.Bool,
            HostClassKind.Int16 => HostLaneForm.Int16,
            HostClassKind.Int32 => HostLaneForm.Int32,
            HostClassKind.Int64 => HostLaneForm.Int64,
            HostClassKind.Bytes => HostLaneForm.Fixed,
            _ => HostLaneForm.Var
        };
        return type.Kind switch
        {
            SqlKind.Boolean => HostLaneForm.Bool,
            SqlKind.I16 => HostLaneForm.Int16,
            SqlKind.I32 or SqlKind.Date => HostLaneForm.Int32,
            SqlKind.I64 or SqlKind.Time or SqlKind.Timestamp or SqlKind.Timestamptz => HostLaneForm.Int64,
            SqlKind.F32 => HostLaneForm.Float32,
            SqlKind.F64 => HostLaneForm.Float64,
            SqlKind.Uuid => HostLaneForm.Fixed,
            SqlKind.Text or SqlKind.Bpchar or SqlKind.Bytea or SqlKind.Json or SqlKind.Jsonpath => HostLaneForm.Var,
            _ => null
        };
    }
    internal static bool HasLane(SqlType type) => FormOf(type) is not null;
    private static int StrideOf(SqlType type) => type.Host is { } host ? host.Class.Width : type.Kind == SqlKind.Uuid ? 16 : 0;

    internal static HostLane Build(SqlType type, IReadOnlyList<SqlValue> values)
    {
        var form = FormOf(type)!.Value; var n = values.Count;
        switch (form)
        {
            case HostLaneForm.Bool: return new(form, n) { Bool = values.Select(v => v.RawInteger != 0).ToArray() };
            case HostLaneForm.Int16: return new(form, n) { Int16 = values.Select(v => (short)Integer(v)).ToArray() };
            case HostLaneForm.Int32: return new(form, n) { Int32 = values.Select(v => (int)Integer(v)).ToArray() };
            case HostLaneForm.Int64: return new(form, n) { Int64 = values.Select(Integer).ToArray() };
            case HostLaneForm.Float32: return new(form, n) { Float32 = values.Select(v => (float)v.AsFloat()).ToArray() };
            case HostLaneForm.Float64: return new(form, n) { Float64 = values.Select(v => v.AsFloat()).ToArray() };
            case HostLaneForm.Fixed:
            {
                var stride = StrideOf(type); var bytes = new byte[n * stride];
                for (var i = 0; i < n; i++) values[i].ByteSpan.CopyTo(bytes.AsSpan(i * stride, stride));
                return new(form, n) { Bytes = bytes, Stride = stride };
            }
            default:
            {
                var blob = new List<byte>(); var ends = new uint[n];
                for (var i = 0; i < n; i++) { blob.AddRange(VarBytes(values[i])); ends[i] = (uint)blob.Count; }
                return new(form, n) { Bytes = blob.ToArray(), Ends = ends };
            }
        }
    }
    private static long Integer(SqlValue value) => value.Type.Kind switch
    {
        SqlKind.Date => value.AsDate(),
        SqlKind.Time => value.AsTime(),
        SqlKind.Timestamp or SqlKind.Timestamptz => value.AsTimestamp(),
        _ => value.RawInteger
    };
    private static byte[] VarBytes(SqlValue value) => value.Type.Kind switch
    {
        SqlKind.Text or SqlKind.Bpchar => Encoding.UTF8.GetBytes(value.AsText()),
        SqlKind.Json => Encoding.UTF8.GetBytes(value.AsJsonText()),
        SqlKind.Jsonpath => Encoding.UTF8.GetBytes(value.AsJsonpath().Text),
        _ => value.ByteSpan.ToArray()
    };

    internal static HostLaneOutput Output(SqlType type, int count) => new(FormOf(type)!.Value, count, StrideOf(type));

    /// <summary>Row i of an output lane as a value of <paramref name="type"/> (unchecked for host types).</summary>
    internal static SqlValue Read(SqlType type, HostLaneOutput output, int i)
    {
        if (type.Host is { } host) return output.Form switch
        {
            HostLaneForm.Bool => SqlValue.HostInline(type, output.Bool[i] ? 1 : 0),
            HostLaneForm.Int16 => SqlValue.HostInline(type, output.Int16[i]),
            HostLaneForm.Int32 => SqlValue.HostInline(type, output.Int32[i]),
            HostLaneForm.Int64 => SqlValue.HostInline(type, output.Int64[i]),
            HostLaneForm.Fixed => SqlValue.OwnedBytes(output.Bytes.AsSpan(i * output.Stride, output.Stride).ToArray(), type),
            _ => SqlValue.OwnedBytes(output.Var[i], type)
        };
        return type.Kind switch
        {
            SqlKind.Boolean => SqlValue.Boolean(output.Bool[i]),
            SqlKind.I16 => SqlValue.Integer(output.Int16[i], type),
            SqlKind.I32 => SqlValue.Integer(output.Int32[i], type),
            SqlKind.I64 => SqlValue.Integer(output.Int64[i], type),
            SqlKind.Date => SqlValue.Date(output.Int32[i]),
            SqlKind.Time => SqlValue.Time(output.Int64[i]),
            SqlKind.Timestamp or SqlKind.Timestamptz => SqlValue.Timestamp(output.Int64[i], type == SqlType.Timestamptz),
            SqlKind.F32 => SqlValue.Float(output.Float32[i], type),
            SqlKind.F64 => SqlValue.Float(output.Float64[i], type),
            SqlKind.Uuid => SqlValue.OwnedBytes(output.Bytes.AsSpan(i * 16, 16).ToArray(), SqlType.Uuid),
            SqlKind.Bytea => SqlValue.OwnedBytes(output.Var[i]),
            _ => Utf8Result(type, output.Var[i])
        };
    }
    private static readonly UTF8Encoding Strict = new(false, true);
    private static SqlValue Utf8Result(SqlType type, byte[] bytes)
    {
        string text;
        try
        {
            if (Array.IndexOf(bytes, (byte)0) >= 0) throw new DecoderFallbackException();
            text = Strict.GetString(bytes);
        }
        catch (DecoderFallbackException)
        {
            var bad = Array.IndexOf(bytes, (byte)0) is var nul and >= 0 ? nul : FirstInvalid(bytes);
            throw new SqlException(SqlStates.CharacterNotInRepertoire, $"invalid byte sequence for encoding \"UTF8\": 0x{bytes[bad]:x2}");
        }
        return type.Kind switch
        {
            SqlKind.Bpchar => SqlValue.Bpchar(text),
            SqlKind.Json => SqlValue.StoredJson(text),
            SqlKind.Jsonpath => SqlValue.Jsonpath(SqlJsonPath.Parse(text)),
            _ => SqlValue.Text(text)
        };
    }
    private static int FirstInvalid(byte[] bytes)
    {
        for (var i = 0; i < bytes.Length; i++)
            try { Strict.GetString(bytes, 0, i + 1); }
            catch (DecoderFallbackException) { if (i + 1 == bytes.Length || !IsPrefix(bytes, i + 1)) return LeadOf(bytes, i); }
        return 0;
    }
    private static bool IsPrefix(byte[] bytes, int length)
    {
        try { Strict.GetString(bytes, 0, length + 1); return true; } catch (DecoderFallbackException) { return false; }
    }
    private static int LeadOf(byte[] bytes, int i) { while (i > 0 && (bytes[i] & 0xC0) == 0x80) i--; return i; }

    /// <summary>Adapts a lane kernel to the batch kernel contract (the prefix rule).</summary>
    internal static HostBatchKernel Adapt(IReadOnlyList<SqlType> arguments, SqlType result, HostLaneKernel kernel) => (columns, output) =>
    {
        var count = columns.Count == 0 ? 1 : columns[0].Count;
        var lanes = new HostLane[columns.Count];
        for (var j = 0; j < columns.Count; j++) lanes[j] = Build(arguments[j], columns[j]);
        var lane = Output(result, count);
        try { kernel(lanes, lane); }
        catch (HostLaneException failure)
        {
            if (failure.Row < 0 || failure.Row >= count) throw new SqlException(SqlStates.DataException, "host lane kernel failed at a row outside its batch");
            for (var i = 0; i < failure.Row; i++) output.Add(Read(result, lane, i));
            throw failure.Error;
        }
        for (var i = 0; i < count; i++) output.Add(Read(result, lane, i));
    };
}
