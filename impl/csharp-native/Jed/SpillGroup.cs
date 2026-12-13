using System.Runtime.CompilerServices;
using System.Buffers.Binary;

namespace Jed;

// Input and state stay in original fold order. Only finalization replays the
// first-occurrence directory, once for each grouping set.
internal static class SpillGroup
{
    internal sealed record State(SqlValue[] Keys, SpillFold[] Folds, int Set);
    private static State Empty(GroupPlan plan, SqlValue[] keys, int set) => new(keys, plan.Aggregates.Select(a => new SpillFold(a)).ToArray(), set);
    private static long Size(State state, SqlValue[] selected)
    {
        var bytes = Meter.Add(MemorySize.EntryBytes(selected), MemorySchedule.Value);
        foreach (var fold in state.Folds) bytes = Meter.Add(bytes, fold.LogicalBytes());
        return bytes;
    }
    internal static byte[] Encode(State state)
    {
        var writer = new WireWriter(); writer.U32((uint)state.Set);
        foreach (var key in state.Keys) ScratchValues.Write(writer, key);
        foreach (var fold in state.Folds) fold.Write(writer);
        return writer.ToArray();
    }
    internal static State Decode(byte[] bytes, GroupPlan plan)
    {
        var reader = new WireReader(bytes); var set = checked((int)reader.U32());
        var keys = plan.Keys.Length == 0 ? Array.Empty<SqlValue>() : new SqlValue[plan.Keys.Length];
        for (var i = 0; i < keys.Length; i++) keys[i] = ScratchValues.Read(ref reader, plan.Keys[i].Type);
        var state = Empty(plan, keys, set);
        foreach (var fold in state.Folds) fold.Read(ref reader);
        reader.Finish(); return state;
    }
    internal static byte[] Key(int set, SqlValue[] values)
    {
        var identity = GroupExecution.EncodedIdentity(values);
        var key = new byte[checked(4 + identity.Length)];
        BinaryPrimitives.WriteUInt32BigEndian(key, (uint)set);
        identity.CopyTo(key, 4);
        return key;
    }
    private static async IAsyncEnumerable<SqlValue[]> Transferred(IAsyncEnumerable<SqlValue[]> source, Meter meter, [EnumeratorCancellation] CancellationToken token)
    {
        await foreach (var row in source.WithCancellation(token).ConfigureAwait(false))
        { try { yield return row; } finally { meter.Memory.Release(MemorySize.RowBytes(row)); } }
    }
    internal static async IAsyncEnumerable<SqlValue[]> Run(GroupPlan plan, IAsyncEnumerable<SqlValue[]> source,
        Resolved? filter, SpillPolicy policy, Meter meter, bool sourceMemory, IReadOnlySet<int>? touched, bool lane,
        ExplainNode? filterObservation, [EnumeratorCancellation] CancellationToken token)
    {
        await using var inputs = new SpillRowSpool(policy.Host, policy.WorkMem, meter);
        await using var output = new SpillRowSpool(policy.Host, policy.WorkMem, meter);
        await using var groups = new SpillGroupStore(policy, meter, lane, plan);
        await using var collections = new SpillAggregateInputs(policy, meter);
        if (lane && sourceMemory) source = Transferred(source, meter, token);
        if (!lane)
        {
            await using var scanned = new SpillRowSpool(policy.Host, policy.WorkMem, meter);
            await foreach (var item in source.WithCancellation(token).ConfigureAwait(false))
            {
                var row = new SqlValue[item.Length];
                for (var i = 0; i < row.Length; i++) row[i] = touched is not null && !touched.Contains(i) ? SqlValue.Null(item[i].Type) : (item[i].IsDeferred ? await item[i].ResolveAsync(token).ConfigureAwait(false) : item[i]);
                if (sourceMemory) meter.Memory.Release(MemorySize.RowBytes(item));
                await scanned.AppendOwned(row, token).ConfigureAwait(false);
            }
            // Scanned rows are fully resident, never reused or mutated, and
            // scanned is disposed before folding; retain the same owned array.
            await foreach (var row in scanned.Read(token).ConfigureAwait(false))
                if (await QueryExecution.KeepsAsync(filter, row, meter, filterObservation).ConfigureAwait(false))
                    await inputs.AppendOwned(row, token).ConfigureAwait(false);
            source = inputs.Read(token); filter = null;
        }
        if (lane && filter is not null)
        {
            source = AggregateLanePlan.Filtered(source, filter, meter, token,
                !AggregateLanePlan.RequiresAttempt(plan, meter), filterObservation);
            filter = null;
        }
        var sets = plan.Sets ?? [Enumerable.Range(0, plan.Keys.Length).ToArray()];
        var identitySets = sets.Select(set => set.Length == plan.Keys.Length && set.Where((slot, index) => slot != index).Any() == false).ToArray();
        var emptyKeys = Enumerable.Range(0, sets.Length).Select(set => Key(set, [])).ToArray();
        for (var set = 0; set < sets.Length; set++)
            if (sets[set].Length == 0)
            {
                var keys = plan.Keys.Select(key => SqlValue.Null(key.Type)).ToArray();
                var empty = Empty(plan, keys, set);
                await groups.Put(emptyKeys[set], empty, [], Size(empty, []), token).ConfigureAwait(false);
            }
        await foreach (var row in source.WithCancellation(token).ConfigureAwait(false))
        {
            if (!await QueryExecution.KeepsAsync(filter, row, meter, filterObservation).ConfigureAwait(false)) continue;
            var keys = plan.Keys.Length == 0 ? Array.Empty<SqlValue>() : new SqlValue[plan.Keys.Length];
            for (var i = 0; i < keys.Length; i++) keys[i] = await Evaluate.ExprAsync(plan.Keys[i], meter, row: row).ConfigureAwait(false);
            for (var set = 0; set < sets.Length; set++)
            {
                var selected = identitySets[set] ? keys : sets[set].Length == 0 ? Array.Empty<SqlValue>() : new SqlValue[sets[set].Length];
                if (!identitySets[set])
                    for (var slot = 0; slot < selected.Length; slot++) selected[slot] = keys[sets[set][slot]];
                foreach (var key in selected) GroupExecution.ChargeKey(key, meter);
                var identity = selected.Length == 0 ? emptyKeys[set] : Key(set, selected); var held = await groups.Get(identity, token).ConfigureAwait(false);
                State group; long ordinal;
                if (held is null)
                {
                    var outputKeys = plan.Keys.Select(key => SqlValue.Null(key.Type)).ToArray();
                    foreach (var slot in sets[set]) outputKeys[slot] = keys[slot];
                    group = Empty(plan, outputKeys, set); ordinal = await groups.Put(identity, group, selected, Size(group, selected), token).ConfigureAwait(false);
                }
                else { group = held.Value.State; ordinal = held.Value.Ordinal; }
                for (var i = 0; i < plan.Aggregates.Length; i++)
                {
                    var aggregate = plan.Aggregates[i]; var fold = group.Folds[i];
                    if (!await QueryExecution.KeepsValueAsync(aggregate.Filter, row, meter).ConfigureAwait(false)) continue;
                    meter.Charge(Costs.AggregateAccumulate); meter.Guard();
                    if (aggregate.WithinOrder is { } within)
                    {
                        var tuple = new SqlValue[within.Length];
                        for (var k = 0; k < tuple.Length; k++) tuple[k] = await Evaluate.ExprAsync(within[k].Expression, meter, row: row).ConfigureAwait(false);
                        await collections.Within(ordinal, i, aggregate, fold, tuple, token).ConfigureAwait(false);
                        continue;
                    }
                    var value = aggregate.Argument is null ? SqlValue.Integer(1) : await Evaluate.ExprAsync(aggregate.Argument, meter, row: row).ConfigureAwait(false);
                    if (aggregate.Extra is { Length: > 0 } && aggregate.Direct is null) { meter.Charge(Costs.OperatorEval); meter.Guard(); }
                    var extra = aggregate.Extra is { Length: > 0 } extraExpressions ? new SqlValue[extraExpressions.Length] : Array.Empty<SqlValue>();
                    for (var e = 0; e < extra.Length; e++) extra[e] = await Evaluate.ExprAsync(aggregate.Extra![e], meter, row: row).ConfigureAwait(false);
                    var order = aggregate.Order ?? []; var orderKeys = order.Length == 0 ? Array.Empty<SortValue>() : new SortValue[order.Length];
                    for (var k = 0; k < order.Length; k++)
                    {
                        var keyValue = aggregate.Direct is not null ? k == 0 ? value : extra[k - 1] :
                            await Evaluate.ExprAsync(order[k].Expression, meter, row: row).ConfigureAwait(false);
                        orderKeys[k] = CollationRules.Decorate(keyValue, order[k].Expression, meter);
                    }
                    if (aggregate.Distinct)
                    {
                        GroupExecution.ChargeKey(value, meter); foreach (var item in extra) GroupExecution.ChargeKey(item, meter);
                        if (!await collections.Distinct(ordinal, i, value, extra, aggregate, token).ConfigureAwait(false)) continue;
                    }
                    if (order.Length != 0) await collections.Ordered(ordinal, i, fold, value, extra, orderKeys, token).ConfigureAwait(false);
                    else await collections.Add(ordinal, i, 0, aggregate, fold, value, extra, token).ConfigureAwait(false);
                }
                await groups.Put(identity, group, selected, Size(group, selected), token).ConfigureAwait(false);
            }
            await groups.EndRow(token).ConfigureAwait(false);
        }
        await inputs.DisposeAsync().ConfigureAwait(false);
        for (var set = 0; set < sets.Length; set++)
            await foreach (var entry in groups.Read(token).ConfigureAwait(false))
            {
                var group = entry.Value.State; if (group.Set != set) continue;
                var grouping = plan.GroupingColumns ?? []; var aggregateStart = plan.Keys.Length + grouping.Length;
                var row = new SqlValue[aggregateStart + plan.Aggregates.Length]; group.Keys.CopyTo(row, 0);
                for (var i = 0; i < grouping.Length; i++)
                {
                    var mask = 0; foreach (var column in grouping[i]) mask = (mask << 1) | (sets[set].Contains(column) ? 0 : 1);
                    row[plan.Keys.Length + i] = SqlValue.Integer(mask, SqlType.I32);
                }
                for (var i = 0; i < plan.Aggregates.Length; i++)
                {
                    var aggregate = plan.Aggregates[i]; var direct = new SqlValue[aggregate.Direct?.Length ?? 0];
                    foreach (var argument in aggregate.Direct ?? []) await SubqueryExecution.EnsureLazy(argument).ConfigureAwait(false);
                    using (meter.SuppressCost()) for (var d = 0; d < direct.Length; d++) direct[d] = await Evaluate.ExprAsync(aggregate.Direct![d], meter, row: row).ConfigureAwait(false);
                    row[aggregateStart + i] = await collections.Result(entry.Value.Ordinal, i, aggregate, group.Folds[i], direct, token).ConfigureAwait(false);
                }
                if (lane || await QueryExecution.KeepsAsync(plan.Having, row, meter).ConfigureAwait(false)) await output.AppendOwned(row, token).ConfigureAwait(false);
            }
        await groups.DisposeAsync().ConfigureAwait(false); await collections.DisposeAsync().ConfigureAwait(false);
        if (lane && plan.Having is not null)
        {
            // memory.md §6: the bounded lane's HAVING stage copies the kept rows of the
            // finished output spool into a new spool and discards the old one.
            await using var kept = new SpillRowSpool(policy.Host, policy.WorkMem, meter);
            await foreach (var row in output.Read(token).ConfigureAwait(false))
                if (await QueryExecution.KeepsAsync(plan.Having, row, meter).ConfigureAwait(false)) await kept.Append(row, token).ConfigureAwait(false);
            await output.DisposeAsync().ConfigureAwait(false);
            await foreach (var row in kept.Read(token).ConfigureAwait(false)) yield return row;
            yield break;
        }
        await foreach (var row in output.Read(token).ConfigureAwait(false)) yield return row;
    }
}
