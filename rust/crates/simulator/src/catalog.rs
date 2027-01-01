//! Route only after admission. Use the selected identity for both IAM and history.
#[cfg(feature = "aws")]
mod deliver;
#[cfg(all(feature = "aws", feature = "python", not(target_family = "wasm")))]
pub mod guest;
#[cfg(feature = "aws")]
pub(crate) mod pipelines;
#[cfg(all(
    feature = "containers",
    feature = "python",
    not(target_family = "wasm")
))]
pub mod program;
mod role;
#[cfg(all(feature = "containers", not(target_family = "wasm")))]
pub mod worker;
use crate::{
    Host,
    policy::{Decision, Identities, Snapshot},
};
use http::{Request, Response};
use rusqlite::Connection;
use std::{
    collections::BTreeMap,
    sync::{
        Arc, OnceLock,
        atomic::{AtomicBool, Ordering},
    },
};
use tenka_sim_aws_catalog::{
    self as catalog,
    authorize::{Policy, internal},
    dispatch::Dispatcher,
    generate::Generator,
    history::{self, Event},
    inference::Turn,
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
    !native_ec2
        && !tenka_sim_aws::sns::matches(request)
        && (index().owns(request) || traffic(request).is_some())
}

/// The data plane outside the official models that this request addresses.
#[cfg(feature = "aws")]
fn traffic(request: &Request<Vec<u8>>) -> Option<&'static catalog::traffic::Traffic> {
    [tenka_sim_catalog_ml::TRAFFIC]
        .into_iter()
        .flatten()
        .find(|traffic| traffic.finds(request))
}
#[cfg(not(feature = "aws"))]
fn traffic(_: &Request<Vec<u8>>) -> Option<&'static catalog::traffic::Traffic> {
    None
}

