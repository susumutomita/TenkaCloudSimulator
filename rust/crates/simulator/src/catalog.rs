//! Route only after admission. Use the selected identity for both IAM and history.
#[cfg(feature = "aws")]
pub(crate) mod pipelines;
#[cfg(all(
    feature = "containers",
    feature = "python",
    not(target_family = "wasm")
))]
pub mod program;
#[cfg(all(feature = "containers", not(target_family = "wasm")))]
pub mod worker;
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
                    let service = service
                        .with_service_checks()
                        .with_profiling_group_status()
                        .attach(tenka_sim_catalog_data::hooks(name))
                        .and_then(|service| {
                            service.attach(tenka_sim_catalog_management::hooks(name))
                        })
                        .and_then(|service| service.attach(tenka_sim_catalog_ml::hooks(name)))
                        .and_then(|service| service.attach(tenka_sim_catalog_security::hooks(name)))
                        .and_then(|service| service.attach(tenka_sim_catalog_compute::hooks(name)))
                        .and_then(|service| {
                            service.attach(tenka_sim_catalog_integration::hooks(name))
                        })
                        .and_then(|service| service.attach(tenka_sim_catalog_business::hooks(name)))
                        .and_then(|service| service.attach(tenka_sim_catalog_network::hooks(name)))
                        .expect("the sites of the domain crates");
                    selected.push(service);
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

pub fn list_ports(
    directory: &catalog::ports::Directory,
    db: &Connection,
    principal: &str,
    ca: bool,
) -> Option<Response<Vec<u8>>> {
    let open = directory.endpoints.read().ok()?.clone();
    let mut iam = Iam(Identities::snapshot_in(db, principal).ok());
    let ports = catalog::ports::open_ports(&open, principal, &mut iam).ok()?;
    let (mime, body) = if ca {
        ("application/x-pem-file", directory.authority.to_vec())
    } else {
        #[derive(serde::Serialize)]
        struct List {
            ports: Vec<catalog::ports::View>,
        }
        let mut data = serde_json::to_vec(&List { ports }).ok()?;
        data.push(b'\n');
        ("application/json", data)
    };
    Response::builder()
        .header("content-type", mime)
        .body(body)
        .ok()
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

/// What one running Simulator keeps for the catalog outside the database.
#[derive(Default)]
pub struct Runtime {
    quotas: OnceLock<catalog::quota::History>,
    pub validate_topology: bool,
    /// What the operator gave at the start, before this process has its key.
    pub given: catalog::attach::Operator,
    operator: OnceLock<catalog::attach::Operator>,
    pub ports: Option<catalog::ports::Directory>,
    /// What the builds of CodeBuild need from outside the database.
    #[cfg(feature = "aws")]
    pub codebuild: std::sync::Arc<tenka_sim_catalog_compute::codebuild::ports::Config>,
    /// Runs the builds that wait for an answer.
    #[cfg(all(feature = "aws", unix))]
    pub build_worker: Option<crate::ingress::builds::Worker>,
    #[cfg(all(feature = "aws", feature = "containers", not(target_family = "wasm")))]
    pub builds: Option<tenka_sim_workload::codebuild::Builds>,
    /// The repositories and the work of AWS CodePipeline.
    #[cfg(feature = "aws")]
    pub pipelines: std::sync::Arc<tenka_sim_catalog_integration::codepipeline::Sources>,
    /// What builds and pipelines use in the AWS Emulator.
    #[cfg(all(feature = "official-aws", not(target_family = "wasm")))]
    pub delegation: Option<crate::ingress::delegation::Delegation>,
}
impl Runtime {
    #[cfg(all(feature = "official-aws", not(target_family = "wasm")))]
    fn elsewhere(&self) -> pipelines::Elsewhere<'_> {
        self.delegation.as_ref().map(|parts| &parts.stock)
    }
    #[cfg(all(
        feature = "aws",
        not(all(feature = "official-aws", not(target_family = "wasm")))
    ))]
    fn elsewhere(&self) -> pipelines::Elsewhere<'_> {
        std::marker::PhantomData
    }

    /// Give what this process has besides the database to a request, or to
    /// work beside the requests.
    pub(crate) fn extend(&self, extensions: &mut http::Extensions) {
        if let Some(directory) = &self.ports {
            extensions.insert(directory.clone());
        }
        #[cfg(feature = "aws")]
        extensions.insert(self.pipelines.clone());
        #[cfg(feature = "aws")]
        extensions.insert(self.codebuild.clone());
    }
}

