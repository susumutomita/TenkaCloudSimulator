//! Durable provider obligations. Only the first committed transition can
//! dispatch. An uncertain acknowledgement never permits a retry.
pub mod attachment;
mod database;
mod error;
#[cfg(test)]
mod tests;

pub(super) use database::canonical;
pub(crate) use database::read;
use database::write;
pub use error::{Error, Result};
use rusqlite::{Connection, Transaction};
use serde::{Deserialize, Serialize};
use std::{
    sync::{Arc, Mutex},
    time::Duration,
};
use tenka_sim_guest::{
    lease::{Action, Backend, Disposition, Intent, State as Observed},
    qga::Context,
};
use tenka_sim_rules::roles;
use tokio::time::Instant;

pub(super) const ACCOUNT: &str = "000000000000";
pub(super) const LIMIT: usize = 1024;
pub type Database = Arc<Mutex<Connection>>;

pub(super) fn name(s: &str) -> bool {
    (1..=256).contains(&s.len())
        && s.bytes()
            .all(|b| b.is_ascii_alphanumeric() || b":_./-".contains(&b))
}
pub(super) fn hex(s: &str) -> bool {
    s.len() == 64 && s.bytes().all(|b| matches!(b,b'a'..=b'f'|b'0'..=b'9'))
}

#[derive(Debug, Clone, Default, Hash, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct Owner {
    pub account: String,
    pub region: String,
    pub instance: String,
    pub deployment: String,
    pub profile_name: String,
    #[serde(rename = "ProfileID")]
    pub profile_id: String,
}
impl Owner {
    pub fn valid(&self) -> bool {
        self.account == ACCOUNT
            && name(&self.region)
            && name(&self.instance)
            && name(&self.deployment)
            && (self.profile_name.is_empty() && self.profile_id.is_empty()
                || roles::inline_name(&self.profile_name)
                    && roles::generation(&self.profile_id, "AIPA"))
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum State {
    AcquirePending,
    Rejected,
    Held,
    ContainPending,
    Contained,
    ReleasePending,
    Released,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct Lease {
    pub owner: Owner,
    pub intent: Intent,
    pub state: State,
}
impl Lease {
    pub fn valid(&self) -> bool {
        let (action, op, empty) = match self.state {
            State::AcquirePending | State::Rejected => (Action::Acquire, 1, true),
            State::Held => (Action::Acquire, 1, false),
            State::ContainPending | State::Contained => (Action::Contain, 2, false),
            State::ReleasePending | State::Released => (Action::Release, 3, false),
        };
        self.owner.valid()
            && hex(&self.intent.fence)
            && self.intent.operation == op
            && self.intent.action == action
            && self.intent.lease.len() <= 256
            && self.intent.lease.is_empty() == empty
    }
    fn next(&self) -> Result<Self> {
        let mut next = self.clone();
        (next.state, next.intent.action) = match self.state {
            State::Held => (State::ContainPending, Action::Contain),
            State::Contained => (State::ReleasePending, Action::Release),
            _ => return Err(Error::invalid()),
        };
        next.intent.operation += 1;
        Ok(next)
    }
}

// The 30-second budget bounds each backend operation, never storage. A
// backend must observe cancellation and never redo work after uncertainty.
struct Call(Context);
impl Call {
    fn new(parent: &Context) -> Self {
        Self(parent.child(Instant::now() + Duration::from_secs(30)))
    }
}
impl Drop for Call {
    fn drop(&mut self) {
        self.0.cancel()
    }
}

pub struct Store<B: Backend> {
    pub(super) db: Database,
    backend: Arc<B>,
}

impl<B: Backend> Store<B>
where
    B::Error: 'static,
{
    pub async fn acquire(
        &self,
        ctx: &Context,
        owner: &Owner,
        token: impl FnOnce() -> Result<[u8; 32]>,
    ) -> Result<Lease> {
        use std::fmt::Write;
        if !owner.valid() {
            return Err(Error::invalid());
        }
        let mut fence = String::with_capacity(64);
        for b in token()? {
            write!(fence, "{b:02x}").expect("writing into String");
        }
        let pending = Lease {
            owner: owner.clone(),
            intent: Intent {
                fence,
                operation: 1,
                action: Action::Acquire,
                lease: String::new(),
            },
            state: State::AcquirePending,
        };
        self.transaction(ctx, |tx| {
            if !owner.profile_name.is_empty() {
                let (name, id) = crate::roles::guest_profile(tx, &owner.profile_name)?
                    .ok_or_else(Error::missing_profile)?;
                if name != owner.profile_name || id != owner.profile_id {
                    return Err(Error::invalid());
                }
            }
            write(tx, &pending, None)
        })
        .map_err(|e| e.with(&pending))?;
        self.dispatch(ctx, pending).await
    }

    pub async fn advance(&self, ctx: &Context, expected: &Lease) -> Result<Lease> {
        self.advance_attachment(ctx, expected, None).await
    }
    pub(super) async fn advance_attachment(
        &self,
        ctx: &Context,
        expected: &Lease,
        permit: Option<&dyn attachment::Permit>,
    ) -> Result<Lease> {
        if !expected.valid() {
            return Err(Error::invalid());
        }
        let pending = self
            .transaction(ctx, |tx| {
                let raw = database::compare(tx, expected)?;
                attachment::guard(tx, expected, permit)?;
                let next = expected.next()?;
                write(tx, &next, Some(&raw))?;
                Ok(next)
            })
            .map_err(|e| e.with(expected))?;
        self.dispatch(ctx, pending).await
    }
    async fn dispatch(&self, ctx: &Context, pending: Lease) -> Result<Lease> {
        let call = Call::new(ctx);
        let (decision, err) = self.backend.dispatch(&call.0, pending.intent.clone()).await;
        if let Some(e) = err {
            return Err(Error::cause(e).uncertain(&pending));
        }
        match decision {
            Disposition::Accepted => Ok(pending),
            Disposition::Rejected if pending.state == State::AcquirePending => {
                let mut rejected = pending.clone();
                rejected.state = State::Rejected;
                self.replace(ctx, &pending, rejected)
                    .map_err(|e| e.uncertain(&pending))
            }
            _ => Err(Error::unknown(&pending)),
        }
    }

    /// Only a fresh, exactly correlated backend observation can move a
    /// pending record. The compare-and-swap rechecks it after the await.
    pub async fn reconcile(&self, ctx: &Context, expected: &Lease) -> Result<Lease> {
        self.observe_current(ctx, expected)
            .await
            .map_err(|e| e.with(expected))
    }
    async fn observe_current(&self, ctx: &Context, expected: &Lease) -> Result<Lease> {
        if self.get(ctx, &expected.owner)? != *expected {
            return Err(Error::invalid());
        }
        let (required, state) = match expected.state {
            State::AcquirePending => (Observed::Acquired, State::Held),
            State::ContainPending => (Observed::Contained, State::Contained),
            State::ReleasePending => (Observed::Released, State::Released),
            _ => return Err(Error::invalid()),
        };
        let call = Call::new(ctx);
        let obs = self
            .backend
            .observe(&call.0, expected.intent.clone())
            .await
            .map_err(Error::cause)?;
        if obs.intent != expected.intent
            || obs.state != required
            || obs.lease.is_empty()
            || obs.lease.len() > 256
            || (state != State::Held && obs.lease != expected.intent.lease)
        {
            return Err(Error::invalid());
        }
        let mut next = expected.clone();
        next.state = state;
        next.intent.lease = obs.lease;
        self.replace(ctx, expected, next)
    }
}
