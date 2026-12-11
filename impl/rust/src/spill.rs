//! External merge sort with spill-to-disk for `ORDER BY` (spec/design/spill.md). A [`Sorter`]
//! accumulates pushed rows up to a **work-memory budget**; when a file-backed database exceeds it,
//! the sorter stable-sorts the in-memory run and **spills** it to a temporary file, then
//! **k-way-merges** all runs at `finish`, reproducing the in-memory stable sort byte-for-byte
//! (spill.md §4/§6).
//!
//! **Not a §8 byte contract** (spill.md §6): spill changes *when* rows are resident, never *what* a
//! query observes (results + cost are invariant — the sort is unmetered, cost.md §3). So the run
//! file's bytes are a **per-core internal** self-describing row codec, round-tripped only within one
//! core during one query while the database file is unchanged — *not* the §8 on-disk record format.
//! Run files come from the spill host ([`crate::spillhost`]); no dependency (CLAUDE.md §14), no
//! `unsafe` (§13).

use std::cmp::Ordering;
use std::collections::BinaryHeap;
use std::io::{self, BufReader, BufWriter, Read, Write};
use std::sync::Arc;

use crate::collation::Collation;
use crate::cost::StateCharge;
use crate::decimal::Decimal;
use crate::error::{EngineError, Result, SqlState};
use crate::executor::key_cmp;
use crate::interval::Interval;
use crate::json;
use crate::spillhost::{SpillAppender, SpillFile, SpillHost, SpillReader};
use crate::storage::Row;
use crate::value::{ArrayVal, RangeVal, Unfetched, Value};

/// The default work-memory budget, in **bytes** (256 MiB) — the [`crate::OpenOptions::work_mem`]
/// default (spec/design/spill.md §2, api.md §2.1). Matches the buffer-pool default so a RAM-sized
/// `ORDER BY` stays fully in memory under the default; a host bounds a hostile/large sort by
/// lowering it. A handle setting, never stored in the file.
pub const DEFAULT_WORK_MEM: usize = 256 * 1024 * 1024;

/// One `ORDER BY` key — mirrors `plan.order`. The collation (`Some` ⇒ a non-`C` UCA order) is handled OUTSIDE the spill
/// sorter: a collated ORDER BY never reaches the `Sorter` (collation is in-memory only this slice
/// and the executor routes a collated sort to its decorate sorter, spec/design/collation.md §8), so
/// `cmp_rows` only ever sees `None` here and ignores the field.
#[derive(Clone, PartialEq)]
pub(crate) struct SortKey {
    /// The row slot holding the key.
    pub(crate) col: usize,
    pub(crate) descending: bool,
    pub(crate) nulls_first: bool,
    /// The linguistic collation of a collated text key; `None` orders by value (`C`).
    pub(crate) collation: Option<Arc<Collation>>,
}

impl SortKey {
    /// An ascending, NULLS LAST, uncollated key on `col`.
    pub(crate) fn asc(col: usize) -> SortKey {
        SortKey {
            col,
            descending: false,
            nulls_first: false,
            collation: None,
        }
    }
}

/// A row's resident bytes for the `work_mem` spill decision: the shared logical size schedule of
/// spec/design/memory.md §3 — the same number the query-memory account charges for sort and spill
/// state (§6.6), so every core spills at the same input row. Rows reach a sorter or spill structure
/// with their untouched slots NULLed (§6.1), so no lazy reference hides a backing block here.
pub(crate) fn row_bytes(row: &Row) -> usize {
    usize::try_from(crate::memsize::row_bytes(row)).unwrap_or(usize::MAX)
}

/// The external merge sorter (spec/design/spill.md §4). Push rows, then `finish` to read them back
/// in `ORDER BY` order. Bounds resident memory to `budget` bytes by spilling sorted runs; an
/// in-memory database (or `budget == 0`) keeps everything resident and just stable-sorts at the end.
pub(crate) struct Sorter {
    keys: Arc<Vec<SortKey>>,
    /// The work-memory budget in bytes (`0` ⇒ unlimited — never spill).
    budget: usize,
    /// The spill host runs are written to, or `None` for an in-memory database (never spill).
    spill: Option<Arc<dyn SpillHost>>,
    /// The current in-memory run buffer (drained into a run when it exceeds `budget`).
    buf: Vec<Row>,
    buf_bytes: usize,
    /// Spilled sorted runs, in input order (run 0 = the first chunk of input — spill.md §6). Each
    /// run file is deleted when it is dropped.
    runs: Vec<Arc<dyn SpillFile>>,
    run_levels: Vec<usize>,
    /// The total rows pushed (the count `LIMIT`/`OFFSET` windows against — spill.md §5).
    total: usize,
    /// The query-memory charge of the resident run (memory.md §6.4): reserved per pushed row, returned
    /// when a run spills, and handed to the [`SortedRows`] at `finish` so it is returned when the
    /// sorted output's emission completes.
    charge: StateCharge,
}

impl Sorter {
    /// A sorter over the `keys`, bounded by `budget` bytes, spilling through `spill` (or `None` =
    /// never spill, the in-memory database / unlimited case).
    pub(crate) fn new(
        keys: Vec<SortKey>,
        budget: usize,
        spill: Option<Arc<dyn SpillHost>>,
        charge: StateCharge,
    ) -> Sorter {
        Sorter {
            keys: Arc::new(keys),
            budget,
            spill,
            buf: Vec::new(),
            buf_bytes: 0,
            runs: Vec::new(),
            run_levels: Vec::new(),
            total: 0,
            charge,
        }
    }

