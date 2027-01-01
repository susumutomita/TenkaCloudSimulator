//! One in-process coordinator for a trusted provider incarnation. A journal
//! record describes a cleanup obligation and can never recreate a live permit.
mod capture;
pub(super) use capture::descriptor;
mod journal;
#[cfg(test)]
mod tests;
pub use capture::{Captured, Issued, Window};
pub use journal::Status;

use super::lease::{
    self, Error, Lease, Owner, Result, State, Store,
    attachment::{self as saved, Issuance, Record},
};
use std::{
    collections::HashMap,
    sync::{Arc, Mutex},
};
use tenka_sim_guest::{
    lease::Backend,
    probe::{
        self,
        attachment::{
            self, Attachment, Descriptor, Exchange, Opened, Persistent, PersistentResource,
        },
        outcome::Outcome,
        owned::{self, Session},
        scope::Scope,
    },
    qga::Context,
};
use time::OffsetDateTime;
use tokio::time::Instant;

type Live<R, T> = Attachment<Captured<R>, T>;
struct Progress<R: Issued, T: Persistent> {
    sealed: bool,
    constructing: bool,
    owner: Option<Arc<Session<Captured<R>>>>,
    attachment: Option<Arc<Live<R, T>>>,
    scope: Option<Scope>,
}
struct Entry<R: Issued, T: Persistent> {
    record: Record,
    raw: String,
    progress: Mutex<Progress<R, T>>,
    journal: Mutex<()>,
}
impl<R: Issued, T: Persistent> saved::Permit for Entry<R, T> {
    fn raw(&self) -> &str {
        &self.raw
    }
    fn sealed(&self) -> bool {
        self.progress.lock().is_ok_and(|s| s.sealed)
    }
}
pub struct Receipt<R: Issued, T: Persistent>(Arc<Entry<R, T>>);
impl<R: Issued, T: Persistent> Clone for Receipt<R, T> {
    fn clone(&self) -> Self {
        Self(self.0.clone())
    }
}
impl<R: Issued, T: Persistent> Receipt<R, T> {
    pub fn scope(&self) -> Option<Scope> {
        self.0.progress.lock().unwrap().scope.clone()
    }
    /// (resource consumed, passive service transferred, still constructing)
    pub fn ownership(&self) -> (bool, bool, bool) {
        let s = self.0.progress.lock().unwrap();
        (
            s.owner.is_some(),
            s.attachment
                .as_ref()
                .is_some_and(|h| h.service_transferred()),
            s.constructing,
        )
    }
    pub async fn dial(
        &self,
        ctx: &Context,
        port: u16,
        opened: Option<Opened<'_>>,
    ) -> Result<<T::Probe as Exchange>::Stream> {
        let attachment = {
            let s = self.0.progress.lock().unwrap();
            if s.scope.is_none() || s.sealed {
                return Err(Error::pending());
            }
            s.attachment.clone().ok_or_else(Error::pending)?
        };
        attachment
            .dial(ctx, port, opened)
            .await
            .map_err(Error::cause)
    }
}

/// Once reserved, even a failed construction has a receipt. The two errors
/// describe distinct obligations, either of which may need reconciliation.
pub struct AttachError<R: Issued, T: Persistent> {
    pub receipt: Option<Receipt<R, T>>,
    pub error: Error,
    pub seal_error: Option<Error>,
}
impl<R: Issued, T: Persistent> From<Error> for AttachError<R, T> {
    fn from(error: Error) -> Self {
        Self {
            receipt: None,
            error,
            seal_error: None,
        }
    }
}

type Close = Arc<dyn Fn() -> Result<()> + Send + Sync>;
pub struct Coordinator<B: Backend, R: Issued, T: Persistent> {
    store: Arc<Store<B>>,
    supervisor: String,
    entries: Mutex<HashMap<Owner, Arc<Entry<R, T>>>>,
    launches: Mutex<HashMap<Owner, Close>>,
}

impl<B: Backend, R: Issued, T: Persistent> Coordinator<B, R, T> {
    pub fn new(store: Arc<Store<B>>, supervisor: String) -> Result<Self> {
        if !lease::hex(&supervisor) {
            return Err(Error::invalid());
        }
        store
            .db
            .lock()
            .map_err(|_| Error::invalid())?
            .execute_batch(include_str!(
                "../../../../generated/schema/source-aws_ec2_guest_attachments.sql"
            ))?;
        Ok(Self {
            store,
            supervisor,
            entries: Mutex::default(),
            launches: Mutex::default(),
        })
    }

    pub fn retain_vm(&self, owner: &Owner, close: Close) -> Result<()> {
        let mut launches = self.launches.lock().unwrap();
        if !owner.valid() || launches.len() >= lease::LIMIT || launches.contains_key(owner) {
            return Err(Error::pending());
        }
        launches.insert(owner.clone(), close);
        Ok(())
    }

    fn owns(&self, r: &Receipt<R, T>) -> bool {
        self.entries
            .lock()
            .unwrap()
            .get(&r.0.record.issuance.lease.owner)
            .is_some_and(|e| Arc::ptr_eq(e, &r.0))
    }

