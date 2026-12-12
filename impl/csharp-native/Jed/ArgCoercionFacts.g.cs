// Generated data from 75c6c26feb7ad87d8a5d0203b30035b9d6f80ca8.
// Regenerate only with mise run csharp-native:codegen.
namespace Jed;

internal static class ArgCoercionFacts
{
    internal static readonly (string From, SqlType To, int Cost)[] Rows =
    [
        ("integer_literal", SqlType.I16, 2),
        ("i16", SqlType.I32, 1),
        ("i16", SqlType.I64, 2),
        ("i32", SqlType.I64, 1),
        ("i16", SqlType.Decimal, 3),
        ("i32", SqlType.Decimal, 3),
        ("i64", SqlType.Decimal, 3),
        ("i16", SqlType.F64, 4),
        ("i32", SqlType.F64, 4),
        ("i64", SqlType.F64, 4),
        ("decimal", SqlType.F64, 4),
        ("f32", SqlType.F64, 1),
        ("i16", SqlType.F32, 5),
        ("i32", SqlType.F32, 5),
        ("i64", SqlType.F32, 5),
        ("decimal", SqlType.F32, 5),
        ("bpchar", SqlType.Text, 3),
        ("text", SqlType.Bpchar, 3),
    ];
}