    /// Whether this sorter may spill (a file-backed database with a positive budget).
    fn can_spill(&self) -> bool {
        self.spill.is_some() && self.budget > 0
    }

    /// Push one row into the sorter. Spills the current run to disk when the in-memory buffer
    /// exceeds the budget, or when the account rejects the row's reservation — the rejected row is
    /// never charged and leaves with the run (file-backed databases only, memory.md §6.6). A sorter
    /// that cannot spill returns the `54P05` for the caller to pass through
    /// [`crate::cost::Meter::cost_first`] (memory.md §6.7).
    pub(crate) fn push(&mut self, row: Row) -> Result<()> {
        let mut rejected = false;
        if self.can_spill() {
            let bytes = row_bytes(&row);
            rejected = !self.charge.try_reserve_direct(bytes as i64);
            self.buf_bytes += bytes;
        } else if self.charge.active() {
            self.charge.reserve_direct(row_bytes(&row) as i64)?;
        }
        self.total += 1;
        self.buf.push(row);
        if self.can_spill() && (rejected || self.buf_bytes > self.budget) {
            self.spill_run()?;
        }
        Ok(())
    }

    /// The number of rows pushed (the sort's output cardinality — the window clamps against it).
    pub(crate) fn total(&self) -> usize {
        self.total
    }

    /// Stable comparator over the order keys: the first non-equal key decides; a full tie is
    /// `Equal` (the caller's sort is stable, so ties keep input order — spill.md §6).
    fn cmp_rows(keys: &[SortKey], a: &Row, b: &Row) -> Ordering {
        // The collation field is always `None` here (a collated sort never uses this sorter — see
        // the SortKey doc), so it is ignored: the C/value comparator orders every key.
        for SortKey {
            col: idx,
            descending,
            nulls_first,
            ..
        } in keys
        {
            let ord = key_cmp(&a[*idx], &b[*idx], *descending, *nulls_first);
            if ord != Ordering::Equal {
                return ord;
            }
        }
        Ordering::Equal
    }

    /// Stable-sort the in-memory buffer and write it as one sorted run file, then clear the buffer.
    fn spill_run(&mut self) -> Result<()> {
        let keys = self.keys.clone();
        self.buf.sort_by(|a, b| Sorter::cmp_rows(&keys, a, b));
        let spill = self.spill.clone().expect("spill_run requires a spill host");
        let file: Arc<dyn SpillFile> = Arc::from(spill.create(crate::spillhost::SpillKind::Sort)?);
        let mut w = BufWriter::new(SpillAppender::new(file.clone(), 0));
        let write_result = (|| -> io::Result<()> {
            write_u64(&mut w, self.buf.len() as u64)?;
            for row in &self.buf {
                write_row(&mut w, row)?;
            }
            w.flush()
        })();
        drop(w);
        if let Err(e) = write_result {
            file.close();
            return Err(io_error(e));
        }
        self.runs.push(file);
        self.run_levels.push(0);
        self.buf.clear();
        self.buf_bytes = 0;
        // The run left memory: its rows' charge goes with it (memory.md §6.4/§6.6).
        self.charge.release_all();
        // Binary compaction merges adjacent equally sized run generations. At most one run per
        // machine-word bit survives: descriptor and run metadata counts never scale with rows.
        while self.run_levels.len() >= 2 {
            let n = self.run_levels.len();
            if self.run_levels[n - 1] != self.run_levels[n - 2] {
                break;
            }
            let level = self.run_levels[n - 1] + 1;
            let sources = vec![
                Source::open_file(self.runs[n - 2].clone())?,
                Source::open_file(self.runs[n - 1].clone())?,
            ];
            let count = sources
                .iter()
                .map(|s| match s {
                    Source::File { remaining, .. } => *remaining,
                    _ => 0,
                })
                .sum();
            let merged = merge_pair_to_file(
                sources,
                count,
                self.keys.clone(),
                spill.as_ref(),
                self.charge.sibling(),
            )?;
            self.runs.truncate(n - 2);
            self.run_levels.truncate(n - 2);
            self.runs.push(merged);
            self.run_levels.push(level);
        }
        Ok(())
    }

    /// Finish: return the rows in `ORDER BY` order. With no spilled run this is the unchanged
    /// in-memory stable sort (the dominant RAM-sized fast path); otherwise it stable-sorts the final
    /// partial buffer and k-way-merges it with the runs.
    pub(crate) fn finish(mut self) -> Result<SortedRows> {
        let keys = self.keys.clone();
        self.buf.sort_by(|a, b| Sorter::cmp_rows(&keys, a, b));
        let heads = self.charge.sibling();
        let charge = std::mem::take(&mut self.charge);
        if self.runs.is_empty() {
            return Ok(SortedRows::InMemory(
                std::mem::take(&mut self.buf).into_iter(),
                charge,
            ));
        }
        // Sources: each spilled run, then the final in-memory buffer last (it holds the latest input
        // positions, so it is the highest source index — the tie-break that reproduces input order).
        // A run that fails to open is deleted, and so are the rest as `self` drops.
        let mut sources: Vec<Source> = Vec::with_capacity(self.runs.len() + 1);
        for run in std::mem::take(&mut self.runs) {
            sources.push(Source::open_file(run)?);
        }
        sources.push(Source::Mem(std::mem::take(&mut self.buf).into_iter()));
        let mut merger = Merger {
            sources,
            heap: BinaryHeap::new(),
            heads,
        };
        merger.prime(&keys)?;
        Ok(SortedRows::Merge(merger, charge))
    }
}