    pub fn attach(
        &self,
        admission: &Context,
        lifetime: &Context,
        expected: &Lease,
        resource: Arc<R>,
        window: Window,
        make: impl FnOnce(Arc<Session<Captured<R>>>, &Descriptor, Instant) -> probe::Result<Arc<T>>,
    ) -> std::result::Result<Receipt<R, T>, AttachError<R, T>> {
        if !expected.valid() || expected.state != State::Held {
            return Err(Error::invalid().into());
        }
        admission.check().map_err(Error::cause)?;
        let until = window.expiry(lifetime)?;
        let issuance = resource.issuance();
        let descriptor = resource.persistent_descriptor();
        if issuance.lease != *expected
            || issuance.backend_incarnation == [0; 32]
            || issuance.backend_incarnation != descriptor.binding.backend_incarnation
            || !lease::hex(&issuance.policy_generation)
        {
            return Err(Error::invalid().into());
        }
        let record = window.record(issuance, &descriptor, self.supervisor.clone())?;
        let raw = lease::canonical(&record)?;
        if raw.len() > 32768 {
            return Err(Error::invalid().into());
        }
        let e = Arc::new(Entry {
            record,
            raw,
            journal: Mutex::new(()),
            progress: Mutex::new(Progress {
                sealed: false,
                constructing: true,
                owner: None,
                attachment: None,
                scope: None,
            }),
        });
        {
            let mut entries = self.entries.lock().unwrap();
            if entries.len() >= lease::LIMIT || entries.contains_key(&expected.owner) {
                return Err(Error::pending().into());
            }
            entries.insert(expected.owner.clone(), e.clone());
        }
        let receipt = Receipt(e.clone());
        let prepared = {
            let _journal = e.journal.lock().unwrap();
            self.prepare(admission, &e)
        };
        if let Err(error) = prepared {
            let mut s = e.progress.lock().unwrap();
            s.sealed = true;
            s.constructing = false;
            return Err(AttachError {
                receipt: Some(receipt),
                error: Error::pending_with(error),
                seal_error: None,
            });
        }

        let fail = |ctx: &Context, error: Error| {
            e.progress.lock().unwrap().constructing = false;
            let seal_error = self.seal(ctx, &receipt).err();
            AttachError {
                receipt: Some(receipt.clone()),
                error,
                seal_error,
            }
        };
        if e.progress.lock().unwrap().sealed || admission.is_cancelled() {
            let err = admission
                .check()
                .err()
                .map_or_else(Error::pending, Error::pending_with);
            return Err(fail(&Context::default(), err));
        }
        let captured = Arc::new(Captured::new(resource, descriptor));
        let owner = attachment::new_session(lifetime, captured)
            .map_err(|error| fail(admission, Error::cause(error)))?;
        let sealed = {
            let mut s = e.progress.lock().unwrap();
            s.owner = Some(owner.clone());
            s.sealed
        };
        if sealed || admission.is_cancelled() {
            owner.revoke();
            return Err(fail(admission, Error::pending()));
        }
        let (handle, err) = match Attachment::attach(owner, admission, until, make) {
            Ok(h) => (Some(h), None),
            Err((h, err)) => (h, Some(err)),
        };
        {
            let mut s = e.progress.lock().unwrap();
            s.attachment = handle.map(Arc::new);
            s.constructing = false;
        }
        if let Some(err) = err {
            return Err(fail(admission, Error::cause(err)));
        }
        self.publish(admission, &e)
            .map_err(|err| fail(admission, err))?;
        Ok(receipt)
    }

    pub fn seal(&self, ctx: &Context, receipt: &Receipt<R, T>) -> Result<()> {
        if !self.owns(receipt) {
            return Err(Error::invalid());
        }
        let e = &receipt.0;
        let owner = {
            let mut s = e.progress.lock().unwrap();
            s.sealed = true;
            s.owner.clone()
        };
        if let Some(o) = owner {
            o.revoke();
        }
        let _journal = e.journal.lock().unwrap();
        self.seal_record(ctx, e)
    }

    /// Waits for the end of the attachment, whatever its records say. False
    /// if it had not begun.
    pub async fn drained(&self, ctx: &Context, receipt: &Receipt<R, T>) -> Result<bool> {
        if !self.owns(receipt) {
            return Err(Error::invalid());
        }
        let e = &receipt.0;
        let (owner, handle) = {
            let s = e.progress.lock().unwrap();
            if !s.sealed || s.constructing {
                return Err(Error::pending());
            }
            (s.owner.clone(), s.attachment.clone())
        };
        let Some(owner) = owner else {
            return Ok(false);
        };
        if let Some(h) = handle {
            h.close(ctx).await.map_err(Error::pending_with)?;
        } else {
            owner
                .wait(ctx)
                .await
                .map_err(|err| capture::cleanup_error(err, owner.close_result()))?;
        }
        Ok(true)
    }

    pub async fn observe_cleanup(&self, ctx: &Context, receipt: &Receipt<R, T>) -> Result<()> {
        if !self.drained(ctx, receipt).await? {
            return Err(Error::pending());
        }
        let e = &receipt.0;
        let _journal = e.journal.lock().unwrap();
        if self.get(ctx, &e.record.issuance.lease.owner)?.state == "locally_drained" {
            return Ok(());
        }
        self.transition(ctx, e, "seal_pending", "locally_drained")
    }

    pub async fn advance(&self, ctx: &Context, expected: &Lease) -> Result<Lease>
    where
        B::Error: 'static,
    {
        let e = self.entries.lock().unwrap().get(&expected.owner).cloned();
        let close = self.launches.lock().unwrap().get(&expected.owner).cloned();
        if let Some(close) = close {
            close().map_err(|e| e.with(expected))?
        }
        let Some(entry) = e else {
            return self.store.advance(ctx, expected).await;
        };
        let prior = &entry.record.issuance.lease;
        if prior.owner != expected.owner
            || prior.intent.lease != expected.intent.lease
            || prior.intent.fence != expected.intent.fence
        {
            return Err(Error::invalid().with(expected));
        }
        self.seal(ctx, &Receipt(entry.clone()))
            .map_err(|e| e.with(expected))?;
        self.store
            .advance_attachment(ctx, expected, Some(entry.as_ref()))
            .await
    }
}
