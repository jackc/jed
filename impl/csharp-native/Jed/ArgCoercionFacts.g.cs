// Generated data from f923bb69e57540f50d301033f521203c963cc263.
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