fn merge_pair_to_file(
    sources: Vec<Source>,
    count: u64,
    keys: Arc<Vec<SortKey>>,
    spill: &dyn SpillHost,
    heads: StateCharge,
) -> Result<Arc<dyn SpillFile>> {
    let mut merger = Merger {
        sources,
        heap: BinaryHeap::new(),
        heads,
    };
    merger.prime(&keys)?;
    let file: Arc<dyn SpillFile> = Arc::from(spill.create(crate::spillhost::SpillKind::Merge)?);
    let mut writer = BufWriter::new(SpillAppender::new(file.clone(), 0));
    let result = (|| -> Result<()> {
        write_u64(&mut writer, count).map_err(io_error)?;
        while let Some(row) = merger.next()? {
            write_row(&mut writer, &row).map_err(io_error)?;
        }
        writer.flush().map_err(io_error)
    })();
    drop(writer);
    if let Err(err) = result {
        file.close();
        return Err(err);
    }
    Ok(file)
}

/// The sorted output stream (spec/design/spill.md §4). The window/projection loop pulls rows one at
/// a time, so neither the input nor the output is re-materialized in the spill case.
pub(crate) enum SortedRows {
    /// No spill: the in-memory stable-sorted buffer, and its query-memory charge (memory.md §6.4).
    InMemory(std::vec::IntoIter<Row>, StateCharge),
    /// Spilled: a k-way merge of the run files + the final buffer, and the final buffer's charge.
    Merge(Merger, StateCharge),
}

impl SortedRows {
    /// The next row in sort order, or `None` at the end. Reading a spilled run can fail (I/O), so
    /// this returns `Result`.
    pub(crate) fn next(&mut self) -> Result<Option<Row>> {
        match self {
            SortedRows::InMemory(it, _) => Ok(it.next()),
            SortedRows::Merge(m, _) => m.next(),
        }
    }

    /// Return the sort state's remaining query-memory charge — the emission completed (memory.md
    /// §6.4). Dropping the rows does the same; this names the spec'd release point.
    pub(crate) fn release(&mut self) {
        match self {
            SortedRows::InMemory(_, charge) | SortedRows::Merge(_, charge) => charge.release_all(),
        }
    }
}

/// One merge input: a spilled run file (read back lazily, one row at a time) or the final in-memory
/// buffer.
enum Source {
    File {
        reader: Option<BufReader<SpillReader>>,
        file: Arc<dyn SpillFile>,
        remaining: u64,
    },
    Mem(std::vec::IntoIter<Row>),
}

impl Drop for Source {
    fn drop(&mut self) {
        self.cleanup();
    }
}

impl Source {
    /// Read a spilled run back from its start. The source owns the run: it is deleted when the run
    /// is exhausted, on cleanup, or here on failure.
    fn open_file(file: Arc<dyn SpillFile>) -> Result<Source> {
        let mut reader = BufReader::new(SpillReader::new(file.clone(), 0));
        let remaining = match read_u64(&mut reader) {
            Ok(n) => n,
            Err(e) => {
                file.close();
                return Err(io_error(e));
            }
        };
        Ok(Source::File {
            reader: Some(reader),
            file,
            remaining,
        })
    }

    fn next(&mut self) -> Result<Option<Row>> {
        match self {
            Source::Mem(it) => Ok(it.next()),
            Source::File {
                reader,
                file,
                remaining,
            } => {
                if *remaining == 0 {
                    // Exhausted — delete the run file eagerly so a long merge never holds them all.
                    drop(reader.take());
                    file.close();
                    return Ok(None);
                }
                *remaining -= 1;
                Ok(Some(
                    read_row(reader.as_mut().expect("a live run owns a reader"))
                        .map_err(io_error)?,
                ))
            }
        }
    }

    /// Best-effort cleanup of an undrained run file (a `LIMIT` may stop the merge early).
    fn cleanup(&mut self) {
        if let Source::File { file, reader, .. } = self {
            drop(reader.take());
            file.close();
        }
    }
}

/// The k-way merge over the run/buffer sources (spec/design/spill.md §4).
pub(crate) struct Merger {
    sources: Vec<Source>,
    heap: BinaryHeap<HeapItem>,
    /// The heads read back from spilled runs (memory.md §6.8): each reserves its `row_bytes` as it
    /// enters the heap and is released when it leaves. The final in-memory buffer's rows are already
    /// charged with it, so its heads reserve nothing. The merge cannot spill further, so a head whose
    /// reservation the account rejects is held uncharged (at most one row per run).
    heads: StateCharge,
}

impl Merger {
    /// Reserve a head from source `i` if it fits, returning the bytes it holds: a spilled run's row
    /// is new memory; a rejected head, and the in-memory buffer's, hold nothing.
    fn charge_head(&mut self, i: usize, row: &Row) -> i64 {
        if !self.heads.active() || !matches!(self.sources[i], Source::File { .. }) {
            return 0;
        }
        let bytes = crate::memsize::row_bytes(row);
        if self.heads.try_reserve_direct(bytes) {
            bytes
        } else {
            0
        }
    }

