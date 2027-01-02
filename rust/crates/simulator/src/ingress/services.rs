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
    name: &'static str,
    configure: Option<fn(&Simulator<H>, &mut http::Extensions)>,
    visible: Option<fn(&Principal) -> bool>,
    /// The name in the capabilities, when it is not the name of the service.
    listed: Option<&'static str>,
    /// What goes on after the answers of a Google Cloud service.
    #[cfg(all(has_gcp, not(target_family = "wasm")))]
    worker: Option<&'static tenka_sim_gcp::jobs::Worker>,
    /// Who gets the console page of a service that serves the team console only.
    console: Option<fn(&Principal) -> bool>,
    /// What the capabilities tell only some actors.
    describe: Option<fn(&Principal, &mut Value)>,
    capabilities: fn(&Simulator<H>, &mut Value),
    before: Option<Probe<H>>,
    handle: Handler<H>,
}

struct Connection<'a> {
    state: &'a Mutex<schema::Database>,
    guard: Option<MutexGuard<'a, schema::Database>>,
}

#[allow(dead_code)] // A build with one service may use one of the two only.
impl<'a> Connection<'a> {
    /// The state without its lock, for a service that waits between its looks.
    fn release(&mut self) -> &'a Mutex<schema::Database> {
        self.guard = None;
        self.state
    }
    fn get(&mut self) -> Result<&mut schema::Database, ()> {
        if self.guard.is_none() {
            self.guard = Some(self.state.lock().map_err(|_| ())?);
        }
        self.guard.as_deref_mut().ok_or(())
    }
}

macro_rules! service {
    (name: $name:literal, requires: $requires:expr, owns: $owns:expr, $(worker: $worker:expr,)?
     $(catalog: $factory:path,)? $(configure: $configure:expr,)? $(visible: $visible:expr,)? $(listed: $listed:literal,)? $(console: $console:expr,)? $(describe: $describe:expr,)? capabilities: $cap:expr, before: $early:expr, handle: $handler:expr $(,)?) => {
        Service::<H> {
            name: $name,
            configure: [ $($configure as fn(&Simulator<H>, &mut http::Extensions))? ].first().copied(),
            visible: [ $($visible as fn(&Principal)->bool)? ].first().copied(),
            listed: [ $($listed)? ].first().copied(),
            #[cfg(all(has_gcp, not(target_family = "wasm")))]
            worker: [ $($worker)? ].first().copied(),
            console: [ $($console as fn(&Principal)->bool)? ].first().copied(),
            describe: [ $($describe as fn(&Principal, &mut Value))? ].first().copied(),
            capabilities: $cap,
            before: $early,
            handle: $handler,
        }
    };
}

/// A Google Cloud service: its module says which paths it owns and answers them
/// for every identity but that of a console page with another scope.
#[cfg(has_gcp)]
#[allow(unused_macros)] // A build may have only services with another form.
macro_rules! google {
    (module: $module:ident, name: $name:literal, tables: $($tables:literal)|+, capability: $about:literal $(, worker: $worker:expr)? $(, state: $state:ident)? $(,)?) => {
        service! {
            name: $name,
            requires: &[],
            owns: |name: &str| [$($tables),+].iter().any(|t| name.starts_with(t)),
            $(worker: $worker,)?
            visible: |actor: &Principal| actor.console_scope.is_none()
                && actor.selected == tenka_sim_gcp::OWNER,
            capabilities: |sim, out| {
                let about = sim._state.lock().ok().map(|db| tenka_sim_gcp::$module::capabilities(&db));
                if let Some(Ok(Some(about))) = about {
                    out[$about] = about;
                }
            },
            before: None,
            handle: |sim, actor, request, db| {
                use tenka_sim_gcp::$module;
                if !$module::owns(request.uri().path()) {
                    return Ok(None);
                }
                if actor.console_scope.is_some() {
                    return Ok(Some(error(StatusCode::FORBIDDEN, "Forbidden")));
                }
                let state = google!(@state db $($state)?);
                Ok(Some($module::handle(state, &sim.host, &actor.selected, request)))
            },
        }
    };
    (@state $db:ident) => { $db.get()? };
    // The service locks the state itself, because it works on between its looks.
    (@state $db:ident shared) => { $db.release() };
}

fn services<H: Host>() -> impl Iterator<Item = (&'static str, Service<H>)> {
    include!(concat!(env!("OUT_DIR"), "/services.rs")).into_iter()
}

