use super::*;

/// Deterministic lookup-only hash table. Buckets retain build-row indices in input order; probes
/// compare the full key bytes, so forced hash collisions cannot admit false matches. The executor
/// never iterates the map to emit rows.
pub(crate) struct HashJoinTable {
    entries: HashMap<u64, Vec<HashJoinEntry>>,
    hash: fn(&[u8]) -> u64,
    probe_offset: usize,
    /// The table's query-memory charge: `entry_bytes(build key)` per entry (memory.md §6.2), returned
    /// when the table is dropped at the end of its join step.
    charge: crate::cost::StateCharge,
}

struct HashJoinEntry {
    key: Vec<u8>,
    row: usize,
}

impl HashJoinTable {
    pub(crate) fn build(
        plan: &HashJoinPlan,
        build_offset: usize,
        probe_offset: usize,
        rows: &[Row],
        meter: &mut Meter,
    ) -> Result<Self> {
        Self::build_with_hash(
            plan,
            build_offset,
            probe_offset,
            rows,
            meter,
            hash_join_fnv1a,
        )
    }

    fn build_with_hash(
        plan: &HashJoinPlan,
        build_offset: usize,
        probe_offset: usize,
        rows: &[Row],
        meter: &mut Meter,
        hash: fn(&[u8]) -> u64,
    ) -> Result<Self> {
        let mut table = Self {
            entries: HashMap::new(),
            hash,
            probe_offset,
            charge: meter.state_charge(),
        };
        let indices: Vec<usize> = plan
            .keys
            .iter()
            .map(|key| key.right - build_offset)
            .collect();
        let types: Vec<&Type> = plan.keys.iter().map(|key| &key.ty).collect();
        for (row_index, row) in rows.iter().enumerate() {
            let Some(key) = hash_join_row_key(row, &indices, &types, COSTS.hash_build, meter)?
            else {
                continue;
            };
            if table.charge.active() {
                let bytes = crate::memsize::entry_bytes_at(row, &indices);
                table.charge.reserve(meter, bytes)?;
            }
            let hash = (table.hash)(&key);
            table.entries.entry(hash).or_default().push(HashJoinEntry {
                key,
                row: row_index,
            });
        }
        Ok(table)
    }

    pub(crate) fn probe(
        &self,
        plan: &HashJoinPlan,
        row: &Row,
        meter: &mut Meter,
    ) -> Result<Vec<usize>> {
        let indices: Vec<usize> = plan
            .keys
            .iter()
            .map(|key| key.left - self.probe_offset)
            .collect();
        let types: Vec<&Type> = plan.keys.iter().map(|key| &key.ty).collect();
        let Some(key) = hash_join_row_key(row, &indices, &types, COSTS.hash_probe, meter)? else {
            return Ok(Vec::new());
        };
        let mut rows = Vec::new();
        if let Some(entries) = self.entries.get(&(self.hash)(&key)) {
            for entry in entries {
                meter.checkpoint()?;
                let bytes = entry.key.len().min(key.len());
                meter.charge(COSTS.hash_probe * hash_join_work(bytes as i64));
                if entry.key == key {
                    rows.push(entry.row);
                }
            }
        }
        Ok(rows)
    }
}

/// Round each encoded part separately, but each candidate comparison once
/// for the whole framed key. Empty and NULL parts cost one unit.
pub(crate) fn hash_join_work(bytes: i64) -> i64 {
    1 + (bytes.max(1) - 1) / 4
}

/// Cost of the same part as `hash_join_row_key` for a set that retains values.
/// Count fixed and terminated keys without allocating their encoded copies.
/// Custom keys, decimals and containers use the ordinary encoder.
pub(super) fn hash_join_component_work(ty: &Type, value: &Value) -> Result<i64> {
    if matches!(value, Value::Null) {
        return Ok(1);
    }
    let width = ty.peel_width();
    if width != 0 {
        return Ok(hash_join_work(width as i64));
    }
    let terminated = match value {
        Value::Text(s) => Some(s.as_bytes()),
        Value::Bpchar(s) => Some(crate::value::bpchar_trim(s).as_bytes()),
        Value::Bytea(b) => Some(b.as_slice()),
        Value::Host(h) if !h.ty.custom_key() => h.bytes(),
        _ => None,
    };
    let len = match terminated {
        Some(b) => b.len() + 2 + b.iter().filter(|&&x| x == 0).count(),
        None => encode_typed_key(ty, value, None)?.len(),
    };
    Ok(hash_join_work(len as i64))
}

pub(crate) fn hash_join_row_key(
    row: &[Value],
    indices: &[usize],
    types: &[&Type],
    unit: i64,
    meter: &mut Meter,
) -> Result<Option<Vec<u8>>> {
    let mut frame = Vec::new();
    let values = indices.iter().zip(types).map(|(&i, &ty)| (ty, &row[i]));
    Ok(hash_join_frame(values, &mut frame, unit, meter)?.then_some(frame))
}

// Write each part straight to the destination frame. A NULL anywhere
// suppresses matching but leaves the remaining components chargeable.
pub(super) fn hash_join_frame<'a>(
    values: impl Iterator<Item = (&'a Type, &'a Value)>,
    frame: &mut Vec<u8>,
    unit: i64,
    meter: &mut Meter,
) -> Result<bool> {
    frame.clear();
    let mut present = true;
    for (ty, value) in values {
        meter.checkpoint()?;
        if matches!(value, Value::Null) {
            meter.charge(unit);
            present = false;
            continue;
        }
        let start = frame.len();
        frame.extend_from_slice(&[0; 4]);
        match (ty, value) {
            (Type::Scalar(t), Value::Int(x)) if t.is_integer() => {
                crate::encoding::append_int(frame, *t, *x)
            }
            (Type::Scalar(t), Value::Text(s)) if t.is_text() => {
                crate::encoding::append_terminated(frame, s.as_bytes())
            }
            _ => frame.extend_from_slice(&encode_typed_key(ty, value, None)?),
        }
        let len = frame.len() - start - 4;
        meter.charge(unit * hash_join_work(len as i64));
        let width = u32::try_from(len).expect("a row value fits the u32 key length contract");
        frame[start..start + 4].copy_from_slice(&width.to_be_bytes());
    }
    Ok(present)
}

pub(crate) fn hash_join_fnv1a(key: &[u8]) -> u64 {
    let mut hash = 14_695_981_039_346_656_037_u64;
    for byte in key {
        hash ^= u64::from(*byte);
        hash = hash.wrapping_mul(1_099_511_628_211);
    }
    hash
}

#[cfg(test)]
mod tests {
    use super::*;

    fn collide(_: &[u8]) -> u64 {
        0
    }

    #[test]
    fn forced_hash_collisions_recheck_full_keys() {
        let plan = HashJoinPlan {
            keys: vec![HashJoinKey {
                left: 0,
                right: 1,
                ty: Type::Scalar(ScalarType::Int32),
            }],
        };
        let rows = vec![
            vec![Value::Int(1), Value::Int(10)],
            vec![Value::Int(2), Value::Int(20)],
            vec![Value::Int(2), Value::Int(21)],
        ];
        let mut meter = Meter::new();
        let table =
            HashJoinTable::build_with_hash(&plan, 1, 0, &rows, &mut meter, collide).unwrap();
        let got = table
            .probe(&plan, &vec![Value::Int(2)], &mut meter)
            .unwrap();
        assert_eq!(got, vec![1, 2]);
        // Three builds, one probe and three framed comparisons including the miss.
        assert_eq!(meter.accrued, 3 * 6 + 1 + 3 * 2);
    }
}
