// Generated data from f923bb69e57540f50d301033f521203c963cc263.
// Regenerate only with mise run csharp-native:codegen.
namespace Jed;

internal static class CodecCatalog
{
    internal static readonly EngineCodec[] Host =
    [
        new("int16_io", SqlType.I16, HostClass.Int16, "none", false),
        new("int32_io", SqlType.I32, HostClass.Int32, "none", false),
        new("int64_io", SqlType.I64, HostClass.Int64, "none", false),
        new("bool_io", SqlType.Boolean, HostClass.Bool, "none", false),
        new("decimal_io", SqlType.Decimal, HostClass.Decimal, "decimal", false),
        new("bytea_io", SqlType.Bytea, HostClass.Varbytes, "none", false),
        new("uuid_io", SqlType.Uuid, HostClass.Bytes(16), "none", false),
        new("timestamp_io", SqlType.Timestamp, HostClass.Int64, "precision", false),
        new("timestamptz_io", SqlType.Timestamptz, HostClass.Int64, "precision", true),
        new("interval_io", SqlType.Interval, HostClass.Interval, "interval", false),
        new("float32_io", SqlType.F32, HostClass.Float32, "none", false),
        new("float64_io", SqlType.F64, HostClass.Float64, "none", false),
        new("date_io", SqlType.Date, HostClass.Int32, "none", false),
        new("time_io", SqlType.Time, HostClass.Int64, "precision", false),
        new("jsonb_io", SqlType.Jsonb, HostClass.Jsonb, "none", false),
    ];
}