/// The bytes of a body that the catalog reads for this request, if it owns it.
pub fn body_limit(request: &Request<Vec<u8>>) -> Option<usize> {
    owns(request).then(|| index().body_limit(request))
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
    let mut iam = Iam {
        policy: Identities::snapshot_in(db, principal).ok(),
        user: None,
    };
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

struct Iam {
    policy: Option<Snapshot>,
    /// The user ID of a role session.
    user: Option<String>,
}
impl Policy for Iam {
    fn decide(&mut self, _: &str, action: &str, resource: &str) -> Result<String, Failure> {
        let policy = self.policy.as_ref().ok_or_else(internal)?;
        Ok(policy.decision(action, resource).as_str().to_owned())
    }
    fn tagged(
        &mut self,
        _: &str,
        action: &str,
        resource: &str,
        tags: &BTreeMap<String, String>,
    ) -> Result<String, Failure> {
        let policy = self.policy.as_ref().ok_or_else(internal)?;
        let decision = tagged(policy, action, resource, tags, self.user.as_deref());
        Ok(decision.as_str().to_owned())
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

/// The decision on an action on a resource whose tags are known.
pub(crate) fn tagged(
    policy: &Snapshot,
    action: &str,
    resource: &str,
    tags: &BTreeMap<String, String>,
    user: Option<&str>,
) -> Decision {
    let (values, absent) = tenka_sim_rules::policy::tagged(action, tags, user);
    let absent = absent.each_ref().map(String::as_str);
    policy.decision_known(action, resource, &values, &absent)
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
    /// The Python code of services that runs now.
    #[cfg(all(feature = "python", not(target_family = "wasm")))]
    pub guests: catalog::guest::Running,
    #[cfg(feature = "aws")]
    pub mqtt: std::sync::Arc<tenka_sim_catalog_network::mqtt::Broker>,
}
impl Runtime {
    #[cfg(all(feature = "official-aws", not(target_family = "wasm")))]
    fn elsewhere(&self) -> Elsewhere<'_> {
        self.delegation.as_ref().map(|parts| &parts.stock)
    }
    #[cfg(not(all(feature = "official-aws", not(target_family = "wasm"))))]
    fn elsewhere(&self) -> Elsewhere<'_> {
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
        #[cfg(feature = "aws")]
        extensions.insert(self.mqtt.clone());
    }
}

/// Refuse a request that opens a connection in the way of an operation.
#[cfg(feature = "aws")]
pub fn refuse(
    host: &dyn Host,
    model: &str,
    operation: &str,
    failure: Failure,
) -> Option<Response<Vec<u8>>> {
    let service = index()
        .services()
        .iter()
        .find(|service| service.definition().model == model)?;
    let uuid = Generator::parse("uuid").ok()?;
    let id = uuid.issue("", &mut |b: &mut [u8]| host.random(b)).ok()?;
    Some(catalog::dispatch::refuse(service, operation, failure, &id))
}

/// A turn of the local model for this request. None when the operator gave none.
pub fn turn(request: &mut Request<Vec<u8>>, runtime: &Runtime) -> Option<Turn> {
    runtime.given.chat.as_ref()?;
    let turn = Turn::default();
    request.extensions_mut().insert(turn.clone());
    Some(turn)
}

/// Generate what a service asked for, before it serves its request again.
pub fn generate(turn: &Turn, request: &Request<Vec<u8>>, runtime: &Runtime) {
    let left = request.extensions().get::<Arc<AtomicBool>>();
    if let Some(model) = &runtime.given.chat {
        turn.generate(model.as_ref(), &|| {
            left.is_some_and(|left| left.load(Ordering::Acquire))
        });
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
    let user = request
        .extensions()
        .get::<tenka_sim_aws::sdk::Session>()
        .map(|session| session.user_id().to_owned());
    if let Some(traffic) = traffic(request) {
        return Some((traffic.serve)(&mut catalog::traffic::Visit {
            request,
            services: index(),
            model: traffic.model,
            db,
            regions: &regions,
            account: ACCOUNT,
            principal,
            now,
            entropy: &mut |bytes: &mut [u8]| host.random(bytes),
            policy: &mut Iam { policy, user },
            platform: &Neighbors(host, runtime.elsewhere()),
        }));
    }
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
    let mut iam = Iam { policy, user };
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
            platform: Some(&Neighbors(host, runtime.elsewhere())),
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

/// Run one operation for the client of a local port. The checks and the
/// authorization are those of the same request to the API.
#[cfg(feature = "aws")]
pub fn operate_for(
    (principal, policy): (&str, Snapshot),
    (service, region, name): (&str, &str, &str),
    input: catalog::dispatch::Fields,
    db: &Connection,
    host: &dyn Host,
    runtime: &Runtime,
) -> Result<(), Failure> {
    use catalog::dispatch::{Context, Executor};
    let service = index()
        .services()
        .iter()
        .find(|known| known.definition().model == service)
        .ok_or_else(internal)?;
    let catalog::Route::Declared { spec, .. } = service.route(name) else {
        return Err(internal());
    };
    let input = catalog::validate::input(service, name, &catalog::raw::Raw::Object(input))?;
    let now =
        OffsetDateTime::from_unix_timestamp_nanos(host.unix_nanos()).map_err(|_| internal())?;
    Tables {
        rds: catalog::rds::Runtime {
            validate_topology: runtime.validate_topology,
            operator: runtime.operator.get(),
            platform: Some(&Neighbors(host, runtime.elsewhere())),
            owns: None,
        },
        quota: runtime.quotas.get(),
        objects: Some(&Objects(host)),
        db,
        account: ACCOUNT,
        now,
        entropy: &mut |bytes: &mut [u8]| host.random(bytes),
        policy: &mut Iam {
            policy: Some(policy),
            user: None,
        },
        audit: &mut |_, _| {},
    }
    .execute(
        &Context {
            service,
            name,
            spec,
            request: &Request::default(),
            principal,
            endpoint: region,
            region: region.into(),
            caller_region: region.into(),
            request_id: "",
        },
        input,
        &mut None,
    )
    .ok_or_else(internal)?
    .map(|_| ())
}

/// The controls of the operator, by path.
#[cfg(feature = "aws")]
pub fn control(path: &str) -> Option<&'static catalog::control::Control> {
    [tenka_sim_catalog_network::CONTROLS]
        .into_iter()
        .flatten()
        .find(|control| control.path == path)
}

/// The largest body that a control of the operator takes.
pub fn control_limit(path: &str) -> Option<usize> {
    #[cfg(feature = "aws")]
    return control(path).map(|control| control.limit);
    #[cfg(not(feature = "aws"))]
    {
        let _ = path;
        None
    }
}

/// What a service keeps for the operator in place of sending it, by path.
#[cfg(feature = "aws")]
pub fn sink(path: &str) -> Option<&'static catalog::control::Sink> {
    [tenka_sim_catalog_management::SINKS]
        .into_iter()
        .flatten()
        .find(|sink| path.starts_with(sink.prefix))
}

/// Serve a control. The caller has checked that its operator asks.
#[cfg(feature = "aws")]
pub fn operate(
    control: &catalog::control::Control,
    db: &Connection,
    host: &dyn Host,
    body: &[u8],
) -> Result<Vec<u8>, catalog::control::Stop> {
    desk(db, host, |desk| {
        catalog::control::serve(control, desk, body)
    })
}

/// Read a sink. The caller has checked that its operator asks.
#[cfg(feature = "aws")]
pub fn inspect(
    sink: &catalog::control::Sink,
    db: &Connection,
    host: &dyn Host,
    region: &str,
) -> Result<Vec<u8>, catalog::control::Stop> {
    desk(db, host, |desk| (sink.serve)(desk, region))
}

#[cfg(feature = "aws")]
fn desk(
    db: &Connection,
    host: &dyn Host,
    serve: impl FnOnce(&mut catalog::control::Desk<'_>) -> Result<Vec<u8>, catalog::control::Stop>,
) -> Result<Vec<u8>, catalog::control::Stop> {
    use catalog::control::{Desk, Stop};
    let regions = REGIONS
        .iter()
        .map(|region| region.to_string())
        .collect::<Vec<_>>();
    let now =
        OffsetDateTime::from_unix_timestamp_nanos(host.unix_nanos()).map_err(|_| Stop::Internal)?;
    serve(&mut Desk {
        db,
        account: ACCOUNT,
        regions: &regions,
        services: index(),
        now,
        entropy: &mut |bytes: &mut [u8]| host.random(bytes),
        platform: &Neighbors::of(host),
    })
}

/// What the pipelines of this process use in the AWS Emulator, if it has one.
#[cfg(all(feature = "official-aws", not(target_family = "wasm")))]
type Elsewhere<'a> = Option<&'a std::sync::Arc<tenka_sim_hybrid::pipelines::Stock>>;
#[cfg(not(all(feature = "official-aws", not(target_family = "wasm"))))]
type Elsewhere<'a> = std::marker::PhantomData<&'a ()>;

/// The native services of this process that catalog services look up.
pub(crate) struct Neighbors<'a>(pub &'a dyn Host, Elsewhere<'a>);
impl<'a> Neighbors<'a> {
    /// For work that no pipeline does.
    pub fn of(host: &'a dyn Host) -> Self {
        Self(host, Elsewhere::default())
    }
}
impl catalog::attach::Platform for Neighbors<'_> {
    #[cfg(feature = "aws")]
    fn pipelines(&self) -> Option<&dyn catalog::attach::PipelineStore> {
        Some(self)
    }

    fn registry_password(
        &self,
        request: &Request<Vec<u8>>,
        region: &str,
    ) -> Result<(String, i64), Failure> {
        use tenka_sim_aws::sdk::{Passwords, Verified};
        let extensions = request.extensions();
        let caller = extensions.get::<Verified>();
        caller
            .zip(extensions.get::<Passwords>())
            .and_then(|(caller, passwords)| passwords.issue(caller, region, self.0))
            .ok_or_else(|| {
                let message = "The registry needs a request that is signed with local credentials.";
                catalog::attach::fault("unsupported", "", message)
            })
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

    fn job_role(
        &self,
        tx: &rusqlite::Transaction<'_>,
        service: &str,
        role: &str,
        region: &str,
        bucket: &str,
    ) -> Result<catalog::attach::Allows, Failure> {
        role::access(tx, service, "role", role, region, bucket)
    }

    fn role_objects(
        &self,
        tx: &rusqlite::Transaction<'_>,
        read: &catalog::attach::RoleRead<'_>,
    ) -> Result<Vec<(String, Vec<u8>)>, Failure> {
        role::objects(tx, read)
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

    fn bucket(
        &self,
        tx: &rusqlite::Transaction<'_>,
        region: &str,
        bucket: &str,
    ) -> Result<bool, Failure> {
        match buckets::check_bucket(tx, region, bucket) {
            Ok(()) => Ok(true),
            Err(buckets::ObjectError::Refused(_)) => Ok(false),
            Err(buckets::ObjectError::Internal) => Err(internal()),
        }
    }

    fn object_version(
        &self,
        tx: &rusqlite::Transaction<'_>,
        region: &str,
        object: (&str, &str, &str),
        limit: i64,
    ) -> Result<catalog::guest::Stored, Failure> {
        use catalog::guest::Stored;
        Ok(
            match buckets::version(tx, region, object, limit).map_err(|_| internal())? {
                buckets::Found::Missing => Stored::Missing,
                buckets::Found::TooLarge => Stored::TooLarge,
                buckets::Found::Data(data) => Stored::Data(data),
            },
        )
    }

    #[cfg(all(feature = "aws", feature = "python", not(target_family = "wasm")))]
    fn interpreter(&self) -> Option<&dyn catalog::guest::Interpreter> {
        Some(&guest::Sandbox)
    }

    fn store(
        &self,
        tx: &rusqlite::Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
        content_type: &str,
        data: &[u8],
    ) -> Result<(), Failure> {
        buckets::write(tx, self.0, region, bucket, key, content_type, data).map_err(object_error)
    }

    fn objects(
        &self,
        tx: &rusqlite::Transaction<'_>,
        bucket: &str,
        prefix: &str,
        limit: usize,
    ) -> Result<Vec<(String, Vec<u8>)>, Failure> {
        buckets::with_prefix(tx, bucket, prefix, limit).map_err(|_| internal())
    }

    fn kms_key(
        &self,
        tx: &rusqlite::Transaction<'_>,
        region: &str,
        key: &str,
    ) -> Result<Option<(String, bool)>, Failure> {
        tenka_sim_aws::kms::customer_key(tx, region, key).map_err(|_| internal())
    }

    fn template(&self, body: &str) -> Result<(), String> {
        tenka_sim_aws::cloudformation::check_declarations(body)
    }

    fn announce(
        &self,
        tx: &rusqlite::Transaction<'_>,
        service: &str,
        topic: &str,
        message: &str,
    ) -> Result<String, Failure> {
        tenka_sim_aws::sns::announce(tx, self.0, service, topic, message)
            .map_err(|_| internal())?
            .map_err(|reason| catalog::attach::fault("unsupported", "", reason))
    }

    fn evaluate_alarms(&self, tx: &rusqlite::Transaction<'_>) -> Result<(), Failure> {
        tenka_sim_aws::cloudwatch::evaluate_actions(tx, self.0).map_err(|_| internal())
    }

    fn alarm(
        &self,
        tx: &rusqlite::Transaction<'_>,
        region: &str,
        name: &str,
        now: OffsetDateTime,
    ) -> Result<Option<catalog::attach::AlarmObservation>, Failure> {
        let now = i64::try_from(now.unix_timestamp_nanos()).map_err(|_| internal())?;
        match tenka_sim_aws::cloudwatch::observe_alarm(tx, region, name, now) {
            Ok(observed) => Ok(Some(observed)),
            Err(error) if error.0 == "ResourceNotFound" => Ok(None),
            Err(_) => Err(internal()),
        }
    }

    #[cfg(feature = "aws")]
    fn deliveries(&self) -> &dyn catalog::deliver::Deliveries {
        self
    }

    fn secret(
        &self,
        tx: &rusqlite::Transaction<'_>,
        region: &str,
        arn: &str,
    ) -> Result<Option<String>, Failure> {
        tenka_sim_aws::secretsmanager::current_value(tx, region, arn).map_err(|_| internal())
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
