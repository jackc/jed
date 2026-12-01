// Generated data from cc38ecbc0a754477f5c62777b5366dd8964d1069.
// Regenerate only with mise run csharp-native:codegen.
namespace Jed;

internal static class ArgCoercionFacts
{
    internal static readonly (string From, SqlType To, int Cost)[] Rows =
    [
        ("i16", SqlType.I32, 1),
        ("i32", SqlType.I64, 1),
        ("i16", SqlType.I64, 2),
        ("f32", SqlType.F64, 1),
        ("integer_literal", SqlType.I32, 1),
        ("integer_literal", SqlType.I16, 2),
        ("i16", SqlType.Decimal, 3),
        ("i32", SqlType.Decimal, 3),
        ("i64", SqlType.Decimal, 3),
        ("integer_literal", SqlType.F64, 4),
        ("integer_literal", SqlType.F32, 5),
        ("decimal_literal", SqlType.F64, 4),
        ("decimal_literal", SqlType.F32, 5),
    ];
}
