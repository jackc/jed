// Generated data from c7d5df45b37f4fb14339ef8118e4d889cc2513f1.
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
        ("bpchar", SqlType.Text, 3),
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
