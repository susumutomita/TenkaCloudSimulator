//! Keep one connection guard across ordered probes. Operations which wait
//! or run guest code explicitly release it before handing off.
use super::*;
use crate::Principal;
use serde_json::Value;
use std::sync::MutexGuard;
#[cfg(feature = "aws-ssm")]
use tenka_sim_aws as aws;

type Incoming = Request<Vec<u8>>;
type Probe<H> = fn(&Simulator<H>, &Principal, &Incoming) -> Option<Reply>;
type Handler<H> =
    fn(&Simulator<H>, &Principal, &mut Incoming, &mut Connection<'_>) -> Result<Option<Reply>, ()>;

struct Service<H> {
    visible: Option<fn(&Principal) -> bool>,
    capabilities: fn(&Simulator<H>, &mut Value),
    before: Option<Probe<H>>,
    handle: Handler<H>,
}

struct Connection<'a> {
    state: &'a Mutex<schema::Database>,
    guard: Option<MutexGuard<'a, schema::Database>>,
}

impl Connection<'_> {
    fn get(&mut self) -> Result<&mut schema::Database, ()> {
        if self.guard.is_none() {
            self.guard = Some(self.state.lock().map_err(|_| ())?);
        }
        self.guard.as_deref_mut().ok_or(())
    }
}

macro_rules! service {
    (name: $name:literal, requires: $requires:expr, owns: $owns:expr,
     $(catalog: $factory:path,)? $(visible: $visible:expr,)? capabilities: $cap:expr, before: $early:expr, handle: $handler:expr $(,)?) => {
        Service::<H> {
            visible: [ $($visible as fn(&Principal)->bool)? ].first().copied(),
            capabilities: $cap,
            before: $early,
            handle: $handler,
        }
    };
}

fn services<H: Host>() -> impl Iterator<Item = (&'static str, Service<H>)> {
    include!(concat!(env!("OUT_DIR"), "/services.rs")).into_iter()
}

pub(super) fn register<H: Host>(mut registry: Registry<Provider>) -> Registry<Provider> {
    for (name, _) in services::<H>() {
        if !registry.names().contains(&name) {
            registry
                .register(name, Provider::Builtin(name))
                .expect("unique provider");
        }
    }
    registry
}
impl<H: Host> Simulator<H> {
    pub(super) fn describe_services(&self, actor: &Principal, output: &mut Value) {
        for (_, service) in services() {
            if service.visible.is_none_or(|visible| visible(actor)) {
                (service.capabilities)(self, output);
            }
        }
    }
    pub(super) fn dispatch_services(
        &self,
        provider: &str,
        actor: &Principal,
        request: &mut Incoming,
    ) -> Result<Reply, ()> {
        let selected =
            || services::<H>().filter_map(|(name, service)| (name == provider).then_some(service));
        for probe in selected().filter_map(|s| s.before) {
            if let Some(response) = probe(self, actor, request) {
                return Ok(response);
            }
        }
        let mut db = Connection {
            state: &self._state,
            guard: None,
        };
        for service in selected() {
            if let Some(response) = (service.handle)(self, actor, request, &mut db)? {
                return Ok(response);
            }
        }
        if provider == "gcp"
            && let Some(name) = tenka_sim_rules::registry::google_service(request.uri().path())
        {
            return Ok(missing_google_service(name));
        }
        if provider != "aws" {
            return Ok(super::super::registry::NotFound.response());
        }
        Ok(tenka_sim_wire::json(StatusCode::NOT_IMPLEMENTED,
            br#"{"__type":"NotImplemented","message":"This AWS service is not available in this build."}"#))
    }
}
