//! The addresses of the emulator that a build in a container reaches by their names.
use super::routes::Places;
use crate::{
    browser::site::{Site, incoming},
    clock::Ctx,
    ports::{self, Addresses},
    registry::Registries,
};
use anyhow::Result;
use hyper::{Request, body::Incoming};
use std::sync::Arc;
use tenka_sim_workload::{
    routes::{Registry, Sites},
    service::{Handler, Reply},
};

pub struct Reached {
    pub addresses: Arc<dyn Addresses>,
    pub registries: Arc<Registries>,
}

/// A service of this computer, for a container.
struct Inside(Arc<dyn Site>);

impl Handler for Inside {
    fn handle<'a>(&'a self, request: Request<Incoming>) -> Reply<'a> {
        self.0.handle(request.map(incoming))
    }
}

fn inside(sites: ports::Sites) -> Sites {
    let sites = sites.into_iter();
    sites
        .map(|(name, site)| (name, Arc::new(Inside(site)) as Arc<dyn Handler>))
        .collect()
}

impl Places for Reached {
    fn registry(&self, ctx: &Ctx, region: &str) -> Result<Option<Registry>> {
        let found = self.registries.registry(ctx, region)?;
        Ok(found.map(|registry| {
            let place = registry.place.clone();
            Registry {
                name: place.name,
                port: place.port,
                official: place.official,
                local: place.local,
                service: Arc::new(Inside(Arc::new(registry))),
            }
        }))
    }

    fn entra(&self) -> Option<Arc<dyn Handler>> {
        Some(Arc::new(Inside(self.addresses.entra()?)))
    }

    fn distributions(&self, ctx: &Ctx) -> Option<Sites> {
        self.addresses.distributions(ctx).map(inside)
    }

    fn entries(&self, ctx: &Ctx) -> Option<Sites> {
        self.addresses.entries(ctx).map(inside)
    }
}