    /// Read each source's first row into the heap, in source order.
    fn prime(&mut self, keys: &Arc<Vec<SortKey>>) -> Result<()> {
        for i in 0..self.sources.len() {
            if let Some(row) = self.sources[i].next()? {
                let charged = self.charge_head(i, &row);
                self.heap.push(HeapItem {
                    row,
                    source: i,
                    keys: keys.clone(),
                    charged,
                });
            }
        }
        Ok(())
    }

    /// The next row in order. The popped head's source replaces it (reserved first), then the popped
    /// head's charge is released as the row leaves the merge.
    fn next(&mut self) -> Result<Option<Row>> {
        let Some(item) = self.heap.pop() else {
            return Ok(None);
        };
        // Advance the source the popped row came from and re-insert its next head.
        if let Some(row) = self.sources[item.source].next()? {
            let charged = self.charge_head(item.source, &row);
            self.heap.push(HeapItem {
                row,
                source: item.source,
                keys: item.keys.clone(),
                charged,
            });
        }
        self.heads.release(item.charged);
        Ok(Some(item.row))
    }
}

impl Drop for Merger {
    fn drop(&mut self) {
        // A `LIMIT` (or an error) can stop the merge before every run is drained — delete any run
        // files still on disk so the spill never leaks temp files (spill.md §4).
        for s in &mut self.sources {
            s.cleanup();
        }
    }
}

/// A heap entry: the current head row of a source. `Ord` is reversed so `BinaryHeap` (a max-heap)
/// pops the **smallest** by the order keys, ties broken by the **lowest source index** — exactly
/// input order, reproducing the in-memory stable sort (spec/design/spill.md §6).
struct HeapItem {
    row: Row,
    source: usize,
    keys: Arc<Vec<SortKey>>,
    /// The query-memory bytes this head holds (zero for the in-memory buffer's rows).
    charged: i64,
}

impl PartialEq for HeapItem {
    fn eq(&self, other: &Self) -> bool {
        self.cmp(other) == Ordering::Equal
    }
}
impl Eq for HeapItem {}
impl PartialOrd for HeapItem {
    fn partial_cmp(&self, other: &Self) -> Option<Ordering> {
        Some(self.cmp(other))
    }
}
impl Ord for HeapItem {
    fn cmp(&self, other: &Self) -> Ordering {
        let by_key = Sorter::cmp_rows(&self.keys, &self.row, &other.row);
        let order = if by_key != Ordering::Equal {
            by_key
        } else {
            self.source.cmp(&other.source)
        };
        // Reverse: the row that should come FIRST must be the GREATEST so the max-heap pops it.
        order.reverse()
    }
}

// ---- per-core self-describing run codec (spill.md §4) -------------------------------------------

fn io_error(e: io::Error) -> EngineError {
    EngineError::new(SqlState::IoError, format!("spill I/O error: {e}"))
}

fn write_u32<W: Write>(w: &mut W, n: u32) -> io::Result<()> {
    w.write_all(&n.to_le_bytes())
}
fn write_u64<W: Write>(w: &mut W, n: u64) -> io::Result<()> {
    w.write_all(&n.to_le_bytes())
}
fn write_bytes<W: Write>(w: &mut W, b: &[u8]) -> io::Result<()> {
    write_u32(w, b.len() as u32)?;
    w.write_all(b)
}

pub(crate) fn write_row<W: Write>(w: &mut W, row: &Row) -> io::Result<()> {
    write_u32(w, row.len() as u32)?;
    for v in row {
        write_value(w, v)?;
    }
    Ok(())
}

