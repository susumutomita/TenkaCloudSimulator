//! Keep one connection guard across ordered probes. Operations which wait
//! or run guest code explicitly release it before handing off.
use super::*;
use crate::Principal;
use serde_json::Value;
use std::sync::MutexGuard;
use tenka_sim_aws as aws;

type Incoming = Request<Vec<u8>>;
type Probe<H> = fn(&Simulator<H>, &Principal, &Incoming) -> Option<Reply>;
type Handler<H> =
    fn(&Simulator<H>, &Principal, &Incoming, &mut Connection<'_>) -> Result<Option<Reply>, ()>;

struct Service<H> {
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
     capabilities: $cap:expr, before: $early:expr, handle: $handler:expr $(,)?) => {
        Service::<H> {
            capabilities: $cap,
            before: $early,
            handle: $handler,
        }
    };
}

fn services<H: Host>() -> impl Iterator<Item = Service<H>> {
    include!(concat!(env!("OUT_DIR"), "/services.rs")).into_iter()
}

impl<H: Host> Simulator<H> {
    pub(super) fn describe_services(&self, output: &mut Value) {
        for service in services() {
            (service.capabilities)(self, output);
        }
    }
    pub(super) fn dispatch_services(
        &self,
        actor: &Principal,
        request: &Incoming,
    ) -> Result<Reply, ()> {
        for probe in services().filter_map(|s| s.before) {
            if let Some(response) = probe(self, actor, request) {
                return Ok(response);
            }
        }
        let mut db = Connection {
            state: &self._state,
            guard: None,
        };
        for service in services() {
            if let Some(response) = (service.handle)(self, actor, request, &mut db)? {
                return Ok(response);
            }
        }
        Ok(tenka_sim_wire::json(StatusCode::NOT_IMPLEMENTED,
            br#"{"__type":"NotImplemented","message":"This AWS service is not available in this build."}"#))
    }
}
