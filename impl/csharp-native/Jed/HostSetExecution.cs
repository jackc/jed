using System.Runtime.CompilerServices;

namespace Jed;

internal static class HostSetExecution
{
    internal static async IAsyncEnumerable<SqlValue[]> Rows(RoutineCall call, SqlField[] fields, Catalog catalog, Meter meter,
        [EnumeratorCancellation] CancellationToken cancellation)
    {
        var routine = call.Routine;
        var arguments = new SqlValue[call.Arguments.Length];
        for (var i = 0; i < arguments.Length; i++)
            arguments[i] = await Evaluate.ExprAsync(call.Arguments[i], meter).ConfigureAwait(false);
        if (routine.Strict && arguments.Any(item => item.IsNull)) yield break;
        meter.Charge(routine.PrepareCost); meter.Guard();
        using var source = routine.Set!(arguments, fields).GetEnumerator();
        while (true)
        {
            meter.Checkpoint(cancellation);
            IReadOnlyList<SqlValue> current;
            try { if (!source.MoveNext()) yield break; current = source.Current; }
            catch (Exception error) when (error is not (SqlException or OperationCanceledException)) { throw HostFunctionExecution.NormalizeError(error); }
            meter.Charge(Estimate.Add(Costs.GeneratedRow, routine.Cost)); meter.Guard();
            if (current.Count != fields.Length) throw new SqlException(SqlStates.DataException, "wrong number of host result fields");
            var output = new SqlValue[fields.Length];
            for (var i = 0; i < fields.Length; i++)
            {
                var value = current[i]; var field = fields[i]; var type = field.Type;
                if (value.IsNull) value = SqlValue.Null(type);
                else if (type.Host is { } host) value = HostValues.Check(host, value);
                else if (type.IsInteger() && value.Type.IsInteger()) value = Resolve.Cast(value, type);
                else if (type != value.Type) throw new SqlException(SqlStates.DataException, "wrong host result type");
                output[i] = DomainPlan.Apply(field.Spec with { Domain = field.Domain }, Resolve.ApplyModifier(value, field.Spec), meter, catalog);
            }
            yield return output;
        }
    }
}