fn write_value<W: Write>(w: &mut W, v: &Value) -> io::Result<()> {
    match v {
        Value::Null => w.write_all(&[0]),
        Value::Int(n) => {
            w.write_all(&[1])?;
            w.write_all(&n.to_le_bytes())
        }
        Value::Bool(b) => w.write_all(&[2, u8::from(*b)]),
        // Floats — internal spill tags 13/14 (this is the merge-sort scratch format, not the
        // cross-core on-disk format, so the tag space is local). Store the IEEE bits verbatim.
        Value::Float64(f) => {
            w.write_all(&[13])?;
            w.write_all(&f.to_bits().to_le_bytes())
        }
        Value::Float32(f) => {
            w.write_all(&[14])?;
            w.write_all(&f.to_bits().to_le_bytes())
        }
        Value::Text(s) => {
            w.write_all(&[3])?;
            write_bytes(w, s.as_bytes())
        }
        Value::Bpchar(s) => {
            w.write_all(&[24])?;
            write_bytes(w, s.as_bytes())
        }
        Value::Decimal(d) => {
            w.write_all(&[4])?;
            let (neg, scale, groups) = d.to_codec();
            w.write_all(&[u8::from(neg)])?;
            write_u32(w, scale)?;
            write_u32(w, groups.len() as u32)?;
            for g in groups {
                w.write_all(&g.to_le_bytes())?;
            }
            Ok(())
        }
        Value::Bytea(b) => {
            w.write_all(&[5])?;
            write_bytes(w, b)
        }
        // A host value — tag 26: its type's interned id (process-local, as a spill file is) then
        // its body (host-types.md §3).
        // A float, decimal, interval or jsonb class's host value — tag 28: its type's interned id,
        // then its class's built-in value (builtin-registration.md §7 step 6c item 6d).
        Value::Host(h) if let Some(c) = h.carried() => {
            w.write_all(&[28])?;
            write_u32(w, crate::host_type::spill_id(&h.ty))?;
            write_value(w, &c)
        }
        Value::Host(h) => match h.inline_num() {
            // An integer- or bool-class host value — tag 27: its type's id, then the integer (a
            // boolean's 0 or 1); the type's class tells the form back.
            Some(n) => {
                w.write_all(&[27])?;
                write_u32(w, crate::host_type::spill_id(&h.ty))?;
                write_u64(w, n as u64)
            }
            None => {
                w.write_all(&[26])?;
                write_u32(w, crate::host_type::spill_id(&h.ty))?;
                write_bytes(w, h.body())
            }
        },
        Value::Uuid(u) => {
            w.write_all(&[6])?;
            w.write_all(u)
        }
        Value::Timestamp(m) => {
            w.write_all(&[7])?;
            w.write_all(&m.to_le_bytes())
        }
        Value::Timestamptz(m) => {
            w.write_all(&[8])?;
            w.write_all(&m.to_le_bytes())
        }
        // Date — tag 17 (the i32 day count); internal merge-sort scratch format (spec/design/date.md).
        Value::Date(d) => {
            w.write_all(&[17])?;
            w.write_all(&d.to_le_bytes())
        }
        // Time — tag 25 (the i64 µs since midnight); internal scratch format (spec/design/time.md).
        Value::Time(t) => {
            w.write_all(&[25])?;
            w.write_all(&t.to_le_bytes())
        }
        // Interval — tag 12 (tags 9/10/11 are the Unfetched forms below); months, days, micros.
        Value::Interval(iv) => {
            w.write_all(&[12])?;
            w.write_all(&iv.months.to_le_bytes())?;
            w.write_all(&iv.days.to_le_bytes())?;
            w.write_all(&iv.micros.to_le_bytes())
        }
        // Composite — tag 15: field count then each field value, recursive (spec/design/composite.md).
        // Internal merge-sort scratch format only, so the recursion needs no type context.
        Value::Composite(fields) => {
            w.write_all(&[15])?;
            write_u32(w, fields.len() as u32)?;
            for f in fields {
                write_value(w, f)?;
            }
            Ok(())
        }
        // Array — tag 16: ndim, then per-dimension (length, lower bound), then each element value,
        // recursive (spec/design/array.md). Internal merge-sort scratch format only, so the
        // recursion needs no type context; the full shape round-trips (multidim + custom bounds).
        Value::Array(arr) => {
            w.write_all(&[16])?;
            write_u32(w, arr.ndim() as u32)?;
            for d in 0..arr.ndim() {
                write_u32(w, arr.dims[d] as u32)?;
                write_u32(w, arr.lbounds[d] as u32)?;
            }
            for e in &arr.elements {
                write_value(w, e)?;
            }
            Ok(())
        }
        // Range — tag 18: the flags byte (EMPTY/LB_INF/UB_INF/LB_INC/UB_INC) then each present
        // bound value, recursive (spec/design/ranges.md §4). Internal merge-sort scratch format
        // only, so the recursion needs no element-type context — the bound `Value`s round-trip
        // themselves. A range column can ride a spilling sort as a carried (non-key) column even
        // before range ORDER BY lands (R3), so it must spill faithfully now.
        Value::Range(rv) => {
            let mut flags = 0u8;
            if rv.empty {
                flags |= 0x01;
            }
            if rv.lower.is_none() {
                flags |= 0x02;
            }
            if rv.upper.is_none() {
                flags |= 0x04;
            }
            if rv.lower_inc {
                flags |= 0x08;
            }
            if rv.upper_inc {
                flags |= 0x10;
            }
            w.write_all(&[18, flags])?;
            if !rv.empty {
                if let Some(lo) = &rv.lower {
                    write_value(w, lo)?;
                }
                if let Some(hi) = &rv.upper {
                    write_value(w, hi)?;
                }
            }
            Ok(())
        }
        // json — tag 19: the verbatim text. jsonb — tag 20: the canonical text (jsonb_out →
        // jsonb_in round-trips exactly, since the output is canonical). Internal merge-sort scratch
        // format only (spec/design/json.md); a json/jsonb column can ride a spilling sort as a
        // carried (jsonb also a key) column, so it must spill faithfully.
        Value::Json(s) => {
            w.write_all(&[19])?;
            write_bytes(w, s.as_bytes())
        }
        Value::Jsonb(n) => {
            w.write_all(&[20])?;
            write_bytes(w, json::jsonb_out(n).as_bytes())
        }
        // jsonpath — tag 22: its canonical text (jsonpath.md §1), as a json value spills.
        Value::JsonPath(source) => {
            w.write_all(&[22])?;
            write_bytes(w, source.as_bytes())
        }
        // An enum — tag 23: the label then its sort key. Read back as a fresh entry, which compares
        // and renders as the shared one does (spec/design/enum.md §3).
        Value::Enum(e) => {
            w.write_all(&[23])?;
            write_bytes(w, e.label.as_bytes())?;
            write_bytes(w, &e.sort_key)
        }
        // An untouched large-value reference rides along to the output unread (spill.md §4); spill
        // it opaquely (the pointer/inline block) so it round-trips, never resolving it. The same
        // pass-through covers an inline-deferred value (lazy-record.md §5a) — tag 21: write just its
        // body span out of the shared page block (the block itself never reaches the run file).
        Value::Unfetched(Unfetched::Inline {
            block,
            off,
            len,
            bare,
            ..
        }) => {
            w.write_all(&[21])?;
            let body = &block[*off as usize..*off as usize + *len as usize];
            if *bare {
                // The run file holds the single-value codec's body: the length, then the content.
                let mut out = Vec::with_capacity(2 + body.len());
                out.extend_from_slice(&(body.len() as u16).to_be_bytes());
                out.extend_from_slice(body);
                write_bytes(w, &out)
            } else {
                write_bytes(w, body)
            }
        }
        Value::Unfetched(Unfetched::External { first, len, .. }) => {
            w.write_all(&[9])?;
            write_u32(w, first.page)?;
            w.write_all(&first.tag)?;
            write_u32(w, *len)
        }
        Value::Unfetched(Unfetched::InlineComp { comp, raw_len, .. }) => {
            w.write_all(&[10])?;
            write_u32(w, *raw_len)?;
            write_bytes(w, comp)
        }
        Value::Unfetched(Unfetched::ExternalComp {
            first,
            stored_len,
            raw_len,
            ..
        }) => {
            w.write_all(&[11])?;
            write_u32(w, first.page)?;
            w.write_all(&first.tag)?;
            write_u32(w, *stored_len)?;
            write_u32(w, *raw_len)
        }
    }
}

