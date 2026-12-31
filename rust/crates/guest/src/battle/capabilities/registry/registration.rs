use super::super::{Binding as OwnerBinding, Lease, Mapping, OperationBinding, PATH, Target};
use super::*;
use anyhow::{Context as _, Result, ensure};

const SLOTS: [(&str, &str); 2] = [("frontend", "/"), ("api", "/healthz")];
fn mac(bytes: [u8; 6]) -> String {
    bytes
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect::<Vec<_>>()
        .join(":")
}

impl<S: Source> Registry<S> {
    pub fn register_provider(&self, source: Arc<S>) -> Result<()> {
        ensure!(source.ready(), "provider receipt not ready");
        let launch = source.launch()?;
        for (slot, path) in SLOTS {
            let count = launch
                .services
                .iter()
                .filter(|s| s.name == slot && s.path == path)
                .count();
            ensure!(count < 2, "ambiguous provider service");
            ensure!(count == 1, "provider services unavailable");
        }
        let key = (launch.stack, launch.instance);
        let mut state = self
            .state
            .lock()
            .ok()
            .context("provider registry unavailable")?;
        if let Some(old) = state.providers.get(&key) {
            ensure!(
                Arc::ptr_eq(old, &source),
                "provider generation already retained"
            );
            return Ok(());
        }
        ensure!(state.providers.len() < LIMIT, "provider receipt quota");
        state.providers.insert(key, source);
        Ok(())
    }

    pub fn register(
        &self,
        owner: &Deployment,
        source: Arc<S>,
        services: &BTreeMap<String, String>,
    ) -> Result<()> {
        ensure!(
            owner.valid() && services.len() == 2,
            "Battle receipt unavailable"
        );
        let launch = source.launch()?;
        ensure!(
            launch.stack == owner.stack_id && launch.instance == owner.instance_id,
            "Battle deployment mismatch"
        );
        ensure!(
            launch.scope.binding() == launch.binding,
            "Battle scope mismatch"
        );
        let wire: wire::Binding = launch.binding.into();
        let lease = Lease {
            id: launch.lease,
            incarnation: wire.lease.clone(),
        };
        let bytes = (self.entropy)()?;
        let handle: String = bytes.iter().map(|b| format!("{b:02x}")).collect();
        let mut endpoints = BTreeMap::new();
        let mut slots = BTreeMap::new();
        let nic = launch.nic;
        for (slot, path) in SLOTS {
            let name = services.get(slot).context("Battle service unavailable")?;
            let service = launch
                .services
                .iter()
                .rfind(|s| s.name == *name)
                .filter(|s| s.path == path)
                .context("Battle service unavailable")?;
            self.dispatcher(&launch.scope, name)?;
            let target = Target {
                local_ip: nic.local_ip.to_string(),
                peer_ip: nic.peer_ip.to_string(),
                local_mac: mac(nic.local_mac),
                peer_mac: mac(nic.peer_mac),
                peer_port: service.port,
                path: path.into(),
            };
            let binding = OperationBinding {
                owner: owner.clone(),
                lease: lease.clone(),
                slot: slot.into(),
                backend_incarnation: wire.backend_incarnation.clone(),
                target,
            };
            slots.insert(
                slot.into(),
                Mapping {
                    wire_binding: wire.clone(),
                    service: service.clone(),
                    binding,
                },
            );
            endpoints.insert(
                slot.into(),
                format!("{}{PATH}/{handle}/{slot}", self.origin),
            );
        }
        let key = owner.key();
        let mut state = self
            .state
            .lock()
            .ok()
            .context("Battle registration unavailable")?;
        if let Some((prior, old)) = state
            .entries
            .iter()
            .find(|(_, e)| Arc::ptr_eq(&source, &e.source))
        {
            ensure!(*prior == key, "Battle receipt already associated");
            ensure!(slots == old.receipt.slots, "Battle service rebinding");
            return Ok(());
        }
        ensure!(
            state.entries.len() < LIMIT
                && !state.entries.contains_key(&key)
                && !state.handles.contains_key(&handle),
            "Battle registration unavailable"
        );
        let receipt = Receipt {
            version: 1,
            handle: handle.clone(),
            clock_domain: self.clock.domain.clone(),
            binding: OwnerBinding {
                owner: owner.clone(),
                lease,
                endpoints,
            },
            slots,
        };
        state.handles.insert(handle, key.clone());
        state.entries.insert(
            key,
            Entry {
                sealed: !source.ready(),
                source,
                receipt,
                scope: launch.scope,
            },
        );
        Ok(())
    }
}
