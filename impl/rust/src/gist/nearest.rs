//! Best-first single-key host GiST traversal (gist.md §6.2). Defer page faults
//! and reference checks until a node comes off the frontier.
use super::*;
use crate::cost::{Meter, StateCharge};
use crate::costs::{COSTS, MEMORY_ENTRY};
use crate::host_type::HostGistDistance;
use crate::value::total_cmp_f64;
use std::cmp::{Ordering, Reverse};
use std::collections::BinaryHeap;

/// The frontier and the exact winners use the same SQL float and storage-key
/// order. At equal distances, nodes precede rows and open in enqueue order.
pub(crate) struct Ranked<T> {
    pub(crate) distance: f64,
    pub(crate) key: Vec<u8>,
    pub(crate) value: T,
    sequence: u64,
}

impl<T> Ranked<T> {
    pub(crate) fn row(distance: f64, key: Vec<u8>, value: T) -> Self {
        Self {
            distance,
            key,
            value,
            sequence: u64::MAX,
        }
    }
}

impl<T> Ord for Ranked<T> {
    fn cmp(&self, other: &Self) -> Ordering {
        total_cmp_f64(self.distance, other.distance)
            .then_with(|| self.sequence.cmp(&other.sequence))
            .then_with(|| self.key.cmp(&other.key))
    }
}

impl<T> PartialOrd for Ranked<T> {
    fn partial_cmp(&self, other: &Self) -> Option<Ordering> {
        Some(self.cmp(other))
    }
}

impl<T> PartialEq for Ranked<T> {
    fn eq(&self, other: &Self) -> bool {
        self.cmp(other).is_eq()
    }
}

impl<T> Eq for Ranked<T> {}

struct Pending {
    link: Link,
    parent: Option<Vec<GistBoundKey>>,
    depth: usize,
}

/// `Some` holds an unopened node. `None` is a candidate storage key.
type Item = Ranked<Option<Pending>>;

pub(crate) struct Frontier<'a> {
    source: Option<&'a disk::DiskGist>,
    lower: Option<HostGistDistance>,
    heap: BinaryHeap<Reverse<Item>>,
    sequence: u64,
    seen: HashSet<u32>,
    charge: StateCharge,
}

impl<'a> Frontier<'a> {
    pub(crate) fn new(
        tree: &'a disk::GistIndex,
        lower: Option<HostGistDistance>,
        meter: &mut Meter,
    ) -> Result<Self> {
        let (source, root) = match tree {
            disk::GistIndex::Resident(t) => {
                (t.source.as_deref(), (!t.is_empty()).then(|| t.root.clone()))
            }
            disk::GistIndex::Paged(t) => (Some(t.as_ref()), Some(Link::paged(t.root))),
        };
        let mut frontier = Self {
            source,
            lower,
            heap: BinaryHeap::new(),
            sequence: 0,
            seen: HashSet::new(),
            charge: meter.state_charge(),
        };
        if let Some(link) = root {
            frontier.push_node(
                f64::NEG_INFINITY,
                Pending {
                    link,
                    parent: None,
                    depth: 1,
                },
                meter,
            )?;
        }
        Ok(frontier)
    }

    fn push_node(&mut self, distance: f64, node: Pending, meter: &mut Meter) -> Result<()> {
        self.charge.reserve(meter, MEMORY_ENTRY)?;
        self.heap.push(Reverse(Ranked {
            distance,
            sequence: self.sequence,
            key: Vec::new(),
            value: Some(node),
        }));
        self.sequence += 1;
        Ok(())
    }

    fn distance(&self, bound: &[GistBoundKey], interior: bool, meter: &mut Meter) -> Result<f64> {
        let [GistBoundKey::Host(_, bytes)] = bound else {
            return Err(corrupt("expected a single host GiST bound"));
        };
        if interior && bytes.is_empty() {
            return Ok(f64::NEG_INFINITY);
        }
        meter.charge(COSTS.operator_eval);
        Ok(self
            .lower
            .as_ref()
            .map(|f| f(bytes))
            .filter(|d| !d.is_nan())
            .unwrap_or(f64::NEG_INFINITY))
    }

    /// Stop only on a strict improvement over the entire unseen frontier.
    /// Equal distances can still win the storage-key tie.
    pub(crate) fn next(
        &mut self,
        worst: Option<f64>,
        meter: &mut Meter,
    ) -> Result<Option<Vec<u8>>> {
        while let Some(Reverse(first)) = self.heap.peek() {
            if worst.is_some_and(|d| total_cmp_f64(first.distance, d).is_gt()) {
                break;
            }
            meter.checkpoint()?;
            let Reverse(item) = self.heap.pop().unwrap();
            self.charge.release(MEMORY_ENTRY + item.key.len() as i64);
            let Some(pending) = item.value else {
                return Ok(Some(item.key));
            };
            self.charge.reserve(meter, MEMORY_ENTRY + 4)?;
            let node = pending.link.load(
                self.source,
                pending.parent.as_deref(),
                pending.depth,
                &mut self.seen,
            )?;
            meter.charge(COSTS.page_read);
            match node.as_ref() {
                GistNode::Leaf(entries) => {
                    for e in entries {
                        let distance = self.distance(&e.bound, false, meter)?;
                        self.charge
                            .reserve(meter, MEMORY_ENTRY + e.skey.len() as i64)?;
                        self.heap
                            .push(Reverse(Ranked::row(distance, e.skey.clone(), None)));
                    }
                }
                GistNode::Interior(children) => {
                    meter.charge(COSTS.gist_descent);
                    for c in children {
                        let distance = self.distance(&c.bound, true, meter)?;
                        self.push_node(
                            distance,
                            Pending {
                                link: c.node.clone(),
                                parent: Some(c.bound.clone()),
                                depth: pending.depth + 1,
                            },
                            meter,
                        )?;
                    }
                }
            }
            meter.checkpoint()?;
        }
        Ok(None)
    }
}
