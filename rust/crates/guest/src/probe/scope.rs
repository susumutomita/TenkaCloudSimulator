//! One immutable service table per trusted NIC. A serialized binding is not
//! an authority. Only holders of the same sealed capability share operations.
use super::{
    Deadline, Error, Key, Result,
    operation::{self, Operation, Registry},
    wire,
};
use crate::{probeclock::Clock, qga::Context};
use serde::Serialize;
use std::sync::Arc;
#[cfg(test)]
mod tests;

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct Binding {
    pub owner: [u8; 32],
    pub deployment: [u8; 32],
    pub lease: [u8; 32],
    pub backend_incarnation: [u8; 32],
}
impl Binding {
    pub(super) fn valid(&self) -> bool {
        [
            self.owner,
            self.deployment,
            self.lease,
            self.backend_incarnation,
        ]
        .iter()
        .all(|v| *v != [0; 32])
    }
}
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct Service {
    pub name: String,
    pub port: u16,
    pub path: String,
}
pub fn valid_name(name: &str) -> bool {
    (1..=64).contains(&name.len())
        && name
            .bytes()
            .all(|v| v.is_ascii_alphanumeric() || matches!(v, b'-' | b'_'))
}
impl Service {
    pub(super) fn valid(&self) -> bool {
        valid_name(&self.name) && self.port != 0 && matches!(self.path.as_str(), "/" | "/healthz")
    }
}
#[derive(Debug, Clone)]
pub struct ScopedSnapshot {
    pub binding: Binding,
    pub service: Service,
    pub operation: operation::Snapshot,
}
#[derive(Clone, PartialEq, Eq)]
pub(super) struct Seal {
    binding: Binding,
    services: Vec<Service>,
}
#[derive(Clone)]
pub struct Scope {
    registry: Registry,
    seal: Arc<Seal>,
}

impl Registry {
    pub fn bind(&self, binding: Binding, services: &[Service]) -> Result<Scope> {
        if !binding.valid()
            || !(1..=8).contains(&services.len())
            || services
                .iter()
                .any(|s| !s.valid() || !self.ports.contains(&s.port))
        {
            return Err(Error::Config);
        }
        let mut services = services.to_vec();
        services.sort_by(|a, b| a.name.cmp(&b.name));
        if services.windows(2).any(|pair| pair[0].name == pair[1].name) {
            return Err(Error::Config);
        }
        let requested = Seal { binding, services };
        if self.seal.get().is_none() {
            self.backend.admission()?;
        }
        let seal = self.seal.get_or_init(|| Arc::new(requested.clone()));
        if **seal != requested {
            return Err(Error::Binding);
        }
        Ok(Scope {
            registry: self.clone(),
            seal: seal.clone(),
        })
    }
}

impl Scope {
    pub fn binding(&self) -> Binding {
        self.seal.binding
    }
    pub fn services(&self) -> Vec<Service> {
        self.seal.services.clone()
    }
    pub fn service(&self, name: &str) -> Option<&Service> {
        self.seal.services.iter().find(|s| s.name == name)
    }
    pub fn start(&self, deadline: Option<Deadline>, key: Key, name: &str) -> Result<Operation> {
        self.registry.start_scoped(
            deadline.as_ref().map(|_| Context::default()).as_ref(),
            deadline,
            key,
            self.seal.clone(),
            self.service(name).ok_or(Error::Config)?,
        )
    }
    pub fn start_context(&self, ctx: &Context, key: Key, name: &str) -> Result<Operation> {
        self.registry.start_scoped(
            Some(ctx),
            ctx.deadline().map(|d| Deadline::Monotonic(d.into_std())),
            key,
            self.seal.clone(),
            self.service(name).ok_or(Error::Config)?,
        )
    }
    pub fn snapshot(&self, key: Key) -> Result<Option<ScopedSnapshot>> {
        let Some((name, op)) = self.registry.scoped(key, &self.seal) else {
            return Ok(None);
        };
        let service = self.service(&name).ok_or(Error::Binding)?.clone();
        Ok(Some(ScopedSnapshot {
            binding: self.binding(),
            service,
            operation: op.snapshot(),
        }))
    }
    pub fn wire_snapshot(&self, key: Key) -> Result<Option<wire::Snapshot>> {
        self.snapshot(key)?.map(wire::snapshot).transpose()
    }
    pub fn wire_snapshot_v2(&self, key: Key, clock: &Clock) -> Result<Option<wire::Snapshot>> {
        self.snapshot(key)?
            .map(|v| {
                wire::snapshot_clock(v, 2, clock.domain(), |time| {
                    clock.millis(time.monotonic).map_err(|_| Error::Config)
                })
            })
            .transpose()
    }
}

#[cfg(test)]
#[allow(
    clippy::disallowed_methods,
    reason = "in-memory fixture for V1/V2 command correlation"
)]
pub(crate) fn fixture() -> Scope {
    struct Pending;
    impl operation::Backend for Pending {
        fn now(&self) -> wire::Time {
            wire::Time {
                epoch: std::time::SystemTime::now(),
                monotonic: std::time::Instant::now(),
            }
        }
        fn admission(&self) -> Result<()> {
            Ok(())
        }
        fn dispatch(&self, _: Context, _: operation::Worker) {}
    }
    let slot = |id| {
        let mut key = [0; 32];
        key[0] = id;
        key
    };
    Registry::new(vec![80, 8080], Arc::new(Pending))
        .bind(
            Binding {
                owner: slot(1),
                deployment: slot(2),
                lease: slot(3),
                backend_incarnation: slot(4),
            },
            &[
                Service {
                    name: "web".into(),
                    port: 80,
                    path: "/".into(),
                },
                Service {
                    name: "health".into(),
                    port: 8080,
                    path: "/healthz".into(),
                },
            ],
        )
        .unwrap()
}
