//! Pending record versions (memory.md §7.1). A snapshot shares the root.
//! Mutation copies just the path and a small bucket, never a data page.
//! Only full byte-key equality and the displaced byte count are observable.

use std::collections::HashMap;
use std::hash::{BuildHasher, RandomState};
use std::sync::Arc;

const BITS: u32 = 4;
const FANOUT: usize = 1 << BITS;
const BUCKET_SIZE: usize = 64;

type Link = Option<Arc<Node>>;

#[derive(Clone, Default)]
pub(crate) struct StagedKeys {
    root: Link,
    hash: RandomState,
}

impl StagedKeys {
    pub(crate) fn is_empty(&self) -> bool {
        self.root.is_none()
    }

    pub(crate) fn clear(&mut self) {
        self.root = None;
    }

    pub(crate) fn insert(&mut self, key: Arc<[u8]>, bytes: i64) -> Option<i64> {
        let hash = self.hash.hash_one(key.as_ref());
        insert(&mut self.root, 0, hash, key, bytes)
    }

    pub(crate) fn remove(&mut self, key: &[u8]) -> Option<i64> {
        self.root.as_ref()?;
        remove(&mut self.root, 0, self.hash.hash_one(key), key)
    }
}

#[derive(Clone)]
enum Node {
    Branch([Link; FANOUT]),
    // Retain the directory hash for splits. The bucket's own HashMap
    // still compares complete keys, even after all 64 bits are consumed.
    Bucket(HashMap<Arc<[u8]>, (u64, i64)>),
}

fn slot(hash: u64, shift: u32) -> usize {
    (hash >> shift) as usize & (FANOUT - 1)
}

fn insert(link: &mut Link, shift: u32, hash: u64, key: Arc<[u8]>, bytes: i64) -> Option<i64> {
    let node = Arc::make_mut(link.get_or_insert_with(|| Arc::new(Node::Bucket(HashMap::new()))));
    match node {
        Node::Branch(children) => insert(
            &mut children[slot(hash, shift)],
            shift + BITS,
            hash,
            key,
            bytes,
        ),
        Node::Bucket(entries) => {
            let old = entries.insert(key, (hash, bytes));
            if entries.len() > BUCKET_SIZE && shift < u64::BITS {
                let mut children: [Link; FANOUT] = Default::default();
                for (key, (hash, bytes)) in std::mem::take(entries) {
                    insert(
                        &mut children[slot(hash, shift)],
                        shift + BITS,
                        hash,
                        key,
                        bytes,
                    );
                }
                *node = Node::Branch(children);
            }
            old.map(|(_, bytes)| bytes)
        }
    }
}

fn contains(node: &Node, shift: u32, hash: u64, key: &[u8]) -> bool {
    match node {
        Node::Bucket(entries) => entries.contains_key(key),
        Node::Branch(children) => children[slot(hash, shift)]
            .as_ref()
            .is_some_and(|child| contains(child, shift + BITS, hash, key)),
    }
}

fn remove(link: &mut Link, shift: u32, hash: u64, key: &[u8]) -> Option<i64> {
    let node = link.as_mut()?;
    // Deleting committed keys is a common miss. Do not detach even a
    // shared branch until we know the staged version exists.
    if Arc::strong_count(node) > 1 && !contains(node, shift, hash, key) {
        return None;
    }
    let (bytes, empty) = match Arc::make_mut(node) {
        Node::Bucket(entries) => (entries.remove(key)?.1, entries.is_empty()),
        Node::Branch(children) => {
            let bytes = remove(&mut children[slot(hash, shift)], shift + BITS, hash, key)?;
            (bytes, children.iter().all(Option::is_none))
        }
    };
    if empty {
        *link = None;
    }
    Some(bytes)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn split_copies_only_the_touched_path() {
        let mut root = None;
        for n in 0..=BUCKET_SIZE {
            let key = Arc::from(n.to_be_bytes());
            assert_eq!(insert(&mut root, 0, n as u64, key, n as i64), None);
        }
        let mut copy = root.clone();
        assert_eq!(remove(&mut copy, 0, 0, b"absent"), None);
        assert!(Arc::ptr_eq(root.as_ref().unwrap(), copy.as_ref().unwrap()));
        let zero = 0usize.to_be_bytes();
        assert_eq!(insert(&mut copy, 0, 0, Arc::from(zero), 5), Some(0));
        let Some(Node::Branch(original)) = root.as_deref() else {
            panic!("unsplit")
        };
        let Some(Node::Branch(changed)) = copy.as_deref() else {
            panic!("unsplit")
        };
        for i in 0..FANOUT {
            let shared = Arc::ptr_eq(original[i].as_ref().unwrap(), changed[i].as_ref().unwrap());
            assert_eq!(shared, i != 0);
        }
        assert_eq!(remove(&mut root, 0, 0, &zero), Some(0));
        assert_eq!(remove(&mut copy, 0, 0, &zero), Some(5));
    }

    #[test]
    fn full_directory_hash_collision_uses_exact_keys_and_prunes_empty_branches() {
        let mut root = None;
        for n in 0..=BUCKET_SIZE {
            let key = Arc::from(n.to_be_bytes());
            assert_eq!(insert(&mut root, 0, 42, key, n as i64), None);
        }
        let mut copy = root.clone();
        for n in (0..=BUCKET_SIZE).rev() {
            assert_eq!(remove(&mut copy, 0, 42, &n.to_be_bytes()), Some(n as i64));
        }
        assert!(copy.is_none());
        assert_eq!(remove(&mut root, 0, 42, &0usize.to_be_bytes()), Some(0));
    }

    #[test]
    fn snapshots_keep_their_hash_directory() {
        let mut keys = StagedKeys::default();
        for n in 0i64..4096 {
            assert_eq!(keys.insert(Arc::from(n.to_be_bytes()), n), None);
        }
        let mut saved = keys.clone();
        for n in (0i64..4096).step_by(3) {
            assert_eq!(keys.remove(&n.to_be_bytes()), Some(n));
        }
        keys.clear();
        assert!(keys.is_empty());
        for n in 0i64..4096 {
            assert_eq!(saved.remove(&n.to_be_bytes()), Some(n));
        }
        assert!(saved.is_empty());
    }
}
