//! Versioned host diagnostics for a single root SELECT (spec/design/plan-replay.md).
//! Requests identify choices from the planner's existing inventories. They never
//! carry bounds, expressions, estimates or executor state.

use super::*;
use optimize::{physical_rel_ordinal, scan_bound_identity};

const MAX_SOURCES: usize = 64;
const MAX_BYTES: usize = 16384;

pub(crate) fn unsupported_plan_request() -> EngineError {
    EngineError::new(
        SqlState::FeatureNotSupported,
        "plan replay requires a supported base-table SELECT",
    )
}

pub(super) fn unavailable_plan_step(position: usize) -> EngineError {
    EngineError::new(
        SqlState::InvalidParameterValue,
        format!("plan request unavailable at step {}", position + 1),
    )
}

fn invalid_request() -> EngineError {
    EngineError::new(SqlState::InvalidParameterValue, "invalid plan request")
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub(super) enum PlanMethod {
    Scan,
    Reverse,
    Nested,
    Hash,
    Inl,
    Probe(Option<usize>),
}

impl PlanMethod {
    pub(super) fn scan(reverse: bool, index: Option<&IndexOrder>) -> Self {
        if reverse || index.is_some_and(|order| order.reverse) {
            Self::Reverse
        } else {
            Self::Scan
        }
    }
}

impl std::fmt::Display for PlanMethod {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Scan => f.write_str("scan"),
            Self::Reverse => f.write_str("reverse"),
            Self::Nested => f.write_str("nested"),
            Self::Hash => f.write_str("hash"),
            Self::Inl => f.write_str("inl"),
            Self::Probe(None) => f.write_str("inl@where"),
            Self::Probe(Some(i)) => write!(f, "inl@{}", i + 1),
        }
    }
}

pub(crate) struct PlanStep {
    pub(super) ordinal: usize,
    method: Option<PlanMethod>,
    access: Option<ScanCandidateIdentity>,
}

impl PlanStep {
    pub(super) fn accepts(
        &self,
        ordinal: usize,
        method: PlanMethod,
        access: &ScanCandidateIdentity,
    ) -> bool {
        self.ordinal == ordinal
            && self.method.is_none_or(|m| {
                m == method || m == PlanMethod::Inl && matches!(method, PlanMethod::Probe(_))
            })
            && self.access.as_ref().is_none_or(|id| id == access)
    }
}

// Convert canonical positive ASCII ordinals to internal zero-based indices.
fn ordinal(s: &str, max: usize) -> Result<usize> {
    if s.starts_with('0') || !s.as_bytes().iter().all(u8::is_ascii_digit) {
        return Err(invalid_request());
    }
    s.parse::<usize>()
        .ok()
        .filter(|&n| (1..=max).contains(&n))
        .map(|n| n - 1)
        .ok_or_else(invalid_request)
}

fn parse_access(s: &str) -> Result<Option<ScanCandidateIdentity>> {
    let (kind, name) = match s {
        "*" => return Ok(None),
        "full" => (ScanCandidateKind::Full, ""),
        "pk" => (ScanCandidateKind::Pk, ""),
        "pk_interval" => (ScanCandidateKind::PkInterval, ""),
        _ => {
            let (kind, name) = s.split_once(':').ok_or_else(invalid_request)?;
            if name.is_empty() || name.contains('\0') {
                return Err(invalid_request());
            }
            let kind = match kind {
                "btree" => ScanCandidateKind::Btree,
                "gin" => ScanCandidateKind::Gin,
                "gist" => ScanCandidateKind::Gist,
                "index_interval" => ScanCandidateKind::IndexInterval,
                _ => return Err(invalid_request()),
            };
            (kind, name)
        }
    };
    Ok(Some(ScanCandidateIdentity {
        kind,
        index_name: name.into(),
    }))
}

