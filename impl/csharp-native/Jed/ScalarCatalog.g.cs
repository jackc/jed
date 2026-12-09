// Generated data from c7d5df45b37f4fb14339ef8118e4d889cc2513f1.
// Regenerate only with mise run csharp-native:codegen.
namespace Jed;

internal static class ScalarCatalog
{
    internal static readonly string[] KnownNames = ["i16", "smallint", "int2", "i32", "int", "integer", "int4", "i64", "bigint", "int8", "boolean", "bool", "text", "varchar", "character varying", "string", "bpchar", "decimal", "numeric", "dec", "bytea", "uuid", "timestamp", "timestamp without time zone", "timestamptz", "timestamp with time zone", "interval", "f32", "real", "float4", "f64", "double precision", "float", "float8", "date", "time", "time without time zone", "json", "jsonb", "jsonpath"];
    internal static readonly ScalarFact[] Facts =
    [
        new(SqlType.I16, "i16", "integer", -32768L, 32767L, 1, ["i16", "smallint", "int2"]),
        new(SqlType.I32, "i32", "integer", -2147483648L, 2147483647L, 2, ["i32", "int", "integer", "int4"]),
        new(SqlType.I64, "i64", "integer", -9223372036854775808L, 9223372036854775807L, 3, ["i64", "bigint", "int8"]),
        new(SqlType.Boolean, "boolean", "boolean", 0L, 0L, 0, ["boolean", "bool"]),
        new(SqlType.Text, "text", "text", 0L, 0L, 0, ["text", "varchar", "character varying", "string"]),
        new(SqlType.Bpchar, "bpchar", "bpchar", 0L, 0L, 0, ["bpchar"]),
        new(SqlType.Decimal, "decimal", "decimal", 0L, 0L, 0, ["decimal", "numeric", "dec"]),
        new(SqlType.Bytea, "bytea", "bytea", 0L, 0L, 0, ["bytea"]),
        new(SqlType.Uuid, "uuid", "uuid", 0L, 0L, 0, ["uuid"]),
        new(SqlType.Timestamp, "timestamp", "timestamp", 0L, 0L, 0, ["timestamp", "timestamp without time zone"]),
        new(SqlType.Timestamptz, "timestamptz", "timestamptz", 0L, 0L, 0, ["timestamptz", "timestamp with time zone"]),
        new(SqlType.Interval, "interval", "interval", 0L, 0L, 0, ["interval"]),
        new(SqlType.F32, "f32", "float", 0L, 0L, 1, ["f32", "real", "float4"]),
        new(SqlType.F64, "f64", "float", 0L, 0L, 2, ["f64", "double precision", "float", "float8"]),
        new(SqlType.Date, "date", "date", 0L, 0L, 0, ["date"]),
        new(SqlType.Time, "time", "time", 0L, 0L, 0, ["time", "time without time zone"]),
        new(SqlType.Json, "json", "json", 0L, 0L, 0, ["json"]),
        new(SqlType.Jsonb, "jsonb", "jsonb", 0L, 0L, 0, ["jsonb"]),
        new(SqlType.Jsonpath, "jsonpath", "jsonpath", 0L, 0L, 0, ["jsonpath"]),
    ];
}