/// A spilled external value's first-page pointer: the page, then its 16-byte tag.
fn read_page_ref<R: Read>(r: &mut R) -> io::Result<crate::format::PageRef> {
    let page = read_u32(r)?;
    let mut tag = [0u8; 16];
    r.read_exact(&mut tag)?;
    Ok(crate::format::PageRef { page, tag })
}

fn read_u8<R: Read>(r: &mut R) -> io::Result<u8> {
    let mut b = [0u8; 1];
    r.read_exact(&mut b)?;
    Ok(b[0])
}
fn read_u32<R: Read>(r: &mut R) -> io::Result<u32> {
    let mut b = [0u8; 4];
    r.read_exact(&mut b)?;
    Ok(u32::from_le_bytes(b))
}
fn read_u64<R: Read>(r: &mut R) -> io::Result<u64> {
    let mut b = [0u8; 8];
    r.read_exact(&mut b)?;
    Ok(u64::from_le_bytes(b))
}
fn read_i64<R: Read>(r: &mut R) -> io::Result<i64> {
    let mut b = [0u8; 8];
    r.read_exact(&mut b)?;
    Ok(i64::from_le_bytes(b))
}
fn read_bytes<R: Read>(r: &mut R) -> io::Result<Vec<u8>> {
    let n = read_u32(r)? as usize;
    let mut b = vec![0u8; n];
    r.read_exact(&mut b)?;
    Ok(b)
}

pub(crate) fn read_row<R: Read>(r: &mut R) -> io::Result<Row> {
    let ncols = read_u32(r)? as usize;
    let mut row = Vec::with_capacity(ncols);
    for _ in 0..ncols {
        row.push(read_value(r)?);
    }
    Ok(row)
}