pub fn handle(
    db: &Connection,
    host: &dyn Host,
    principal: &str,
    request: &mut Request<Vec<u8>>,
    runtime: &Runtime,
) -> Option<Response<Vec<u8>>> {
    runtime.extend(request.extensions_mut());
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
    if runtime.operator.get().is_none() {
        let mut key = [0; 32];
        host.random(&mut key).ok()?;
        let _ = runtime.operator.set(catalog::attach::Operator {
            key,
            ..runtime.given.clone()
        });
    }
    if runtime.quotas.get().is_none() {
        let mut key = [0; 32];
        host.random(&mut key).ok()?;
        let _ = runtime
            .quotas
            .set(catalog::quota::History::new(index(), key));
    }
    #[cfg(feature = "aws")]
    let neighbors = Neighbors(pipelines::Local(host, runtime.elsewhere()));
    #[cfg(not(feature = "aws"))]
    let neighbors = Neighbors(Default::default());
    let mut iam = Iam(policy);
    let policy: &mut dyn Policy = &mut iam;
    #[cfg(all(feature = "aws", unix))]
    let mut child = request
        .extensions()
        .get::<crate::ingress::builds::worker::Child>()
        .cloned();
    #[cfg(all(feature = "aws", unix))]
    let policy = match &mut child {
        Some(child) => child as &mut dyn Policy,
        None => policy,
    };
    let mut tables = Tables {
        rds: catalog::rds::Runtime {
            validate_topology: runtime.validate_topology,
            operator: runtime.operator.get(),
            platform: Some(&neighbors),
            owns: None,
        },
        quota: runtime.quotas.get(),
        objects: Some(&Objects(host)),
        db,
        account: ACCOUNT,
        now,
        entropy: &mut |b: &mut [u8]| host.random(b),
        policy,
        audit: &mut |call, reply| {
            if reply.status().is_server_error() {
                return;
            }
            // The answer that the client gets follows once the build has ended.
            #[cfg(all(feature = "aws", unix))]
            if tenka_sim_catalog_compute::codebuild::ports::Handoff::waits(
                call.request.extensions(),
            ) {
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

/// The native services of this process that catalog services look up.
struct Neighbors<'a>(
    #[cfg(feature = "aws")] pipelines::Local<'a>,
    #[cfg(not(feature = "aws"))] std::marker::PhantomData<&'a ()>,
);
impl catalog::attach::Platform for Neighbors<'_> {
    #[cfg(feature = "aws")]
    fn pipelines(&self) -> Option<&dyn catalog::attach::PipelineStore> {
        Some(&self.0)
    }

    fn budget_targets(
        &self,
        tx: &rusqlite::Transaction<'_>,
        execution: &str,
        role: &str,
        policy: &str,
    ) -> Result<[String; 3], Failure> {
        tenka_sim_aws::roles::budget_targets(tx, execution, role, policy)
            .map_err(|_| internal())?
            .ok_or_else(|| {
                catalog::attach::refuse(
                    "InvalidParameterException",
                    "Select a live local execution role trusted by Budgets, one target role, and a customer-managed policy.",
                )
            })
    }

    fn service_role(
        &self,
        tx: &rusqlite::Transaction<'_>,
        role: &str,
        service: &str,
    ) -> Result<Option<catalog::attach::Allows>, Failure> {
        let Some(name) =
            tenka_sim_aws::roles::trusted_by(tx, role, service).map_err(|_| internal())?
        else {
            return Ok(None);
        };
        let policy = Identities::snapshot_in(tx, &name).map_err(|_| internal())?;
        Ok(Some(Box::new(move |action, resource| {
            policy.decision(action, resource).as_str() == "allowed"
        })))
    }

    fn object(
        &self,
        tx: &rusqlite::Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
        limit: i64,
    ) -> Result<Option<Vec<u8>>, Failure> {
        match crate::store::read_object_snapshot(tx, region, bucket, key, limit) {
            Ok(data) => Ok(Some(data)),
            Err(rusqlite::Error::QueryReturnedNoRows) => Ok(None),
            Err(_) => Err(internal()),
        }
    }

    fn template(&self, body: &str) -> Result<(), String> {
        tenka_sim_aws::cloudformation::check_declarations(body)
    }
}

struct Objects<'a>(&'a dyn Host);
use tenka_sim_aws::buckets::catalog as buckets;
fn object_error(err: buckets::ObjectError) -> Failure {
    match err {
        buckets::ObjectError::Refused(message) => catalog::raw::Fault::invalid(message).into(),
        buckets::ObjectError::Internal => internal(),
    }
}
impl catalog::b2bi::Objects for Objects<'_> {
    fn read(
        &self,
        tx: &rusqlite::Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
        max: i64,
    ) -> rusqlite::Result<Vec<u8>> {
        crate::store::read_object_snapshot(tx, region, bucket, key, max)
    }
    fn bucket(
        &self,
        tx: &rusqlite::Transaction<'_>,
        region: &str,
        bucket: &str,
    ) -> Result<(), Failure> {
        buckets::check_bucket(tx, region, bucket).map_err(object_error)
    }
    fn write(
        &self,
        tx: &rusqlite::Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
        data: &[u8],
    ) -> Result<(), Failure> {
        buckets::write_json(tx, self.0, region, bucket, key, data).map_err(object_error)
    }
}

#[cfg(all(test, not(target_family = "wasm")))]
mod tests;
