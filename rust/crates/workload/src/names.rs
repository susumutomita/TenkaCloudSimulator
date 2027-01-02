//! The public addresses of the account. A build in AWS reaches them with a
//! program or a browser that it starts. Here they exist on this computer only,
//! so the host of the build serves them on the loopback of the container.
use crate::{
    routes::{Routes, Sites},
    service::{self, Handler, Reply},
};
use hyper::{Request, body::Incoming};
use std::{
    collections::BTreeSet,
    sync::{Arc, Mutex},
    time::Duration,
};

/// The addresses as the container calls them: a host name, or 127.0.0.1 with a
/// port for a service that the computer itself has there.
#[derive(Default)]
pub struct Names(Mutex<Sites>);

/// Rounds of `follow`, one for each second. The inventory of the APIs and
/// sign-in domains takes one request for each user pool.
const ROUNDS: u32 = 3;

impl Names {
    /// Read the addresses until the future is dropped. A build can create one
    /// and call it. `learn` gets every new one.
    pub async fn follow<F: Future<Output = ()>>(
        &self,
        routes: &dyn Routes,
        learn: impl Fn(Vec<String>) -> F,
    ) {
        let mut known = BTreeSet::new();
        let (mut sites, mut entries) = (Sites::new(), Sites::new());
        let mut round = 0;
        loop {
            if let Some(present) = routes.distributions().await {
                sites = present;
            }
            round = (round + 1) % ROUNDS;
            if round == 1
                && let Some(present) = routes.entries().await
            {
                entries = present;
            }
            let mut present = entries.clone();
            present.extend(sites.clone());
            let new: Vec<_> = present
                .keys()
                .filter(|name| !known.contains(*name))
                .cloned()
                .collect();
            *crate::log::lock(&self.0) = present;
            known.extend(new.iter().cloned());
            if !new.is_empty() {
                learn(new).await;
            }
            tokio::time::sleep(Duration::from_secs(1)).await;
        }
    }
}

/// Serves these addresses, and every other one with `next`.
pub struct Or {
    pub names: Arc<Names>,
    pub next: Arc<dyn Handler>,
}

impl Handler for Or {
    fn handle<'a>(&'a self, request: Request<Incoming>) -> Reply<'a> {
        let known = crate::log::lock(&self.names.0)
            .get(service::host(&request))
            .cloned();
        match known {
            Some(site) => Box::pin(async move { site.handle(request).await }),
            None => self.next.handle(request),
        }
    }
}
