//! Typed host values associated with one session (spec/design/session.md §6.1).

use crate::{EngineError, HostContext, Result, SqlState};
use std::any::Any;
use std::collections::HashMap;
use std::fmt;
use std::hash::{Hash, Hasher};
use std::sync::Arc;

// Keep the allocation alive in both the key and its bindings. The address is used only for
// equality and hashing, never for ordering, persistence or a SQL result.
#[derive(Clone)]
struct KeyId(Arc<()>);

impl PartialEq for KeyId {
    fn eq(&self, other: &Self) -> bool {
        Arc::ptr_eq(&self.0, &other.0)
    }
}

impl Eq for KeyId {}

impl Hash for KeyId {
    fn hash<H: Hasher>(&self, state: &mut H) {
        std::ptr::hash(Arc::as_ptr(&self.0), state);
    }
}

/// A typed key shared by host setup and execution callbacks. Each new key is independent,
/// even if two extensions use the same value type. Cloning a key preserves its identity.
pub struct SessionKey<T> {
    id: KeyId,
    initializer: Option<Arc<dyn Fn() -> T + Send + Sync>>,
}

impl<T> Clone for SessionKey<T> {
    fn clone(&self) -> Self {
        Self {
            id: self.id.clone(),
            initializer: self.initializer.clone(),
        }
    }
}

impl<T: Any + Send + Sync> Default for SessionKey<T> {
    fn default() -> Self {
        Self::new()
    }
}

impl<T: Any + Send + Sync> SessionKey<T> {
    /// A fresh key that reads as absent unless explicitly bound.
    pub fn new() -> Self {
        Self {
            id: KeyId(Arc::new(())),
            initializer: None,
        }
    }

    /// A fresh key with a per-session default. Unless explicitly bound, the first execution
    /// read initializes the value once in that session. The initializer must not reenter jed.
    pub fn with_initializer(init: impl Fn() -> T + Send + Sync + 'static) -> Self {
        Self {
            initializer: Some(Arc::new(init)),
            ..Self::new()
        }
    }

    /// Supply a value for this key when building [`SessionBindings`].
    pub fn bind(&self, value: T) -> SessionBinding {
        SessionBinding {
            id: self.id.clone(),
            value: Arc::new(value),
        }
    }

    /// Read the executing session's value. Only STABLE and VOLATILE execution callbacks can
    /// read bindings (`38004` for IMMUTABLE, `0A000` in prepare hooks and type inputs). A STABLE
    /// callback must keep its results independent of any mutations to the value.
    pub fn get(&self, ctx: &mut HostContext<'_>) -> Result<Option<Arc<T>>> {
        let (store, speculative) = ctx.session_bindings()?;
        if let Some(value) = store.borrow().0.get(&self.id) {
            // Only bind() and this key's initializer can associate a value with this id.
            return Ok(Some(
                value.clone().downcast::<T>().expect("session key type"),
            ));
        }
        let Some(init) = &self.initializer else {
            return Ok(None);
        };
        if speculative {
            return Err(ctx.abandon());
        }
        let value = Arc::new(init());
        store.borrow_mut().0.insert(self.id.clone(), value.clone());
        Ok(Some(value))
    }
}

/// One opaque key/value association from [`SessionKey::bind`].
#[derive(Clone)]
pub struct SessionBinding {
    id: KeyId,
    value: Arc<dyn Any + Send + Sync>,
}

/// The explicit values in [`SessionOptions::bindings`](crate::SessionOptions::bindings).
/// Clones share explicitly supplied values. Every session initializes its own lazy values.
#[derive(Clone, Default)]
pub struct SessionBindings(HashMap<KeyId, Arc<dyn Any + Send + Sync>>);

impl SessionBindings {
    /// Collect values from independent extensions. Duplicate keys fail with `22023`.
    pub fn new(bindings: impl IntoIterator<Item = SessionBinding>) -> Result<Self> {
        let mut values = HashMap::new();
        for binding in bindings {
            if values.insert(binding.id, binding.value).is_some() {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    "duplicate session binding",
                ));
            }
        }
        Ok(Self(values))
    }
}

impl fmt::Debug for SessionBindings {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("SessionBindings")
            .field("len", &self.0.len())
            .finish()
    }
}

impl<T> std::fmt::Debug for SessionKey<T> {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("SessionKey").finish_non_exhaustive()
    }
}

impl std::fmt::Debug for SessionBinding {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("SessionBinding").finish_non_exhaustive()
    }
}
