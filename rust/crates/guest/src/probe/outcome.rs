//! Ownership decisions for a synchronous local frame commit. A borrowed
//! callback cannot outlive the transaction or be concurrently invoked. Its
//! single-use producer and completion proof are private to the call.
use super::Error;
use std::sync::Arc;

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum Kind {
    LocalInjection,
    Inbound,
    Outbound,
    Observation,
}

/// Trusted admission checks. The provider sees only the callback.
pub trait Gate {
    fn owner(&self) -> Result<(), Error>;
    fn child(&self) -> Result<(), Error>;
    fn shared(&self) -> Result<(), Error>;
    fn revoke(&self);
}

#[derive(Clone, Debug)]
pub struct Failure(Arc<Vec<Error>>);
impl Failure {
    pub fn new(cause: Error) -> Self {
        Self(Arc::new(vec![cause]))
    }
    pub fn contains(&self, cause: Error) -> bool {
        self.0.contains(&cause)
    }
    pub fn causes(&self) -> &[Error] {
        self.0.as_slice()
    }
}

pub type Outcome = Result<(), Failure>;

fn finish(causes: Vec<Error>) -> Outcome {
    if causes.is_empty() {
        Ok(())
    } else {
        Err(Failure(Arc::new(causes)))
    }
}

struct Guard<'a, G: Gate>(&'a G, bool);
impl<G: Gate> Drop for Guard<'_, G> {
    fn drop(&mut self) {
        if self.1 {
            self.0.revoke();
        }
    }
}
impl<G: Gate> Guard<'_, G> {
    fn disarm(&mut self) {
        self.1 = false;
    }
}

fn current(gate: &impl Gate, errors: &mut Vec<Error>) {
    errors.extend(gate.owner().err());
    errors.extend(gate.child().err());
}

fn produce(gate: &impl Gate, apply: impl FnOnce() -> Result<(), Error>) -> (Outcome, bool) {
    let mut causes = Vec::new();
    current(gate, &mut causes);
    if !causes.is_empty() {
        return (finish(causes), true);
    }
    let shared = gate.shared();
    let child = gate.child();
    if shared.is_err() || child.is_err() {
        causes.extend(shared.err());
        causes.extend(child.err());
        current(gate, &mut causes);
        return (finish(causes), shared.is_ok() && child.is_err());
    }
    let raw = apply();
    let shared = gate.shared();
    causes.extend(raw.err());
    causes.extend(shared.err());
    causes.extend(gate.child().err());
    current(gate, &mut causes);
    (finish(causes), raw.is_ok() && shared.is_ok())
}

/// The trusted caller selects the acceptance kind. Only a cancelled child
/// of a healthy shared owner can keep ownership after local injection.
/// The provider must return the very same callback failure, not a copy
/// constructed from its error codes.
pub fn transaction(
    gate: &impl Gate,
    kind: Kind,
    provider: impl FnOnce(&mut dyn FnMut() -> Outcome) -> Outcome,
    apply: impl FnOnce() -> Result<(), Error>,
) -> Outcome {
    finish(
        [gate.shared().err(), gate.child().err()]
            .into_iter()
            .flatten()
            .collect(),
    )?;
    let mut guard = Guard(gate, true);
    let mut producer = Some(apply);
    let mut invalid = false;
    let mut receipt = None;
    let returned = provider(&mut || {
        let Some(apply) = producer.take() else {
            invalid = true;
            gate.revoke();
            return Err(Failure::new(Error::OwnedSession));
        };
        let (outcome, eligible) = produce(gate, apply);
        receipt = Some((outcome.clone(), eligible));
        outcome
    });
    let mut causes = Vec::new();
    if let Err(err) = &returned {
        causes.extend_from_slice(err.causes());
    }
    if let Some((Err(err), _)) = &receipt {
        causes.extend_from_slice(err.causes());
    }
    current(gate, &mut causes);
    if invalid || receipt.is_none() && (returned.is_ok() || producer.is_none()) {
        return Err(Failure::new(Error::OwnedSession));
    }
    guard.disarm();
    if let Some((callback, eligible)) = receipt {
        let exact = match (&callback, &returned) {
            (Ok(()), Ok(())) => true,
            (Err(a), Err(b)) => Arc::ptr_eq(&a.0, &b.0),
            _ => false,
        };
        let local = kind == Kind::LocalInjection
            && eligible
            && exact
            && gate.shared().is_ok()
            && matches!(gate.child(), Err(Error::Cancelled | Error::Deadline))
            && gate.owner().is_ok();
        if !causes.is_empty() && !local {
            gate.revoke();
        }
    }
    finish(causes)
}

#[cfg(test)]
mod tests;
