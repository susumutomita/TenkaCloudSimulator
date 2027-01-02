//! Each engine has one registry. The serialized transaction turn spans
//! registration and notification. A connection can drop from any thread.
use super::{Error, Tx};
use std::{
    collections::BTreeMap,
    sync::{
        Arc, Mutex, MutexGuard, Weak,
        atomic::{AtomicBool, Ordering},
    },
};

#[derive(Clone, Debug, Eq, PartialEq, Ord, PartialOrd)]
pub struct Key {
    pub owner: i64,
    pub db: i64,
    pub name: Vec<u8>,
}

type Entries = BTreeMap<Key, Vec<Weak<AtomicBool>>>;
#[derive(Clone, Default)]
pub struct Watches(pub(super) Arc<Mutex<Entries>>);

impl Watches {
    fn entries(&self) -> MutexGuard<'_, Entries> {
        self.0
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
    }
    pub fn watcher(&self) -> Watcher {
        Watcher {
            registry: self.clone(),
            watched: BTreeMap::new(),
            touched: Arc::default(),
        }
    }
    pub(super) fn tell(&self, written: &[Key]) {
        let entries = self.entries();
        for key in written {
            if let Some(list) = entries.get(key) {
                for marker in list.iter().filter_map(Weak::upgrade) {
                    marker.store(true, Ordering::Release);
                }
            }
        }
    }
}

pub struct Watcher {
    registry: Watches,
    watched: BTreeMap<Key, bool>,
    touched: Arc<AtomicBool>,
}

impl Watcher {
    pub fn len(&self) -> usize {
        self.watched.len()
    }
    pub fn is_empty(&self) -> bool {
        self.watched.is_empty()
    }
    pub fn contains(&self, key: &Key) -> bool {
        self.watched.contains_key(key)
    }
    pub fn touched(&self) -> bool {
        self.touched.load(Ordering::Acquire)
    }
    pub fn unwatch(&mut self) {
        let mut entries = self.registry.entries();
        let own = Arc::downgrade(&self.touched);
        for key in self.watched.keys() {
            if let Some(list) = entries.get_mut(key) {
                list.retain(|watch| !Weak::ptr_eq(watch, &own));
                if list.is_empty() {
                    entries.remove(key);
                }
            }
        }
        self.watched.clear();
        self.touched.store(false, Ordering::Release);
    }
}
impl Drop for Watcher {
    fn drop(&mut self) {
        self.unwatch();
    }
}

impl Tx<'_> {
    pub fn key(&self, name: &[u8]) -> Key {
        Key {
            owner: self.owner,
            db: self.db,
            name: name.to_vec(),
        }
    }
    pub fn watch(&mut self, watcher: &mut Watcher, key: Key) {
        if !Arc::ptr_eq(&self.watches.0, &watcher.registry.0) || key.owner != self.owner {
            self.fail(Error::Stored);
            return;
        }
        if watcher.contains(&key) {
            return;
        }
        self.watches
            .entries()
            .entry(key.clone())
            .or_default()
            .push(Arc::downgrade(&watcher.touched));
        let existed = self.look(&key).is_some();
        watcher.watched.insert(key, existed);
    }
    /// Expiry and FLUSH only count if a previously live key disappeared.
    pub fn changed(&mut self, watcher: &Watcher) -> bool {
        if !Arc::ptr_eq(&self.watches.0, &watcher.registry.0) {
            self.fail(Error::Stored);
            return true;
        }
        watcher.touched()
            || watcher
                .watched
                .iter()
                .any(|(key, existed)| *existed && self.look(key).is_none())
    }
}