pub(crate) fn parse_plan_request(request: &[impl AsRef<str>]) -> Result<Box<[PlanStep]>> {
    if !(2..=MAX_SOURCES + 1).contains(&request.len()) || request[0].as_ref() != "v1" {
        return Err(invalid_request());
    }
    let mut available = MAX_BYTES - "v1".len();
    let mut seen = [false; MAX_SOURCES];
    let mut steps = Vec::with_capacity(request.len() - 1);
    for item in &request[1..] {
        let item = item.as_ref();
        available = available
            .checked_sub(item.len())
            .ok_or_else(invalid_request)?;
        let (source, rest) = item.split_once(' ').ok_or_else(invalid_request)?;
        let (method, access) = rest.split_once(' ').ok_or_else(invalid_request)?;
        let source = ordinal(source, MAX_SOURCES)?;
        if std::mem::replace(&mut seen[source], true) {
            return Err(invalid_request());
        }
        let method = match method {
            "*" => None,
            "scan" => Some(PlanMethod::Scan),
            "reverse" => Some(PlanMethod::Reverse),
            "nested" => Some(PlanMethod::Nested),
            "hash" => Some(PlanMethod::Hash),
            "inl" => Some(PlanMethod::Inl),
            "inl@where" => Some(PlanMethod::Probe(None)),
            _ => {
                let index = method.strip_prefix("inl@").ok_or_else(invalid_request)?;
                Some(PlanMethod::Probe(Some(ordinal(index, MAX_SOURCES - 1)?)))
            }
        };
        steps.push(PlanStep {
            ordinal: source,
            method,
            access: parse_access(access)?,
        });
    }
    Ok(steps.into_boxed_slice())
}

impl SelectPlan {
    pub(super) fn replay_supported(&self) -> bool {
        (1..=MAX_SOURCES).contains(&self.rels.len())
            && self.joins.len() + 1 == self.rels.len()
            && self
                .rels
                .iter()
                .all(|r| !r.lateral && r.srf.is_none() && r.cte.is_none() && r.derived.is_none())
            && self
                .joins
                .iter()
                .all(|j| matches!(j.kind, JoinKind::Inner | JoinKind::Cross))
            && self.phys.nearest.is_none()
            && !matches!(self.phys.rel_bounds.first(), Some(Some(ScanBound::Index(b))) if b.endpoint.is_some())
    }

    fn plan_choice(&self, position: usize) -> (usize, PlanMethod, ScanCandidateIdentity) {
        let source = physical_rel_ordinal(self, position);
        let phys = &self.phys;
        let step = position.checked_sub(1).and_then(|i| phys.join_steps.get(i));
        let inl = phys.rel_inl_bounds[source].as_ref();
        let bound = inl.or(phys.rel_bounds[source].as_ref());
        let method = if position == 0 {
            PlanMethod::scan(phys.pk_reverse, phys.index_order.as_ref())
        } else if inl.is_some() {
            step.map_or(PlanMethod::Inl, |s| PlanMethod::Probe(s.inl_on))
        } else if phys.hash_join.is_some() || step.is_some_and(|s| s.hash_join.is_some()) {
            PlanMethod::Hash
        } else {
            PlanMethod::Nested
        };
        let id = match (bound, &phys.index_order) {
            (None, Some(order)) => ScanCandidateIdentity {
                kind: ScanCandidateKind::Btree,
                index_name: order.name_key.clone(),
            },
            _ => scan_bound_identity(bound),
        };
        (source, method, id)
    }

    pub(super) fn plan_choices(&self) -> Vec<String> {
        if !self.replay_supported() {
            return Vec::new();
        }
        let mut choices = Vec::with_capacity(self.rels.len() + 1);
        choices.push("v1".to_string());
        let mut bytes = "v1".len();
        for position in 0..self.rels.len() {
            let (source, method, access) = self.plan_choice(position);
            let step = format!("{} {method} {access}", source + 1);
            bytes += step.len();
            if bytes > MAX_BYTES {
                return Vec::new();
            }
            choices.push(step);
        }
        choices
    }

    pub(super) fn verify_plan_request(&self, request: &[PlanStep]) -> Result<()> {
        if !self.replay_supported() {
            return Err(unsupported_plan_request());
        }
        for (position, step) in request.iter().enumerate() {
            if position >= self.rels.len() {
                return Err(unavailable_plan_step(position));
            }
            let (source, method, access) = self.plan_choice(position);
            if !step.accepts(source, method, &access) {
                return Err(unavailable_plan_step(position));
            }
        }
        Ok(())
    }
}
