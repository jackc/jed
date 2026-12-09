// Generated data from c7d5df45b37f4fb14339ef8118e4d889cc2513f1.
// Regenerate only with mise run csharp-native:codegen.
namespace Jed;

internal static class PlannerFacts
{
    internal const long VariableKeyBytes = 1;
    internal const long DistinctValues = 200;
    internal const long SrfRows = 1000;
    internal const long ArrayElements = 10;
    internal static readonly (string Name, long Numerator, long Denominator)[] Selectivities =
    [
        ("equality", 1L, 200L),
        ("inequality", 1L, 3L),
        ("paired_range", 1L, 200L),
        ("null_test", 1L, 200L),
        ("match", 1L, 200L),
        ("matching", 1L, 100L),
        ("boolean", 1L, 2L),
        ("opaque", 1L, 3L),
    ];
    internal static readonly string[] SafeFunctions = ["pi", "sign", "scale", "min_scale", "trim_scale", "uuid_extract_version", "uuid_extract_timestamp", "lower", "upper", "length", "char_length", "character_length", "octet_length", "bit_length", "left", "right", "btrim", "ltrim", "rtrim", "reverse", "strpos", "position", "starts_with", "ascii", "initcap", "to_hex", "md5", "sha224", "sha256", "sha384", "sha512"];
    internal static readonly (SqlType, SqlType)[] SafeCasts =
    [
        (SqlType.I16, SqlType.I32),
        (SqlType.I16, SqlType.I64),
        (SqlType.I32, SqlType.I64),
        (SqlType.I16, SqlType.Decimal),
        (SqlType.I32, SqlType.Decimal),
        (SqlType.I64, SqlType.Decimal),
        (SqlType.I16, SqlType.F64),
        (SqlType.I32, SqlType.F64),
        (SqlType.I64, SqlType.F64),
        (SqlType.F32, SqlType.F64),
        (SqlType.I16, SqlType.F32),
        (SqlType.I32, SqlType.F32),
        (SqlType.I64, SqlType.F32),
        (SqlType.Boolean, SqlType.I32),
        (SqlType.I32, SqlType.Boolean),
        (SqlType.Uuid, SqlType.Text),
        (SqlType.I16, SqlType.Text),
        (SqlType.I32, SqlType.Text),
        (SqlType.I64, SqlType.Text),
        (SqlType.Decimal, SqlType.Text),
        (SqlType.F32, SqlType.Text),
        (SqlType.F64, SqlType.Text),
        (SqlType.Boolean, SqlType.Text),
        (SqlType.Timestamp, SqlType.Text),
        (SqlType.Date, SqlType.Text),
        (SqlType.Interval, SqlType.Text),
        (SqlType.Bpchar, SqlType.Text),
        (SqlType.Text, SqlType.Bpchar),
        (SqlType.Uuid, SqlType.Bpchar),
        (SqlType.I16, SqlType.Bpchar),
        (SqlType.I32, SqlType.Bpchar),
        (SqlType.I64, SqlType.Bpchar),
        (SqlType.Decimal, SqlType.Bpchar),
        (SqlType.F32, SqlType.Bpchar),
        (SqlType.F64, SqlType.Bpchar),
        (SqlType.Boolean, SqlType.Bpchar),
        (SqlType.Time, SqlType.Text),
    ];
    internal static readonly (SqlType, SqlType)[] NonEqualityCasts =
    [
        (SqlType.Decimal, SqlType.Text),
        (SqlType.F32, SqlType.Text),
        (SqlType.F64, SqlType.Text),
        (SqlType.Interval, SqlType.Text),
        (SqlType.Decimal, SqlType.Bpchar),
        (SqlType.F32, SqlType.Bpchar),
        (SqlType.F64, SqlType.Bpchar),
    ];
}
