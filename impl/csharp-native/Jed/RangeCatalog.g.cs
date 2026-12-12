// Generated data from 75c6c26feb7ad87d8a5d0203b30035b9d6f80ca8.
// Regenerate only with mise run csharp-native:codegen.
namespace Jed;

internal static class RangeCatalog
{
    internal static readonly RangeFact[] Facts =
    [
        new("i32range", SqlType.I32, ["int4range"], true),
        new("i64range", SqlType.I64, ["int8range"], true),
        new("numrange", SqlType.Decimal, [], false),
        new("tsrange", SqlType.Timestamp, [], false),
        new("tstzrange", SqlType.Timestamptz, [], false),
        new("daterange", SqlType.Date, [], true),
    ];
}