pub(super) fn register<H: Host>(mut registry: Registry<Provider>) -> Registry<Provider> {
    for (name, _) in services::<H>() {
        // These also require an explicit owner at startup.
        if !matches!(name, "sakura" | "vmware-cloud") && !registry.names().contains(&name) {
            registry
                .register(name, Provider::Builtin(name))
                .expect("unique provider");
        }
    }
    registry
}
/// The workers of the services of this build. Each one needs a thread.
#[cfg(all(has_gcp, not(target_family = "wasm")))]
pub(super) fn google_workers<H: Host>() -> Vec<&'static tenka_sim_gcp::jobs::Worker> {
    services::<H>().filter_map(|(_, s)| s.worker).collect()
}

impl<H: Host> Simulator<H> {
    pub(super) fn describe_services(&self, actor: &Principal, output: &mut Value) {
        let team = cfg!(all(feature = "console", not(target_family = "wasm")))
            && self.access.is_some()
            && actor.console_scope.is_none();
        for (_, service) in services() {
            if service.visible.is_none_or(|visible| visible(actor)) {
                (service.capabilities)(self, output);
                if let Some(describe) = service.describe {
                    describe(actor, output);
                }
                if let Some(console) = service.console {
                    let name = service.listed.unwrap_or(service.name);
                    output["services"][name]["console"] = (team && console(actor)).into();
                }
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
        #[cfg(has_aws)]
        let routed = request
            .extensions()
            .get::<tenka_sim_aws::sdk::Verified>()
            .is_some_and(|proof| proof.routed());
        #[allow(unused_mut)]
        let mut reply = self.dispatch_selected(provider, actor, request, selected)?;
        #[cfg(has_aws)]
        if routed {
            let owner = http::HeaderValue::from_static("tenka");
            reply.headers_mut().insert("x-simulator-aws-backend", owner);
        }
        Ok(reply)
    }

    fn connection(&self) -> Connection<'_> {
        Connection {
            state: &self._state,
            guard: None,
        }
    }

    /// Serve the catalog. A request that starts a build in the isolated worker
    /// gives the database back while the build runs, and is then served again
    /// to store the result and to answer.
    #[cfg(feature = "aws-codeconnections")]
    fn serve_catalog(
        &self,
        principal: &str,
        request: &mut Incoming,
        db: &mut Connection<'_>,
    ) -> Result<Reply, ()> {
        let serve = |request: &mut Incoming, db: &mut Connection<'_>| {
            crate::catalog::handle(db.get()?, &self.host, principal, request, &self.catalog)
                .ok_or(())
        };
        #[cfg(all(feature = "aws", unix))]
        let handoff = tenka_sim_catalog_compute::codebuild::ports::Handoff::default();
        #[cfg(all(feature = "aws", unix))]
        if self.catalog.build_worker.is_some() {
            request.extensions_mut().insert(handoff.clone());
        }
        let turn = crate::catalog::turn(request, &self.catalog);
        #[cfg(all(feature = "aws", feature = "python", not(target_family = "wasm")))]
        let guest = crate::catalog::guest::turn(request, &self.catalog);
        let mut reply = serve(request, db)?;
        // Nobody else waits for the database while the local model generates or the
        // code of a service runs.
        if let Some(turn) = turn.filter(|turn| turn.asked()) {
            db.release();
            crate::catalog::generate(&turn, request, &self.catalog);
            reply = serve(request, db)?;
        }
        #[cfg(all(feature = "aws", feature = "python", not(target_family = "wasm")))]
        while guest.asked() {
            db.release();
            crate::catalog::guest::work(&guest, request, &self.lambda_context("", false));
            reply = serve(request, db)?;
        }
        #[cfg(all(feature = "aws", unix))]
        if let Some(job) = handoff.take() {
            db.release();
            let ran = self.run_build(request, job);
            request.extensions_mut().insert(ran);
            return serve(request, db);
        }
        Ok(reply)
    }

    /// Serve the request of a running build.
    #[cfg(all(feature = "aws", unix))]
    pub(crate) fn serve_child(&self, principal: &str, request: &mut Incoming) -> Result<Reply, ()> {
        self.serve_catalog(principal, request, &mut self.connection())
    }

