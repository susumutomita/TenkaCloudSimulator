use super::*;
use std::time::Duration;
use time::format_description::well_known::Rfc3339;

/// Provider issuance and the transport must be the same exclusive resource.
pub trait Issued: PersistentResource {
    fn issuance(&self) -> Issuance;
}
pub struct Captured<R> {
    resource: Arc<R>,
    descriptor: Descriptor,
}
impl<R> Captured<R> {
    pub(super) fn new(resource: Arc<R>, descriptor: Descriptor) -> Self {
        Self {
            resource,
            descriptor,
        }
    }
}
impl<R: Issued> PersistentResource for Captured<R> {
    fn persistent_descriptor(&self) -> Descriptor {
        self.descriptor.clone()
    }
}
impl<R: Issued> owned::Resource for Captured<R> {
    fn admit_exchange(
        &self,
        ctx: &Context,
        client: u16,
        port: u16,
    ) -> probe::Result<owned::Permit> {
        self.resource.admit_exchange(ctx, client, port)
    }
    fn transact(
        &self,
        ctx: &Context,
        a: owned::Acceptance<'_>,
        apply: &mut dyn FnMut() -> Outcome,
    ) -> Outcome {
        self.resource.transact(ctx, a, apply)
    }
    async fn read(&self, buf: &mut [u8]) -> probe::Result<usize> {
        self.resource.read(buf).await
    }
    async fn writable(&self) -> probe::Result<()> {
        self.resource.writable().await
    }
    fn deliver(&self, packet: &[u8]) -> probe::Result<bool> {
        self.resource.deliver(packet)
    }
    async fn close(&self) -> probe::Result<()> {
        self.resource.close().await
    }
}

/// The issuer supplies the wall timestamps paired with the live lifetime.
/// Only their difference is applied to the original monotonic deadline.
#[derive(Clone, Copy)]
pub struct Window {
    pub deadline: OffsetDateTime,
    pub original_lifetime: OffsetDateTime,
}
impl Window {
    pub(super) fn expiry(&self, lifetime: &Context) -> Result<Instant> {
        let original = lifetime
            .deadline()
            .filter(|d| *d > Instant::now())
            .ok_or_else(Error::invalid)?;
        let before = Duration::try_from(self.original_lifetime - self.deadline)
            .map_err(|_| Error::invalid())?;
        if [self.deadline, self.original_lifetime]
            .into_iter()
            .any(|t| t.unix_timestamp_nanos() == -62_135_596_800_000_000_000)
        {
            return Err(Error::invalid());
        }
        original.checked_sub(before).ok_or_else(Error::invalid)
    }
    pub(super) fn record(
        &self,
        issuance: Issuance,
        d: &Descriptor,
        supervisor: String,
    ) -> Result<Record> {
        let descriptor = super::descriptor(d)?;
        Ok(Record {
            issuance,
            descriptor,
            supervisor,
            deadline: self.deadline.format(&Rfc3339).map_err(Error::cause)?,
            original_lifetime: self
                .original_lifetime
                .format(&Rfc3339)
                .map_err(Error::cause)?,
        })
    }
}

// An interrupted waiter must not report a close that completed afterwards.
pub(super) fn cleanup_error(wait: probe::Error, receipt: Option<probe::Result<()>>) -> Error {
    #[derive(Debug)]
    struct UncertainClose(probe::Error);
    impl std::fmt::Display for UncertainClose {
        fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
            write!(f, "{}\n{}", probe::Error::DrainUncertain, self.0)
        }
    }
    impl std::error::Error for UncertainClose {
        fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
            Some(&self.0)
        }
    }
    match (wait, receipt) {
        (probe::Error::DrainUncertain, Some(Err(cause))) => {
            Error::pending_with(UncertainClose(cause))
        }
        _ => Error::pending_with(wait),
    }
}

pub(in crate::ec2) fn descriptor(d: &Descriptor) -> Result<saved::Descriptor> {
    let n = &d.config.nic;
    let p = &d.passive;
    let b = &d.binding;
    let descriptor = saved::Descriptor {
        config: saved::Config {
            nic: saved::Nic {
                local_ip: n.local_ip.to_string(),
                peer_ip: n.peer_ip.to_string(),
                local_mac: n.local_mac,
                peer_mac: n.peer_mac,
                service_ports: Some(n.service_ports.clone()),
            },
            paths: Some(d.config.paths.clone()),
            evidence_limit: d
                .config
                .evidence_limit
                .try_into()
                .map_err(|_| Error::invalid())?,
        },
        binding: saved::Binding {
            owner: b.owner,
            deployment: b.deployment,
            lease: b.lease,
            backend_incarnation: b.backend_incarnation,
        },
        services: Some(
            d.services
                .iter()
                .map(|s| saved::Service {
                    name: s.name.clone(),
                    port: s.port,
                    path: s.path.clone(),
                })
                .collect(),
        ),
        passive: saved::Route {
            local_ip: p.local_ip.to_string(),
            peer_ip: p.peer_ip.to_string(),
            local_mac: p.local_mac,
            peer_mac: p.peer_mac,
            local_port: p.local_port,
            peer_port: p.peer_port,
            any_peer_port: p.any_peer_port,
        },
        arp: d.arp.map(|a| saved::Arp {
            guest_ip: a.guest_ip.to_string(),
            gateway_ip: a.gateway_ip.to_string(),
            guest_mac: a.guest_mac,
            gateway_mac: a.gateway_mac,
        }),
    };
    Ok(descriptor)
}