fn read_value<R: Read>(r: &mut R) -> io::Result<Value> {
    let tag = read_u8(r)?;
    Ok(match tag {
        0 => Value::Null,
        1 => Value::Int(read_i64(r)?),
        2 => Value::Bool(read_u8(r)? != 0),
        3 => Value::Text(
            String::from_utf8(read_bytes(r)?)
                .map_err(|_| io::Error::new(io::ErrorKind::InvalidData, "bad utf-8 in spill"))?,
        ),
        24 => Value::Bpchar(
            String::from_utf8(read_bytes(r)?)
                .map_err(|_| io::Error::new(io::ErrorKind::InvalidData, "bad utf-8 in spill"))?,
        ),
        26 => {
            let id = read_u32(r)?;
            let body = read_bytes(r)?;
            let e = crate::host_type::spill_entry(id).ok_or_else(|| {
                io::Error::new(io::ErrorKind::InvalidData, "unknown host type id in spill")
            })?;
            crate::host_type::host_value_of(&e, body)
        }
        27 => {
            let id = read_u32(r)?;
            let n = read_i64(r)?;
            let e = crate::host_type::spill_entry(id).ok_or_else(|| {
                io::Error::new(io::ErrorKind::InvalidData, "unknown host type id in spill")
            })?;
            crate::host_type::host_inline_value_of(&e, n)
        }
        28 => {
            let id = read_u32(r)?;
            let e = crate::host_type::spill_entry(id).ok_or_else(|| {
                io::Error::new(io::ErrorKind::InvalidData, "unknown host type id in spill")
            })?;
            crate::host_class_lanes::host_class_value_of(&e, read_value(r)?)
        }
        22 => Value::JsonPath(String::from_utf8(read_bytes(r)?).map_err(|_| {
            io::Error::new(io::ErrorKind::InvalidData, "bad jsonpath utf-8 in spill")
        })?),
        23 => {
            let label = String::from_utf8(read_bytes(r)?).map_err(|_| {
                io::Error::new(io::ErrorKind::InvalidData, "bad enum label utf-8 in spill")
            })?;
            let sort_key = read_bytes(r)?;
            Value::Enum(std::sync::Arc::new(crate::enum_type::EnumLabel {
                label,
                sort_key,
            }))
        }
        4 => {
            let neg = read_u8(r)? != 0;
            let scale = read_u32(r)?;
            let ng = read_u32(r)? as usize;
            let mut groups = Vec::with_capacity(ng);
            for _ in 0..ng {
                let mut b = [0u8; 2];
                r.read_exact(&mut b)?;
                groups.push(u16::from_le_bytes(b));
            }
            Value::Decimal(Decimal::from_codec(neg, scale, &groups))
        }
        5 => Value::Bytea(read_bytes(r)?),
        6 => {
            let mut u = [0u8; 16];
            r.read_exact(&mut u)?;
            Value::Uuid(u)
        }
        7 => Value::Timestamp(read_i64(r)?),
        8 => Value::Timestamptz(read_i64(r)?),
        17 => Value::Date(read_u32(r)? as i32),
        25 => Value::Time(read_i64(r)?),
        // The page block this value once referenced is long gone, so reconstitute a degenerate
        // form (a): a fresh single-body `Arc` it owns alone (off 0, full length) — lazy-record.md §5a.
        21 => {
            let body = read_bytes(r)?;
            let len = body.len() as u32;
            Value::Unfetched(Unfetched::Inline {
                block: Arc::new(body),
                off: 0,
                len,
                ty: crate::value::TypeRef::sentinel(),
                bare: false,
            })
        }
        9 => Value::Unfetched(Unfetched::External {
            first: read_page_ref(r)?,
            len: read_u32(r)?,
            ty: crate::value::TypeRef::sentinel(),
            paging: crate::value::PagerRef::default(),
            buffered: false,
        }),
        10 => {
            let raw_len = read_u32(r)?;
            let comp = read_bytes(r)?;
            Value::Unfetched(Unfetched::InlineComp {
                comp,
                raw_len,
                ty: crate::value::TypeRef::sentinel(),
                buffered: false,
            })
        }
        11 => Value::Unfetched(Unfetched::ExternalComp {
            first: read_page_ref(r)?,
            stored_len: read_u32(r)?,
            raw_len: read_u32(r)?,
            ty: crate::value::TypeRef::sentinel(),
            paging: crate::value::PagerRef::default(),
            buffered: false,
        }),
        12 => {
            let mut mb = [0u8; 4];
            r.read_exact(&mut mb)?;
            let mut db = [0u8; 4];
            r.read_exact(&mut db)?;
            Value::Interval(Interval {
                months: i32::from_le_bytes(mb),
                days: i32::from_le_bytes(db),
                micros: read_i64(r)?,
            })
        }
        13 => Value::Float64(f64::from_bits(read_u64(r)?)),
        14 => {
            let mut b = [0u8; 4];
            r.read_exact(&mut b)?;
            Value::Float32(f32::from_bits(u32::from_le_bytes(b)))
        }
        15 => {
            let n = read_u32(r)? as usize;
            let mut fields = Vec::with_capacity(n);
            for _ in 0..n {
                fields.push(read_value(r)?);
            }
            Value::Composite(fields)
        }
        16 => {
            let ndim = read_u32(r)? as usize;
            let mut dims = Vec::with_capacity(ndim);
            let mut lbounds = Vec::with_capacity(ndim);
            let mut n = usize::from(ndim != 0);
            for _ in 0..ndim {
                let len = read_u32(r)? as usize;
                let lb = read_u32(r)? as i32;
                n = n.saturating_mul(len);
                dims.push(len);
                lbounds.push(lb);
            }
            let mut elements = Vec::with_capacity(n);
            for _ in 0..n {
                elements.push(read_value(r)?);
            }
            Value::Array(ArrayVal {
                dims,
                lbounds,
                elements,
            })
        }
        18 => {
            let flags = read_u8(r)?;
            if flags & 0x01 != 0 {
                Value::Range(RangeVal::empty())
            } else {
                let lb_inf = flags & 0x02 != 0;
                let ub_inf = flags & 0x04 != 0;
                let lower = if lb_inf {
                    None
                } else {
                    Some(Box::new(read_value(r)?))
                };
                let upper = if ub_inf {
                    None
                } else {
                    Some(Box::new(read_value(r)?))
                };
                Value::Range(RangeVal {
                    empty: false,
                    lower,
                    upper,
                    lower_inc: flags & 0x08 != 0,
                    upper_inc: flags & 0x10 != 0,
                })
            }
        }
        19 => Value::Json(
            String::from_utf8(read_bytes(r)?)
                .map_err(|_| io::Error::new(io::ErrorKind::InvalidData, "bad utf-8 in spill"))?,
        ),
        20 => {
            let text = String::from_utf8(read_bytes(r)?)
                .map_err(|_| io::Error::new(io::ErrorKind::InvalidData, "bad utf-8 in spill"))?;
            let node = json::jsonb_in(&text)
                .map_err(|_| io::Error::new(io::ErrorKind::InvalidData, "bad jsonb in spill"))?;
            Value::Jsonb(node)
        }
        _ => {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                "bad spill value tag",
            ));
        }
    })
}

