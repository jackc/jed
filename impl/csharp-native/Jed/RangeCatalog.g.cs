// Generated data from 6b2ffb6132bcea8111b869e8c88a0675bca59f6d.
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