    fn dispatch_selected<I: Iterator<Item = Service<H>>>(
        &self,
        provider: &str,
        actor: &Principal,
        request: &mut Incoming,
        selected: impl Fn() -> I,
    ) -> Result<Reply, ()> {
        // A shared catalog dispatcher can claim any model, even when its own
        // registration comes later. Collect configuration before the first probe.
        for configure in selected().filter_map(|s| s.configure) {
            configure(self, request.extensions_mut());
        }
        for probe in selected().filter_map(|s| s.before) {
            if let Some(response) = probe(self, actor, request) {
                return Ok(response);
            }
        }
        let mut db = self.connection();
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

#[cfg(all(test, feature = "aws-codeconnections", not(target_family = "wasm")))]
#[test]
fn configured_connection_survives_both_catalog_orders_and_restarts() {
    use crate::NativeHost;
    use serde_json::json;
    let admin = tenka_sim_rules::policy::ADMINISTRATOR;
    let actor = Principal {
        authenticated: admin.into(),
        selected: admin.into(),
        console_scope: None,
    };
    for other_first in [true, false] {
        let dir = tempfile::tempdir().unwrap();
        let start = || {
            let host = NativeHost::default();
            let db = schema::open(
                &dir.path().join("connections.db"),
                &Default::default(),
                &host,
            )
            .unwrap();
            Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db)
                .unwrap()
                .with_code_connections(["sample".to_owned()].into())
                .unwrap()
        };
        let call = |sim: &Simulator<NativeHost>, operation: &str, input: Value| {
            let mut request = Request::post("/")
                .header(
                    "x-amz-target",
                    format!("CodeConnections_20231201.{operation}"),
                )
                .header("x-simulator-region", "us-east-1")
                .header(header::CONTENT_TYPE, "application/x-amz-json-1.0")
                .body(serde_json::to_vec(&input).unwrap())
                .unwrap();
            let reply = sim
                .dispatch_selected("aws", &actor, &mut request, || {
                    let other = Service::<NativeHost> {
                        name: "catalog",
                        configure: None,
                        visible: None,
                        listed: None,
                        #[cfg(has_gcp)]
                        worker: None,
                        console: None,
                        describe: None,
                        capabilities: |_, _| {},
                        before: None,
                        handle: |sim, actor, request, db| {
                            Ok(crate::catalog::handle(
                                db.get()?,
                                &sim.host,
                                &actor.selected,
                                request,
                                &sim.catalog,
                            ))
                        },
                    };
                    // Both registrations use the same real catalog dispatcher.
                    // Place the additional one at either side of CodeConnections.
                    type H = NativeHost;
                    let connections =
                        include!("../../../catalog-integration/src/codeconnections/service.rs");
                    let registrations = if other_first {
                        [other, connections]
                    } else {
                        [connections, other]
                    };
                    registrations.into_iter()
                })
                .unwrap();
            assert_eq!(reply.status(), 200);
            serde_json::from_slice::<Value>(reply.body()).unwrap()
        };
        let sim = start();
        let created = call(
            &sim,
            "CreateConnection",
            json!({"ConnectionName":"sample","ProviderType":"GitHub"}),
        );
        let input = json!({"ConnectionArn":created["ConnectionArn"]});
        let check = |sim: &Simulator<NativeHost>| {
            assert_eq!(
                call(sim, "GetConnection", input.clone())["Connection"]["ConnectionStatus"],
                "AVAILABLE"
            )
        };
        check(&sim);
        drop(sim);
        let sim = start();
        check(&sim);
        call(&sim, "DeleteConnection", input);
    }
}

#[cfg(all(
    test,
    feature = "aws-support",
    feature = "aws-codecatalyst",
    feature = "console",
    not(target_family = "wasm")
))]
#[test]
fn a_team_console_page_needs_authentication_and_codecatalyst_the_operator() {
    use crate::NativeHost;
    let open = || schema::memory(&Default::default(), &NativeHost::default()).unwrap();
    let pages = |sim: &Simulator<NativeHost>, name: &str| {
        let actor = Principal {
            authenticated: name.into(),
            selected: name.into(),
            console_scope: None,
        };
        let mut out = serde_json::json!({"services": {}});
        sim.describe_services(&actor, &mut out);
        ["support", "codecatalyst", "kms"].map(|id| out["services"][id]["console"].clone())
    };
    let admin = tenka_sim_rules::policy::ADMINISTRATOR;
    let token = "0".repeat(64);
    let team = Simulator::new(NativeHost::default(), &token, open()).unwrap();
    assert_eq!(pages(&team, admin), [true.into(), true.into(), Value::Null]);
    assert_eq!(
        pages(&team, "participant"),
        [true.into(), false.into(), Value::Null]
    );
    let bound = "127.0.0.1:9000".parse().unwrap();
    let local = Simulator::development(NativeHost::default(), bound, open()).unwrap();
    assert_eq!(
        pages(&local, admin),
        [false.into(), false.into(), Value::Null]
    );
}