#[cfg(test)]
mod bounded_run_tests {
    use super::*;

    #[test]
    fn residency_is_the_logical_size_schedule() {
        let row = vec![Value::Int(1), Value::Text("abc".into()), Value::Null];
        assert_eq!(row_bytes(&row) as i64, crate::memsize::row_bytes(&row));
    }

    #[test]
    fn spilling_sort_bounds_run_metadata_and_merge_descriptors() {
        let mut sort = Sorter::new(
            vec![SortKey::asc(0)],
            1,
            Some(crate::spillhost::os_spill_host(std::env::temp_dir())),
            StateCharge::default(),
        );
        for i in 0..2048 {
            sort.push(vec![Value::Int(i % 7), Value::Int(i)]).unwrap();
            assert!(sort.runs.len() <= usize::BITS as usize);
            assert!(sort.buf.is_empty());
        }
        let mut rows = sort.finish().unwrap();
        if let SortedRows::Merge(merge, _) = &rows {
            assert!(merge.sources.len() <= usize::BITS as usize + 1);
        }
        let mut previous = (-1i64, -1i64);
        let mut count = 0;
        while let Some(row) = rows.next().unwrap() {
            let (Value::Int(key), Value::Int(position)) = (&row[0], &row[1]) else {
                unreachable!()
            };
            assert!(*key > previous.0 || (*key == previous.0 && *position > previous.1));
            previous = (*key, *position);
            count += 1;
        }
        assert_eq!(count, 2048);
    }

    /// An account below `work_mem` makes the sorter write a run whenever it rejects a row, instead of
    /// failing `54P05`; the output is still the stable sort (memory.md §6.4/§6.6).
    #[test]
    fn merge_heads_of_spilled_runs_are_charged() {
        // memory.md §6.8: each head read back from a spilled run reserves its row_bytes while it is in
        // the merge heap; the final in-memory buffer's rows are already charged with the buffer.
        let acct = crate::cost::QueryAccount {
            used: std::rc::Rc::new(std::cell::Cell::new(0)),
            limit: 1 << 40,
            floor: std::rc::Rc::new(std::cell::Cell::new(0)),
        };
        let row_size = crate::memsize::row_bytes(&[Value::Int(0), Value::Int(0)]);
        let mut sort = Sorter::new(
            vec![SortKey::asc(0)],
            (row_size * 3) as usize,
            Some(crate::spillhost::os_spill_host(std::env::temp_dir())),
            StateCharge::new(acct.clone()),
        );
        for i in 0..10 {
            sort.push(vec![Value::Int(i % 3), Value::Int(i)]).unwrap();
        }
        let buffered = sort.buf.len() as i64;
        let runs = sort.runs.len() as i64;
        assert!(runs > 0);
        let mut rows = sort.finish().unwrap();
        assert_eq!(acct.used.get(), (runs + buffered) * row_size);
        let mut count = 0;
        while rows.next().unwrap().is_some() {
            count += 1;
        }
        assert_eq!(count, 10);
        rows.release();
        assert_eq!(acct.used.get(), 0);

        // A head the account rejects is held uncharged: the merge cannot spill further.
        let tight = crate::cost::QueryAccount {
            used: std::rc::Rc::new(std::cell::Cell::new(0)),
            limit: 1,
            floor: std::rc::Rc::new(std::cell::Cell::new(0)),
        };
        let mut sort = Sorter::new(
            vec![SortKey::asc(0)],
            (row_size * 3) as usize,
            Some(crate::spillhost::os_spill_host(std::env::temp_dir())),
            StateCharge::new(tight.clone()),
        );
        for i in 0..10 {
            sort.push(vec![Value::Int(i % 3), Value::Int(i)]).unwrap();
        }
        let mut rows = sort.finish().unwrap();
        let mut count = 0;
        while rows.next().unwrap().is_some() {
            count += 1;
        }
        assert_eq!(count, 10);
        drop(rows);
        assert_eq!(tight.used.get(), 0);
    }

    #[test]
    fn rejected_reservations_write_runs_instead_of_failing() {
        let acct = crate::cost::QueryAccount {
            used: std::rc::Rc::new(std::cell::Cell::new(0)),
            limit: 1000,
            floor: std::rc::Rc::new(std::cell::Cell::new(0)),
        };
        let mut sort = Sorter::new(
            vec![SortKey::asc(0)],
            1 << 30,
            Some(crate::spillhost::os_spill_host(std::env::temp_dir())),
            StateCharge::new(acct.clone()),
        );
        for i in 0..200 {
            sort.push(vec![Value::Int(i % 7), Value::Int(i)]).unwrap();
            assert!(acct.used.get() <= acct.limit);
        }
        assert!(!sort.runs.is_empty());
        let mut rows = sort.finish().unwrap();
        let mut previous = (-1i64, -1i64);
        let mut count = 0;
        while let Some(row) = rows.next().unwrap() {
            let (Value::Int(key), Value::Int(position)) = (&row[0], &row[1]) else {
                unreachable!()
            };
            assert!(*key > previous.0 || (*key == previous.0 && *position > previous.1));
            previous = (*key, *position);
            count += 1;
        }
        assert_eq!(count, 200);
        drop(rows);
        assert_eq!(acct.used.get(), 0);
    }
}
