//! Validation at the boundary between host settings and engine counters.
use crate::{Error, Result, SqlState};
use std::time::Duration;

/// A size or count limit. Explicit limits must be positive and fit the setting.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum Limit {
    /// Use the setting's documented default, including inherited work memory.
    #[default]
    Default,
    /// Bound the resource by this many units.
    At(u64),
    /// Disable the ceiling. Scalar allocation must always have a finite limit.
    Unlimited,
}

fn invalid(name: &str) -> Error {
    Error::new(SqlState::InvalidParameterValue, format!("invalid {name}"))
}

impl Limit {
    pub(crate) fn count(self, name: &str, default: usize) -> Result<usize> {
        match self {
            Self::Default => Ok(default),
            Self::Unlimited => Ok(0),
            Self::At(0) => Err(invalid(name)),
            Self::At(n) => usize::try_from(n).map_err(|_| invalid(name)),
        }
    }

    pub(crate) fn budget(self, name: &str) -> Result<i64> {
        match self {
            Self::Default | Self::Unlimited => Ok(0),
            Self::At(0) => Err(invalid(name)),
            Self::At(n) => i64::try_from(n).map_err(|_| invalid(name)),
        }
    }

    pub(crate) fn scalar(self) -> Result<i64> {
        match self {
            Self::Default => Ok(crate::costs::DEFAULT_SCALAR_BYTES),
            Self::Unlimited => Err(invalid("max_scalar_bytes")),
            _ => self.budget("max_scalar_bytes"),
        }
    }

    pub(crate) fn effective(n: u64) -> Self {
        if n == 0 { Self::Unlimited } else { Self::At(n) }
    }
}

// Deadlines use milliseconds internally. Round a positive fraction up so
// it never turns into the engine's zero sentinel.
pub(crate) fn millis(d: Duration) -> Result<u64> {
    let ms = d.as_nanos().div_ceil(1_000_000);
    if ms > i64::MAX as u128 / 1000 {
        return Err(invalid("duration"));
    }
    Ok(ms as u64)
}
pub(crate) fn optional_ms(d: Option<Duration>) -> Result<u64> {
    match d {
        None => Ok(0),
        Some(Duration::ZERO) => Err(invalid("zero duration")),
        Some(d) => millis(d),
    }
}
