// Generated data from 6788ec9b6d4e5ed97de2874c7a6ebe90b36acf2f.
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
