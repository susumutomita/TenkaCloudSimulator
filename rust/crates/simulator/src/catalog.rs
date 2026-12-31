//! Route only after admission. Use the selected identity for both IAM and history.
use crate::{
    Host,
    policy::{Identities, Snapshot},
};
use http::{Request, Response};
use rusqlite::Connection;
use std::sync::OnceLock;
use tenka_sim_aws_catalog::{
    self as catalog,
    authorize::{Policy, internal},
    dispatch::Dispatcher,
    generate::Generator,
    history::{self, Event},
    route::Index,
    table::Tables,
    value::Failure,
};
use tenka_sim_rules::aws::{ACCOUNT, REGIONS};
use time::OffsetDateTime;

fn index() -> &'static Index {
    static INDEX: OnceLock<Index> = OnceLock::new();
    INDEX.get_or_init(|| {
        let services = include!(concat!(env!("OUT_DIR"), "/catalog.rs"));
        // Cargo's selected declarations are authoritative. Prefer explicit
        // registrations with their service hooks over the generic executor.
        #[cfg(feature = "aws")]
        let services = {
            let mut selected = services;
            for name in catalog::names() {
                if !selected.iter().any(|s| s.definition().model == name) {
                    let service = catalog::load(name).expect("embedded catalog declaration");
                    selected.push(service.with_service_checks().with_profiling_group_status());
                }
            }
            selected
        };
        Index::new(services).expect("consistent catalog routes")
    })
}

pub fn owns(request: &Request<Vec<u8>>) -> bool {
    // Go reserves EC2 and SNS Query before the catalog, even with a JSON target.
    // Keep native requests on the native path when a target names a catalog API.
    let native_ec2 = match request.headers().get("x-simulator-service") {
        Some(service) if !service.is_empty() => service == "ec2",
        _ => catalog::route::credential_service(request) == "ec2",
    };
    !native_ec2 && !tenka_sim_aws::sns::matches(request) && index().owns(request)
}
pub fn capabilities() -> serde_json::Value {
    catalog::describe::capabilities(index())
}

struct Iam(Option<Snapshot>);
impl Policy for Iam {
    fn decide(&mut self, _: &str, action: &str, resource: &str) -> Result<String, Failure> {
        Ok(self
            .0
            .as_ref()
            .ok_or_else(internal)?
            .decision(action, resource)
            .as_str()
            .to_owned())
    }
    fn snapshot_actions(
        &mut self,
        principal: &str,
        checks: &[(&str, &str)],
    ) -> Result<Vec<String>, Failure> {
        checks
            .iter()
            .map(|(action, resource)| self.decide(principal, action, resource))
            .collect()
    }
    fn snapshot(
        &mut self,
        principal: &str,
        action: &str,
        resources: &[&str],
    ) -> Result<Vec<String>, Failure> {
        resources
            .iter()
            .map(|resource| self.decide(principal, action, resource))
            .collect()
    }
}

pub fn handle(
    db: &Connection,
    host: &dyn Host,
    principal: &str,
    request: &mut Request<Vec<u8>>,
) -> Option<Response<Vec<u8>>> {
    request.headers_mut().remove("x-simulator-principal");
    let address = request
        .extensions()
        .get::<std::net::SocketAddr>()
        .map(ToString::to_string)
        .unwrap_or_default();
    let now = OffsetDateTime::from_unix_timestamp_nanos(host.unix_nanos()).ok()?;
    let uuid = Generator::parse("uuid").ok()?;
    let new_id = || uuid.issue("", &mut |b: &mut [u8]| host.random(b)).ok();
    let id = new_id()?;
    let regions = REGIONS
        .iter()
        .map(|region| region.to_string())
        .collect::<Vec<_>>();
    let router = Dispatcher {
        index: index(),
        regions: &regions,
        default_principal: principal,
    };
    // Recheck the generation and expiry under the same database lock as
    // the mutation. A role session must never fall back to a named policy.
    let policy = match request.extensions().get::<tenka_sim_aws::sdk::Session>() {
        Some(session) if session.name() == principal && session.expires() > host.unix_millis() => {
            session.snapshot(db)
        }
        Some(_) => None,
        None => Identities::snapshot_in(db, principal).ok(),
    };
    let mut tables = Tables {
        db,
        account: ACCOUNT,
        now,
        entropy: &mut |b: &mut [u8]| host.random(b),
        policy: &mut Iam(policy),
        audit: &mut |call, reply| {
            if reply.status().is_server_error() {
                return;
            }
            let fallback = if reply
                .headers()
                .get("x-amzn-requestid")
                .is_none_or(|v| v.is_empty())
            {
                new_id()
            } else {
                Some(String::new())
            };
            if let (Some(event_id), Some(request_id), Ok(now)) = (
                new_id(),
                fallback,
                OffsetDateTime::from_unix_timestamp_nanos(host.unix_nanos()),
            ) {
                let event = Event {
                    account: ACCOUNT,
                    event_id: &event_id,
                    request_id: &request_id,
                    now,
                    address: &address,
                };
                if history::record(db, call, reply, &event).is_err() {
                    host.log("catalog CloudTrail event write failed");
                }
            }
        },
    };
    Some(router.serve(request, &id, &mut tables))
}
