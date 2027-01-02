//! The hosts that one build reaches on the loopback of its container.
use super::Host;
use crate::{
    access::Order,
    builds::Setup,
    failure::{Failure, Result},
    names::Names,
    routes::Registry,
    service::{self, Handler, Reply},
};
use hyper::{Request, body::Incoming};
use std::{collections::BTreeMap, sync::Arc};

#[derive(Default)]
pub struct Places {
    /// Known when the container starts.
    pub names: Vec<String>,
    /// Of the names that appear during the build.
    pub zones: Vec<String>,
    /// By the port that the container calls.
    pub services: BTreeMap<u16, Arc<dyn Handler>>,
}

impl Places {
    /// The names that the certificate of these services needs.
    pub fn certified(&self) -> Vec<String> {
        [&self.zones[..], &self.names].concat()
    }
}

/// A registry that shares its port with another service.
struct Shared {
    registry: Arc<Registry>,
    next: Option<Arc<dyn Handler>>,
}

impl Handler for Shared {
    fn handle<'a>(&'a self, request: Request<Incoming>) -> Reply<'a> {
        match &self.next {
            Some(next) if !self.registry.serves(service::host(&request)) => next.handle(request),
            _ => self.registry.service.handle(request),
        }
    }
}

pub async fn of(setup: &Setup, order: &Order, names: &Arc<Names>) -> Result<Places> {
    let mut places = Places {
        names: setup.host_names(),
        zones: setup.routes.zones(),
        ..Places::default()
    };
    if !places.names.is_empty() || !places.zones.is_empty() {
        let mut proxy: Arc<dyn Handler> = Arc::new(setup.proxy()?);
        if !places.zones.is_empty() {
            proxy = Arc::new(Host::in_front(names, proxy));
        }
        places.services.insert(443, proxy);
    }
    if !order.privileged {
        return Ok(places);
    }
    let registry = setup.routes.registry(&order.region).await;
    let Some(registry) = registry.map_err(Failure::client)? else {
        return Ok(places);
    };
    let registry = Arc::new(registry);
    // The AWS Emulator replaces the registry's name in AWS by its own in some
    // properties of a stack, and keeps it in others.
    for (name, port) in [(&registry.name, registry.port), (&registry.official, 443)] {
        let known = places.names.contains(name);
        if name.is_empty() || known && port == 443 {
            continue; // --build-host decides about this name.
        }
        if !known {
            places.names.push(name.clone());
        }
        let next = places.services.remove(&port);
        let registry = registry.clone();
        places
            .services
            .insert(port, Arc::new(Shared { registry, next }));
    }
    Ok(places)
}
