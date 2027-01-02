use super::{
    Host,
    access::Access,
    handle_public,
    registry::{PREFIX, Registry},
    schema,
};
use http::{
    Request, Response, StatusCode,
    header::{self, HeaderValue},
};
use std::sync::Mutex;
use tenka_sim_rules::access::{self, Admission, Origin, Rejection};

#[cfg(all(feature = "official-aws", not(target_family = "wasm")))]
mod beside;
#[cfg(all(feature = "aws", not(target_family = "wasm")))]
pub mod builds;
#[cfg(all(feature = "aws", feature = "containers", not(target_family = "wasm")))]
pub mod containers;
#[cfg(all(feature = "official-aws", not(target_family = "wasm")))]
pub mod delegation;
#[cfg(has_machines)]
pub(crate) mod guest;
#[cfg(feature = "aws")]
pub mod images;
#[cfg(all(feature = "aws", not(target_family = "wasm")))]
mod iot;
#[cfg(feature = "aws")]
pub mod mqtt;
#[cfg(all(feature = "aws", not(target_family = "wasm")))]
mod pipelines;
#[cfg(feature = "aws")]
pub mod ports;
#[cfg(has_services)]
mod services;
#[cfg(all(feature = "aws-lambda", target_family = "wasm"))]
mod worker;

type Reply = Response<Vec<u8>>;
enum Provider {
    #[cfg(has_services)]
    Builtin(&'static str),
    External(Box<dyn Fn(Request<Vec<u8>>) -> Reply + Send + Sync>),
}

#[cfg(feature = "vmware-cloud")]
struct VmwareCloud {
    owner: String,
    organization: String,
}

/// The subnets that the EC2 API of this simulator made. They are those of the
/// AWS account that the organization is connected to.
#[cfg(feature = "vmware-cloud")]
fn vmware_subnets(
    tx: &rusqlite::Transaction<'_>,
    region: &str,
) -> tenka_sim_partners::vmware_cloud::Result<Vec<tenka_sim_partners::vmware_cloud::Subnet>> {
    #[cfg(not(feature = "aws"))]
    {
        let _ = (tx, region);
        Ok(Vec::new())
    }
    #[cfg(feature = "aws")]
    {
        use tenka_sim_partners::vmware_cloud::{Failure, Subnet};
        let found =
            tenka_sim_aws::ec2::local_subnets(tx, region).map_err(|_| Failure::internal())?;
        Ok(found
            .into_iter()
            .map(|s| Subnet {
                id: s.id,
                name: s.name,
                cidr: s.cidr,
                zone: s.zone,
                zone_id: s.zone_id,
                vpc: s.vpc,
                vpc_cidr: s.vpc_cidr,
            })
            .collect())
    }
}

pub struct Simulator<H> {
    #[cfg(all(feature = "aws-lambda", target_family = "wasm"))]
    calls: std::cell::RefCell<worker::Calls>,
    #[cfg(feature = "sakura")]
    sakura: Option<tenka_sim_sakura::directory::Scope>,
    #[cfg(feature = "vmware-cloud")]
    vmware_cloud: Option<VmwareCloud>,
    providers: Registry<Provider>,
    host: H,
    #[cfg(any(feature = "aws", all(feature = "aws-lambda", target_family = "wasm")))]
    sequence: std::sync::atomic::AtomicU64,
    access: Option<Access>,
    #[cfg(all(feature = "official-aws", not(target_family = "wasm")))]
    beside: Option<beside::Beside>,
    remote: bool,
    persistent: bool,
    #[cfg(feature = "aws")]
    gateway_key: std::sync::OnceLock<[u8; 32]>,
    #[cfg(feature = "aws")]
    route_key: std::sync::OnceLock<[u8; 32]>,
    #[cfg(feature = "aws")]
    tag_setting: Option<images::setting::Form>,
    #[cfg(has_catalog)]
    catalog: super::catalog::Runtime,
    #[cfg(feature = "aws")]
    simpledb_key: std::sync::OnceLock<[u8; 32]>,
    #[cfg(feature = "aws")]
    notification_key: std::sync::OnceLock<[u8; 32]>,
    #[cfg(feature = "aws-support")]
    support_key: std::sync::OnceLock<[u8; 32]>,
    #[cfg(feature = "aws-ssm")]
    ssm_key: Option<[u8; 32]>,
    #[cfg(feature = "aws-bedrock-runtime")]
    inference: Option<std::sync::Arc<tenka_sim_aws::bedrock_runtime::Inference>>,
    #[cfg(any(
        all(feature = "aws", feature = "python", not(target_family = "wasm")),
        all(feature = "aws-lambda", target_family = "wasm")
    ))]
    lambda: tenka_sim_aws::lambda::Runtime,
    #[cfg(all(not(feature = "aws"), feature = "python", not(target_family = "wasm")))]
    python: std::sync::OnceLock<Option<tenka_sim_python::Native>>,
    #[cfg(all(feature = "aws", feature = "python", not(target_family = "wasm")))]
    stack_wake: std::sync::atomic::AtomicBool,
    #[cfg(any(feature = "aws", feature = "aws-cloudformation"))]
    machines: Option<std::sync::Arc<dyn tenka_sim_aws::cloudformation::machines::Machines>>,
    #[cfg(has_machines)]
    vm: Option<std::sync::Arc<crate::vm::Machines>>,
    #[cfg(feature = "aws-codeconnections")]
    connections: std::sync::Arc<tenka_sim_catalog_integration::codeconnections::Connections>,
    _state: std::sync::Arc<Mutex<schema::Database>>,
}

fn missing_google_service(service: &str) -> Reply {
    let message = format!("Google Cloud service {service} is not available in this build.");
    let body = serde_json::json!({"error":{"code":501,"message":message,"status":"UNIMPLEMENTED","errors":[{"domain":"global","reason":"notImplemented","message":message}]}});
    Response::builder()
        .status(StatusCode::NOT_IMPLEMENTED)
        .header(header::CONTENT_TYPE, "application/json; charset=utf-8")
        .body(format!("{body}\n").into_bytes())
        .expect("static provider response headers")
}

fn error(status: StatusCode, message: &str) -> Reply {
    let mut reply = Response::new(format!("{message}\n").into_bytes());
    *reply.status_mut() = status;
    reply.headers_mut().insert(
        header::CONTENT_TYPE,
        HeaderValue::from_static("text/plain; charset=utf-8"),
    );
    reply
}

fn request_host<T>(request: &Request<T>) -> &str {
    request
        .headers()
        .get(header::HOST)
        .and_then(|s| s.to_str().ok())
        .or_else(|| request.uri().authority().map(|a| a.as_str()))
        .unwrap_or_default()
}

// Go's url.Parse checks escapes in the authority, path and fragment. It
// preserves the query verbatim and does not require an empty path here.
fn parse_origin(value: &HeaderValue) -> Option<http::Uri> {
    let raw = value.to_str().ok()?;
    let (url, fragment) = raw.split_once('#').unwrap_or((raw, ""));
    let prefix = url.split_once('?').map_or(url, |(path, _)| path);
    for part in [prefix, fragment] {
        if part.split('%').skip(1).any(|suffix| {
            !suffix
                .as_bytes()
                .get(..2)
                .is_some_and(|hex| hex.iter().all(u8::is_ascii_hexdigit))
        }) {
            return None;
        }
    }
    url.parse().ok()
}

fn validate_development<T>(request: &Request<T>) -> Result<(), &'static str> {
    let headers = request.headers();
    let raw = headers
        .get(header::ORIGIN)
        .filter(|value| !value.is_empty());
    let parsed = raw.and_then(parse_origin);
    let origin = match parsed
        .as_ref()
        .and_then(|u| u.scheme_str().zip(u.authority()))
    {
        Some((scheme, authority)) => Origin::Parsed {
            scheme,
            // url.Parse separates user info from the host, retaining the port.
            authority: authority.as_str().rsplit('@').next().unwrap_or_default(),
        },
        None if raw.is_none() => Origin::Missing,
        None => Origin::Invalid,
    };
    access::admit_development(
        request_host(request),
        origin,
        headers
            .get("sec-fetch-site")
            .is_some_and(|v| v == "cross-site"),
    )
}

fn validate(request: &Request<Vec<u8>>, remote: bool) -> Result<(), (StatusCode, &'static str)> {
    let h = request.headers();
    let host = request_host(request);
    let forbidden = StatusCode::FORBIDDEN;
    let authority = host
        .parse::<http::uri::Authority>()
        .map_err(|_| (forbidden, "Unrecognized simulator host"))?;
    let name = authority
        .host()
        .trim_start_matches('[')
        .trim_end_matches(']');
    let scheme = request.uri().scheme_str().unwrap_or("http");
    let path = request.uri().path();
    access::admit(&Admission {
        remote,
        hostname: name,
        userinfo: host.contains('@'),
        same_origin: h.get(header::ORIGIN).is_none_or(|o| {
            o.is_empty() || o.as_bytes() == format!("{scheme}://{host}").as_bytes()
        }),
        path,
        decoded: &percent_encoding::percent_decode_str(path).decode_utf8_lossy(),
        get: request.method() == "GET",
        query: !request.uri().query().unwrap_or_default().is_empty(),
        document_navigation: h.get("sec-fetch-mode").is_some_and(|v| v == "navigate")
            && h.get("sec-fetch-dest").is_some_and(|v| v == "document"),
        cross_site: h.get("sec-fetch-site").is_some_and(|v| v == "cross-site"),
    })
    .map_err(|reason| match reason {
        Rejection::Host => (forbidden, "Unrecognized simulator host"),
        Rejection::Origin => (forbidden, "Cross-origin request rejected"),
        Rejection::EncodedPath => (StatusCode::BAD_REQUEST, "Encoded simulator path rejected"),
        Rejection::CrossSite => (forbidden, "Cross-site request rejected"),
    })
}

impl<H: Host> Simulator<H> {
    fn providers() -> Registry<Provider> {
        let registry = Registry::new("aws");
        #[cfg(has_services)]
        let registry = services::register::<H>(registry);
        registry
    }

    #[cfg(feature = "sakura")]
    pub fn with_sakura(mut self, scope: Option<schema::Sakura<'_>>) -> Result<Self, &'static str> {
        if let Some(scope) = scope {
            if self.access.is_none() {
                return Err("Sakura requires authenticated access");
            }
            let mut state = self._state.lock().map_err(|_| "state unavailable")?;
            let scope = tenka_sim_sakura::directory::Scope::new(scope);
            scope.verify(&mut state)?;
            self.providers
                .register("sakura", Provider::Builtin("sakura"))
                .map_err(|_| "Sakura already registered")?;
            self.sakura = Some(scope);
        }
        Ok(self)
    }

    /// The exercise identity that owns the local VMware Cloud organization.
    /// Without one the provider is left out. Its records need the startup
    /// option of the same name.
    #[cfg(feature = "vmware-cloud")]
    pub fn with_vmware_cloud(mut self, owner: Option<&str>) -> Result<Self, &'static str> {
        let Some(owner) = owner else { return Ok(self) };
        let Some(access) = &mut self.access else {
            return Err("VMware Cloud requires authenticated access");
        };
        access.vmware_cloud = true;
        let organization = self
            ._state
            .lock()
            .ok()
            .and_then(|mut db| tenka_sim_partners::vmware_cloud::organization(&mut db).ok())
            .ok_or("VMware Cloud has no organization in this database")?;
        self.providers
            .register("vmware-cloud", Provider::Builtin("vmware-cloud"))
            .map_err(|_| "VMware Cloud already registered")?;
        self.vmware_cloud = Some(VmwareCloud {
            owner: owner.into(),
            organization,
        });
        Ok(self)
    }

    pub fn new(host: H, operator: &str, state: schema::Database) -> Result<Self, &'static str> {
        Ok(Self {
            #[cfg(all(feature = "aws-lambda", target_family = "wasm"))]
            calls: Default::default(),
            #[cfg(feature = "sakura")]
            sakura: None,
            #[cfg(feature = "vmware-cloud")]
            vmware_cloud: None,
            providers: Self::providers(),
            #[cfg(any(feature = "aws", all(feature = "aws-lambda", target_family = "wasm")))]
            sequence: Default::default(),
            host,
            access: Some(Access::new(operator)?),
            #[cfg(all(feature = "official-aws", not(target_family = "wasm")))]
            beside: None,
            remote: false,
            persistent: state.path().is_some_and(|path| !path.is_empty()),
            #[cfg(feature = "aws")]
            gateway_key: Default::default(),
            #[cfg(feature = "aws")]
            route_key: Default::default(),
            #[cfg(feature = "aws")]
            tag_setting: None,
            #[cfg(has_catalog)]
            catalog: Default::default(),
            #[cfg(feature = "aws")]
            simpledb_key: Default::default(),
            #[cfg(feature = "aws")]
            notification_key: Default::default(),
            #[cfg(feature = "aws-support")]
            support_key: Default::default(),
            #[cfg(feature = "aws-ssm")]
            ssm_key: None,
            #[cfg(feature = "aws-bedrock-runtime")]
            inference: None,
            #[cfg(any(
                all(feature = "aws", feature = "python", not(target_family = "wasm")),
                all(feature = "aws-lambda", target_family = "wasm")
            ))]
            lambda: Default::default(),
            #[cfg(all(not(feature = "aws"), feature = "python", not(target_family = "wasm")))]
            python: Default::default(),
            #[cfg(all(feature = "aws", feature = "python", not(target_family = "wasm")))]
            stack_wake: std::sync::atomic::AtomicBool::new(true),
            #[cfg(any(feature = "aws", feature = "aws-cloudformation"))]
            machines: None,
            #[cfg(has_machines)]
            vm: None,
            #[cfg(feature = "aws-codeconnections")]
            connections: Default::default(),
            _state: std::sync::Arc::new(Mutex::new(state)),
        })
    }
    #[cfg(not(target_family = "wasm"))]
    pub fn with_remote_host(mut self, enabled: bool) -> Result<Self, &'static str> {
        if enabled && self.access.is_none() {
            return Err("--unsafe-no-auth cannot be combined with --allow-remote");
        }
        #[cfg(feature = "aws")]
        if enabled && self.catalog.validate_topology {
            return Err("--rds-private-postgres-topology requires authenticated numeric loopback");
        }
        self.remote = enabled;
        Ok(self)
    }

    /// Development only. The caller must pass the actual bound socket address.
    #[cfg(not(target_family = "wasm"))]
    pub fn development(
        host: H,
        bound: std::net::SocketAddr,
        state: schema::Database,
    ) -> Result<Self, &'static str> {
        if !bound.ip().to_canonical().is_loopback() {
            return Err("development mode requires numeric loopback");
        }
        Ok(Self {
            #[cfg(all(feature = "aws-lambda", target_family = "wasm"))]
            calls: Default::default(),
            #[cfg(feature = "sakura")]
            sakura: None,
            #[cfg(feature = "vmware-cloud")]
            vmware_cloud: None,
            providers: Self::providers(),
            #[cfg(any(feature = "aws", all(feature = "aws-lambda", target_family = "wasm")))]
            sequence: Default::default(),
            host,
            access: None,
            #[cfg(all(feature = "official-aws", not(target_family = "wasm")))]
            beside: None,
            remote: false,
            persistent: state.path().is_some_and(|path| !path.is_empty()),
            #[cfg(feature = "aws")]
            gateway_key: Default::default(),
            #[cfg(feature = "aws")]
            route_key: Default::default(),
            #[cfg(feature = "aws")]
            tag_setting: None,
            #[cfg(has_catalog)]
            catalog: Default::default(),
            #[cfg(feature = "aws")]
            simpledb_key: Default::default(),
            #[cfg(feature = "aws")]
            notification_key: Default::default(),
            #[cfg(feature = "aws-support")]
            support_key: Default::default(),
            #[cfg(feature = "aws-ssm")]
            ssm_key: None,
            #[cfg(feature = "aws-bedrock-runtime")]
            inference: None,
            #[cfg(any(
                all(feature = "aws", feature = "python", not(target_family = "wasm")),
                all(feature = "aws-lambda", target_family = "wasm")
            ))]
            lambda: Default::default(),
            #[cfg(all(not(feature = "aws"), feature = "python", not(target_family = "wasm")))]
            python: Default::default(),
            #[cfg(all(feature = "aws", feature = "python", not(target_family = "wasm")))]
            stack_wake: std::sync::atomic::AtomicBool::new(true),
            #[cfg(any(feature = "aws", feature = "aws-cloudformation"))]
            machines: None,
            #[cfg(has_machines)]
            vm: None,
            #[cfg(feature = "aws-codeconnections")]
            connections: Default::default(),
            _state: std::sync::Arc::new(Mutex::new(state)),
        })
    }

    /// Opt in to native EC2 metadata validation for private PostgreSQL.
    #[cfg(all(feature = "aws", not(target_family = "wasm")))]
    pub fn with_rds_private_postgres_topology(
        mut self,
        enabled: bool,
    ) -> Result<Self, &'static str> {
        if enabled && (self.remote || self.access.is_none()) {
            return Err("--rds-private-postgres-topology requires authenticated numeric loopback");
        }
        self.catalog.validate_topology = enabled;
        Ok(self)
    }

    #[cfg(feature = "aws")]
    pub fn with_local_ports(
        mut self,
        directory: Option<tenka_sim_aws_catalog::ports::Directory>,
    ) -> Self {
        if self.access.is_some() && !self.remote {
            self.catalog.ports = directory;
        }
        self
    }

    /// The `service=tenka` routes of the operator, after the start checked them.
    #[cfg(has_aws)]
    pub fn with_local_routes(mut self, options: &[String]) -> Result<Self, &'static str> {
        if options.is_empty() {
            return Ok(self);
        }
        let access = self.access.as_mut().filter(|_| !self.remote);
        let access = access.ok_or("local AWS routes require authenticated loopback")?;
        access.authority.3 =
            tenka_sim_rules::sdk::routes::Routes::local(options.iter().map(String::as_str));
        Ok(self)
    }

    #[cfg(feature = "aws-codeconnections")]
    pub fn with_code_connections(
        mut self,
        names: std::collections::BTreeSet<String>,
    ) -> Result<Self, &'static str> {
        let connections = tenka_sim_catalog_integration::codeconnections::Connections(names);
        {
            let db = self._state.lock().map_err(|_| "state unavailable")?;
            connections
                .complete(&db)
                .map_err(|_| "cannot complete CodeConnections handshakes")?;
        }
        self.connections = std::sync::Arc::new(connections);
        Ok(self)
    }
    /// Gives one more owner of the state to what runs beside the requests.
    #[cfg(has_machines)]
    pub fn state(&self) -> &std::sync::Arc<Mutex<schema::Database>> {
        &self._state
    }
    /// Runs the instances of stacks. Without it such a stack is refused.
    #[cfg(has_machines)]
    pub fn with_vm(mut self, vm: Option<std::sync::Arc<crate::vm::Machines>>) -> Self {
        self.machines = vm.as_ref().map(|vm| vm.instances().clone() as _);
        if let Some(access) = &mut self.access {
            access.nodes = vm.as_ref().map(|vm| vm.instances().clone() as _);
        }
        self.vm = vm;
        self
    }
    /// The data channel of a session, for a request with a checked signature.
    #[cfg(has_machines)]
    fn data_channel(&self, request: &mut Request<Vec<u8>>) -> Option<Reply> {
        let vm = self.vm.as_ref()?;
        let path = request.uri().path();
        let ours = path.starts_with(tenka_sim_aws::ssm::channel::opening::PATH);
        ours.then(|| vm.data_channel(request))
    }
    /// Requests for the inside of a machine wait for it, without the state.
    #[cfg(feature = "aws-ssm")]
    #[allow(unused_variables, reason = "a build without virtual machines")]
    fn machine_request(
        &self,
        principal: tenka_sim_aws::shared::Principal<'_>,
        request: &Request<Vec<u8>>,
    ) -> Option<Reply> {
        #[cfg(has_machines)]
        if let Some(vm) = &self.vm {
            use tenka_sim_rules::ssm::Native;
            let target = request.headers().get("x-amz-target")?;
            if tenka_sim_aws::inventory::owns(target.as_bytes()) {
                return Some(vm.inventory(principal, request));
            }
            return match Native::parse(target.as_bytes())? {
                Native::Command => Some(vm.run_command(principal, request)),
                Native::Session => vm.session(principal, request),
            };
        }
        None
    }
    /// Import the spaces of a team once. The same file again changes nothing.
    #[cfg(feature = "aws-codecatalyst")]
    pub fn with_codecatalyst_fixture(self, data: Option<&[u8]>) -> Result<Self, &'static str> {
        use tenka_sim_aws::codecatalyst::{Error, fixture::import};
        if let Some(data) = data {
            let mut db = self._state.lock().map_err(|_| "state unavailable")?;
            import(&mut db, data, self.host.unix_millis(), || {
                tenka_sim_core::id::random_text(&self.host).map_err(|_| Error::Internal)
            })
            .map_err(|error| match error {
                Error::Invalid => "invalid CodeCatalyst fixture fields",
                Error::Conflict => {
                    "CodeCatalyst fixture differs from the database's original import"
                }
                _ => "cannot import the CodeCatalyst fixture",
            })?;
        }
        Ok(self)
    }
    /// The events that AWS Health describes in this process.
    #[cfg(feature = "aws")]
    pub fn with_health_events(mut self, data: Option<Vec<u8>>) -> Result<Self, &'static str> {
        use tenka_sim_catalog_management::health::serve::{FILE, check};
        if let Some(data) = data {
            check(&data)?;
            self.catalog.given.files.insert(FILE, data);
        }
        Ok(self)
    }
    /// The vulnerabilities that AWS Continuum knows in this process.
    #[cfg(feature = "aws")]
    pub fn with_continuum_packages(mut self, data: Option<Vec<u8>>) -> Result<Self, String> {
        use tenka_sim_catalog_management::continuum::{FILE, check};
        if let Some(data) = data {
            check(&data)?;
            self.catalog.given.files.insert(FILE, data);
        }
        Ok(self)
    }
    /// The price of a local S3 byte and day for Cost Explorer. Zero records none.
    #[cfg(feature = "aws")]
    pub fn with_cost_explorer(mut self, price: i64) -> Self {
        self.catalog.given.byte_day_price = price;
        self
    }
    #[cfg(feature = "aws-ssm")]
    pub fn with_ssm_key(mut self, key: Option<[u8; 32]>) -> Result<Self, &'static str> {
        let db = self._state.lock().map_err(|_| "state unavailable")?;
        tenka_sim_aws::parameters::check_key(&db, key.as_ref())?;
        drop(db);
        self.ssm_key = key;
        Ok(self)
    }

    /// The local models of the operator. The caller keeps its share to end
    /// every generation when the process stops.
    #[cfg(feature = "aws-bedrock-runtime")]
    pub fn with_inference(
        mut self,
        inference: Option<std::sync::Arc<tenka_sim_aws::bedrock_runtime::Inference>>,
    ) -> Result<Self, &'static str> {
        if inference.is_some() && self.access.is_none() {
            return Err(
                "--bedrock-runtime-backend requires authenticated access; cannot combine with --unsafe-no-auth",
            );
        }
        #[cfg(has_catalog)]
        {
            self.catalog.given.bedrock_models = inference
                .iter()
                .flat_map(|inference| inference.model_ids())
                .map(str::to_owned)
                .collect();
        }
        #[cfg(feature = "aws")]
        {
            self.catalog.given.chat = crate::inference::chat(inference.as_ref());
        }
        self.inference = inference;
        Ok(self)
    }

    /// Register the owning provider before sharing the instance with workers.
    /// Requests arrive after authentication with the resolved principal.
    pub fn register_provider(
        &mut self,
        name: &str,
        handler: impl Fn(Request<Vec<u8>>) -> Reply + Send + Sync + 'static,
    ) -> Result<(), String> {
        self.providers
            .register(name, Provider::External(Box::new(handler)))
    }

    #[cfg(feature = "aws")]
    pub fn expire_objects(&self) {
        self.expire_until(|| false);
    }

    #[cfg(feature = "aws")]
    pub fn expire_until(&self, stopping: impl Fn() -> bool) {
        if !stopping()
            && self._state.lock().map_or(true, |db| {
                tenka_sim_aws::logs::expire(&db, self.host.unix_millis()).is_err()
            })
        {
            self.host
                .log("CloudWatch Logs retention could not be applied");
        }
        if tenka_sim_aws::buckets::lifecycle::expire_until(&self._state, &self.host, stopping)
            .is_err()
        {
            self.host.log("S3 lifecycle expiration failed");
        }
    }

    #[cfg(all(feature = "aws", feature = "python", not(target_family = "wasm")))]
    fn lambda_context<'a>(
        &'a self,
        principal: &'a str,
        bound: bool,
    ) -> tenka_sim_aws::lambda::Context<'a> {
        tenka_sim_aws::lambda::Context {
            runtime: &self.lambda,
            sequence: &self.sequence,
            state: &self._state,
            host: &self.host,
            principal,
            bound,
            key: self.ssm_key.as_ref(),
        }
    }
    #[cfg(all(feature = "aws", feature = "python", not(target_family = "wasm")))]
    pub fn check_targets(&self, stopping: impl Fn() -> bool) {
        let ctx = self.lambda_context("", false);
        tenka_sim_aws::elb::check_targets(self.targets(&ctx), stopping);
    }
    #[cfg(all(feature = "aws", feature = "python", not(target_family = "wasm")))]
    fn targets<'a>(
        &'a self,
        functions: &'a tenka_sim_aws::lambda::Context<'a>,
    ) -> tenka_sim_aws::elb::Targets<'a> {
        tenka_sim_aws::elb::Targets {
            functions,
            machines: self.machines.as_deref(),
        }
    }
    #[cfg(all(feature = "aws", feature = "python", not(target_family = "wasm")))]
    pub fn close_lambda(&self) {
        self.lambda.close();
    }

    /// The one interpreter of this process, which functions and scripts of
    /// every provider share.
    #[cfg(all(feature = "python", not(target_family = "wasm")))]
    pub fn python(&self) -> Option<&tenka_sim_python::Native> {
        #[cfg(feature = "aws")]
        return self.lambda.python();
        #[cfg(not(feature = "aws"))]
        self.python
            .get_or_init(|| tenka_sim_python::Native::new().ok())
            .as_ref()
    }

    /// The workers of the Google Cloud services. The caller gives a thread to
    /// each, and ends it by closing.
    #[cfg(all(has_gcp, not(target_family = "wasm")))]
    pub fn google_workers(&self) -> Vec<&'static tenka_sim_gcp::jobs::Worker> {
        services::google_workers::<H>()
    }
    #[cfg(all(has_gcp, not(target_family = "wasm")))]
    pub fn run_google_worker(
        &self,
        worker: &tenka_sim_gcp::jobs::Worker,
        closing: &(dyn Fn() -> bool + Sync),
    ) where
        H: Sync,
    {
        worker.run(&tenka_sim_gcp::jobs::Work {
            db: &self._state,
            host: &self.host,
            closing,
            #[cfg(feature = "python")]
            python: &|| self.python(),
        });
    }

    #[cfg(all(feature = "aws", feature = "python", not(target_family = "wasm")))]
    pub fn pending_stacks(&self, recheck: bool) -> Vec<String> {
        if !self
            .stack_wake
            .swap(false, std::sync::atomic::Ordering::AcqRel)
            && !recheck
        {
            return Vec::new();
        }
        tenka_sim_aws::cfn::driver::pending(&self._state).unwrap_or_else(|_| {
            self.stack_wake
                .store(true, std::sync::atomic::Ordering::Release);
            self.host
                .log("Could not read pending CloudFormation stacks");
            Vec::new()
        })
    }
    #[cfg(all(feature = "aws", feature = "python", not(target_family = "wasm")))]
    pub fn drive_stack(&self, id: &str, stopping: impl Fn() -> bool) {
        let context = self.lambda_context("", false);
        if tenka_sim_aws::cfn::driver::drive(&context, self.machines.as_deref(), id, stopping)
            .is_err()
        {
            self.host.log("Could not advance CloudFormation stack");
            self.stack_wake
                .store(true, std::sync::atomic::Ordering::Release);
        }
    }

    pub fn handle(&self, request: Request<Vec<u8>>) -> Reply {
        let auth_header = self.access.is_some()
            && matches!(
                request.uri().path(),
                "/_simulator/login" | "/_simulator/v1/capabilities"
            );
        #[cfg(not(target_family = "wasm"))]
        let reply = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| self.route(request)))
            .unwrap_or_else(|_| error(StatusCode::INTERNAL_SERVER_ERROR, "Internal Server Error"));
        #[cfg(target_family = "wasm")]
        let reply = self.route(request);
        Self::response_headers(reply, auth_header)
    }

    /// A control of the operator, who acts as the administrator and not as a
    /// participant of the exercise.
    #[cfg(feature = "aws")]
    fn operate(
        &self,
        control: &tenka_sim_aws_catalog::control::Control,
        principal: &super::Principal,
        request: &Request<Vec<u8>>,
    ) -> Reply {
        use tenka_sim_aws_catalog::control::Stop;
        if !self.operated(principal) {
            return error(
                StatusCode::FORBIDDEN,
                "An authenticated team operator is required.",
            );
        }
        if request.method() != "POST" {
            let mut reply = error(StatusCode::METHOD_NOT_ALLOWED, "Use POST.");
            reply
                .headers_mut()
                .insert(header::ALLOW, HeaderValue::from_static("POST"));
            return reply;
        }
        if request.uri().query().is_some_and(|query| !query.is_empty()) {
            return error(StatusCode::BAD_REQUEST, "This control takes no query.");
        }
        let served = match self._state.lock() {
            Ok(db) => super::catalog::operate(control, &db, &self.host, request.body()),
            Err(_) => Err(Stop::Internal),
        };
        match served {
            Ok(body) => {
                let mut reply = Response::new(body);
                reply.headers_mut().insert(
                    header::CONTENT_TYPE,
                    HeaderValue::from_static("application/json"),
                );
                reply
            }
            Err(Stop::Refused(refusal)) => error(refusal.status, &refusal.message),
            Err(Stop::Internal) => error(
                StatusCode::INTERNAL_SERVER_ERROR,
                "The control could not be completed.",
            ),
        }
    }

    #[cfg(feature = "aws")]
    fn operated(&self, principal: &super::Principal) -> bool {
        self.access.is_some()
            && principal.is_operator()
            && principal.selected == principal.authenticated
            && principal.console_scope.is_none()
    }

    /// What a service keeps in place of sending it, for the operator alone.
    #[cfg(feature = "aws")]
    fn inspect(
        &self,
        sink: &tenka_sim_aws_catalog::control::Sink,
        principal: &super::Principal,
        request: &Request<Vec<u8>>,
    ) -> Reply {
        if !self.operated(principal) {
            return error(
                StatusCode::FORBIDDEN,
                "An authenticated team operator is required.",
            );
        }
        let path = request.uri().path();
        let decoded = percent_encoding::percent_decode_str(path).decode_utf8_lossy();
        let Some(region) = sink.region(&decoded, tenka_sim_rules::aws::REGIONS) else {
            return error(StatusCode::NOT_FOUND, "404 page not found");
        };
        if path != decoded
            || request.uri().query().is_some_and(|query| !query.is_empty())
            || !request.body().is_empty()
        {
            return error(
                StatusCode::BAD_REQUEST,
                "Use the canonical local message path without a request body.",
            );
        }
        if request.method() != "GET" {
            return error(
                StatusCode::METHOD_NOT_ALLOWED,
                "Unsupported local message method.",
            );
        }
        let kept = self
            ._state
            .lock()
            .ok()
            .and_then(|db| super::catalog::inspect(sink, &db, &self.host, region).ok());
        let Some(body) = kept else {
            return error(
                StatusCode::INTERNAL_SERVER_ERROR,
                "The local message storage is unavailable.",
            );
        };
        let mut reply = Response::new(body);
        let headers = reply.headers_mut();
        headers.insert(
            header::CONTENT_TYPE,
            HeaderValue::from_static("application/json"),
        );
        headers.insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
        reply
    }

    fn response_headers<T>(mut reply: Response<T>, auth_header: bool) -> Response<T> {
        let cache = !matches!(reply.status().as_u16(), 404 | 416);
        let headers = reply.headers_mut();
        if cache && !Self::signed_object(headers) {
            headers
                .entry(header::CACHE_CONTROL)
                .or_insert(HeaderValue::from_static("no-store"));
        }
        if auth_header {
            headers.insert(
                "x-simulator-authentication",
                HeaderValue::from_static("required"),
            );
        }
        headers.insert(
            header::X_CONTENT_TYPE_OPTIONS,
            HeaderValue::from_static("nosniff"),
        );
        headers
            .entry(header::CONTENT_SECURITY_POLICY)
            .or_insert(HeaderValue::from_static(
                "default-src 'self'; frame-ancestors 'none'; form-action 'self'",
            ));
        reply
    }
    #[cfg(has_machines)]
    fn terminal(
        &self,
        bound: &super::access::terminal::bound::Bound,
        request: Request<Vec<u8>>,
    ) -> Reply {
        Self::service_headers(match &self.vm {
            Some(vm) => vm.terminal(bound, request),
            None => error(StatusCode::FORBIDDEN, "Participant terminal unavailable"),
        })
    }
    fn route(&self, request: Request<Vec<u8>>) -> Reply {
        #[allow(unused_mut, reason = "a build without virtual machines")]
        let mut terminal_page = false;
        if self.access.is_some() {
            if let Err((status, msg)) = validate(&request, self.remote) {
                return error(status, msg);
            }
            #[cfg(has_machines)]
            if let Some(access) = &self.access {
                use super::access::terminal::bound::Use;
                match access.terminal(&self.host, &request, &self._state) {
                    Some(Use::Reply(reply)) => return reply,
                    Some(Use::Page) => terminal_page = true,
                    Some(Use::Request(bound)) => return self.terminal(&bound, request),
                    None => {}
                }
            }
            if let Some(reply) = self
                .access
                .as_ref()
                .filter(|_| !terminal_page)
                .and_then(|access| access.terminal_entry(&request))
            {
                return reply;
            }
            #[cfg(all(feature = "official-aws", not(target_family = "wasm")))]
            if let Some(beside) = self.beside.as_ref().filter(|_| !terminal_page) {
                return match beside.answer(&self.host, &request) {
                    beside::Turn::Reply(reply) => reply,
                    beside::Turn::Native { routed } => {
                        beside::Beside::native(self.admitted(request, false), routed)
                    }
                };
            }
        } else if let Err(msg) = validate_development(&request) {
            let mut reply = Self::service_headers(error(StatusCode::FORBIDDEN, msg));
            if request.uri().path().starts_with("/_simulator/docs/") {
                reply.headers_mut().insert(header::CONTENT_SECURITY_POLICY, HeaderValue::from_static(
                    "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self'; connect-src 'self'; worker-src blob:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"
                ));
            }
            return reply;
        }
        self.admitted(request, terminal_page)
    }

    /// Answers a request that may reach this simulator. `public` tells that it needs no
    /// identity.
    fn admitted(&self, mut request: Request<Vec<u8>>, public: bool) -> Reply {
        let path = request.uri().path();
        let login =
            self.access.is_some() && request.method() == "GET" && path == "/_simulator/login";
        let asset = request.method() == "GET"
            && path.starts_with("/_simulator/console/")
            && (path.ends_with(".js") || path.ends_with(".css"));
        #[cfg(all(feature = "console", not(target_family = "wasm")))]
        let asset = asset || tenka_sim_web::landing::is_public(path);
        if !login && !asset && !public {
            let actor = match &self.access {
                #[cfg(has_aws)]
                Some(access) => access.admit(&self.host, &mut request, &self._state),
                #[cfg(not(has_aws))]
                Some(access) => access.handle(&self.host, &request),
                None => Ok(super::Principal {
                    authenticated: tenka_sim_rules::policy::ADMINISTRATOR.into(),
                    selected: Self::development_principal(request.headers()),
                    console_scope: None,
                }),
            };
            match actor {
                Ok(principal) => {
                    #[cfg(any(
                        all(feature = "aws", feature = "python", not(target_family = "wasm")),
                        all(feature = "aws-lambda", target_family = "wasm")
                    ))]
                    if request.uri().path().starts_with("/_simulator/v1/lambda/") {
                        return Self::service_headers(
                            tenka_sim_aws::lambda::Context {
                                runtime: &self.lambda,
                                sequence: &self.sequence,
                                state: &self._state,
                                host: &self.host,
                                principal: &principal.selected,
                                bound: principal.console_scope.is_some(),
                                key: self.ssm_key.as_ref(),
                            }
                            .editor(&request),
                        );
                    }
                    if let Some(redirect) = super::management::redirect(&request) {
                        return Self::service_headers(redirect);
                    }
                    #[cfg(feature = "aws")]
                    if request.uri().path() == images::setting::PATH
                        && let Some(form) = &self.tag_setting
                    {
                        let reply = self.tag_setting(form, &principal, &request);
                        return Self::service_headers(reply);
                    }
                    #[cfg(feature = "aws")]
                    if matches!(
                        request.uri().path(),
                        "/_simulator/v1/local-ports" | "/_simulator/v1/local-ports/ca.pem"
                    ) {
                        let mut reply = if request.method() != "GET" {
                            let mut r = error(StatusCode::METHOD_NOT_ALLOWED, "Use GET.");
                            r.headers_mut()
                                .insert(header::ALLOW, HeaderValue::from_static("GET"));
                            r
                        } else if self.access.is_none() {
                            error(
                                StatusCode::FORBIDDEN,
                                "An authenticated local identity is required.",
                            )
                        } else if let Some(directory) =
                            self.catalog.ports.as_ref().filter(|_| !self.remote)
                        {
                            match self._state.lock().ok().and_then(|db| {
                                super::catalog::list_ports(
                                    directory,
                                    &db,
                                    &principal.selected,
                                    request.uri().path().ends_with("/ca.pem"),
                                )
                            }) {
                                Some(r) => r,
                                None => error(
                                    StatusCode::INTERNAL_SERVER_ERROR,
                                    "Internal Server Error",
                                ),
                            }
                        } else {
                            error(
                                StatusCode::NOT_IMPLEMENTED,
                                "Local ports open only when the simulator listens on 127.0.0.1 with authentication.",
                            )
                        };
                        reply.headers_mut().insert(
                            header::X_CONTENT_TYPE_OPTIONS,
                            HeaderValue::from_static("nosniff"),
                        );
                        return Self::service_headers(reply);
                    }
                    #[cfg(all(feature = "official-aws", not(target_family = "wasm")))]
                    if self.access.is_some()
                        && let Some(reply) = self.emulator_resources(&principal, &request)
                    {
                        return Self::service_headers(reply);
                    }
                    #[cfg(has_machines)]
                    if let Some(bound) = request.extensions_mut().remove() {
                        return self.terminal(&bound, request);
                    }
                    #[cfg(has_machines)]
                    if let Some(vm) = &self.vm
                        && request.uri().path().starts_with(crate::vm::PATH)
                    {
                        let operator = principal.is_operator();
                        return Self::service_headers(vm.capabilities(operator, request));
                    }
                    #[cfg(feature = "aws")]
                    if let Some(control) = super::catalog::control(request.uri().path()) {
                        return Self::service_headers(self.operate(control, &principal, &request));
                    }
                    #[cfg(feature = "aws")]
                    if let Some(sink) = super::catalog::sink(request.uri().path()) {
                        return Self::service_headers(self.inspect(sink, &principal, &request));
                    }
                    #[cfg(has_machines)]
                    if let Some(reply) = self.data_channel(&mut request) {
                        return reply;
                    }
                    #[cfg(has_machines)]
                    if let Some(vm) = &self.vm
                        && super::cloudshell::asked(&request)
                    {
                        let visitor = request.extensions_mut().remove();
                        if let Some(reply) = vm.cloudshell(visitor, &mut request) {
                            return Self::service_headers(reply);
                        }
                    }
                    if let Some(reply) = super::cloudshell::unavailable(&request) {
                        return Self::service_headers(reply);
                    }
                    #[cfg(has_aws)]
                    if super::management::iam_path(request.uri().path()) {
                        let Ok(mut db) = self._state.lock() else {
                            return error(
                                StatusCode::INTERNAL_SERVER_ERROR,
                                "Internal Server Error",
                            );
                        };
                        return Self::service_headers(super::identity::handle(
                            &mut db,
                            &principal.selected,
                            &request,
                        ));
                    }
                    #[cfg(all(feature = "console", not(target_family = "wasm")))]
                    if let Some(reply) = tenka_sim_web::docs::catalog(&request) {
                        return Self::service_headers(reply);
                    }
                    #[cfg(all(
                        feature = "azure",
                        feature = "console",
                        not(target_family = "wasm")
                    ))]
                    if request.uri().path() == "/_simulator/docs/azure-queue/openapi.json" {
                        return tenka_sim_web::docs::queue_reference(
                            &request,
                            access::queue_owner(
                                &principal.selected,
                                principal.console_scope.is_some(),
                            ),
                        );
                    }
                    if request.uri().path() == "/_simulator/v1/capabilities" {
                        if request.method() != "GET" {
                            return Self::service_headers(
                                http::Response::builder()
                                    .status(StatusCode::METHOD_NOT_ALLOWED)
                                    .body(Vec::new())
                                    .unwrap(),
                            );
                        }
                        // Operators may choose an exercise identity. An empty
                        // selection tells the console to show the operator.
                        let selected = if principal.is_operator()
                            && request
                                .headers()
                                .get("x-simulator-principal")
                                .is_none_or(|s| s.is_empty())
                        {
                            ""
                        } else {
                            &principal.selected
                        };
                        // Only register services once they can handle requests.
                        // Compiled components alone do not imply support.
                        let mut capabilities = serde_json::json!({
                            "protocolVersion": "2026-11-03",
                            "simulatorVersion": env!("CARGO_PKG_VERSION"),
                            "principal": selected,
                            "identitySelection": principal.is_operator(),
                            "persistence": if self.persistent { "file" } else { "memory" },
                            "providers": self.providers.names(),
                            "services": {},
                            "cloudStorage": {}
                        });
                        #[cfg(has_services)]
                        self.describe_services(&principal, &mut capabilities);
                        #[cfg(all(feature = "official-aws", not(target_family = "wasm")))]
                        self.describe_emulator(&principal, &mut capabilities);
                        #[cfg(has_machines)]
                        let launches = principal.is_operator()
                            && access::operator(&principal.selected)
                            && principal.console_scope.is_none()
                            && request
                                .extensions()
                                .get::<std::net::SocketAddr>()
                                .is_some_and(|peer| peer.ip().to_canonical().is_loopback());
                        #[cfg(feature = "aws")]
                        if self
                            .tag_setting
                            .as_ref()
                            .is_some_and(|form| form.admits(&principal, &request))
                        {
                            capabilities["services"]["catalog"]["ecrTagMutabilityProfile"] =
                                images::setting::PROFILE.into();
                        }
                        if let Some(scope) = principal.console_scope {
                            capabilities["consoleScope"] = serde_json::json!(scope);
                        }
                        #[cfg(has_machines)]
                        if let Some(vm) = &self.vm {
                            vm.describe(launches, &mut capabilities);
                        }
                        let mut body = capabilities.to_string().into_bytes();
                        body.push(b'\n');
                        return Self::service_headers(
                            http::Response::builder()
                                .header(header::CONTENT_TYPE, "application/json")
                                .body(body)
                                .unwrap(),
                        );
                    }
                    request
                        .extensions_mut()
                        .insert(std::sync::Arc::new(principal));
                }
                Err(reply) => return reply,
            }
        }
        #[cfg(all(feature = "console", not(target_family = "wasm")))]
        {
            if login {
                *request.uri_mut() = http::Uri::from_static("/_simulator/console/");
                request.headers_mut().remove("sec-fetch-site");
            }
            if request.uri().path() == "/_simulator/console"
                || request.uri().path().starts_with("/_simulator/console/")
                || request.uri().path() == "/_simulator/docs"
                || request.uri().path().starts_with("/_simulator/docs/")
                || tenka_sim_web::landing::handles(request.uri().path())
            {
                let mut bytes = [0; 30];
                if self.host.random(&mut bytes).is_err() {
                    return error(StatusCode::INTERNAL_SERVER_ERROR, "Internal Server Error");
                }
                request
                    .extensions_mut()
                    .insert(tenka_sim_web::console::StyleNonce(bytes));
                if let Some(response) = tenka_sim_web::console::serve(&request)
                    .or_else(|| tenka_sim_web::docs::serve(&request))
                    .or_else(|| tenka_sim_web::landing::serve(&request))
                {
                    return response;
                }
            }
        }
        let path = request.uri().path();
        #[cfg(feature = "aws-cloudfront")]
        let delivery = path.starts_with(tenka_sim_aws::cloudfront::DELIVERY);
        #[cfg(not(feature = "aws-cloudfront"))]
        let delivery = false;
        if path.starts_with(PREFIX)
            || delivery
            || (!path.starts_with("/_simulator/") && self.providers.names().contains(&"aws"))
        {
            return self.provide(request);
        }
        // Unmatched management routes use the same 404 as the Go HTTP mux.
        // Paths owned by the provider registry keep their protocol response.
        if path.starts_with("/_simulator/") && path != "/_simulator/health" {
            return Self::service_headers(error(StatusCode::NOT_FOUND, "404 page not found"));
        }
        Self::service_headers(handle_public(&request))
    }

    /// The request has an authenticated actor.
    fn provide(&self, request: Request<Vec<u8>>) -> Reply {
        let google = request
            .uri()
            .path()
            .strip_prefix(PREFIX)
            .and_then(|p| p.strip_prefix("gcp"))
            .and_then(tenka_sim_rules::registry::google_service);
        Self::service_headers(match self.providers.route(request) {
            Ok((Provider::External(handler), request)) => handler(request),
            #[cfg(has_services)]
            Ok((Provider::Builtin(provider), mut request)) => {
                let Some(actor) = request
                    .extensions()
                    .get::<std::sync::Arc<super::Principal>>()
                    .cloned()
                else {
                    return error(StatusCode::UNAUTHORIZED, "Unauthorized");
                };
                #[cfg(feature = "aws")]
                if *provider == "aws" && mqtt::opens(&request) {
                    return self.open_mqtt(&actor, &mut request);
                }
                match self.dispatch_services(provider, &actor, &mut request) {
                    Ok(response) => response,
                    Err(_) => {
                        return error(StatusCode::INTERNAL_SERVER_ERROR, "Internal Server Error");
                    }
                }
            }
            Err(missing) => google.map_or_else(|| missing.response(), missing_google_service),
        })
    }

    /// Who a request without a login acts as.
    fn development_principal(headers: &http::HeaderMap) -> String {
        let requested = headers
            .get("x-simulator-principal")
            .map(|v| v.as_bytes())
            .unwrap_or_default();
        access::select(tenka_sim_rules::policy::ADMINISTRATOR, requested, false)
            .expect("operator selection")
    }

    fn signed_object(headers: &http::HeaderMap) -> bool {
        headers.contains_key("x-amz-request-id")
            && headers.get(header::VARY).is_some_and(|v| {
                v == "Authorization, Cookie, X-Simulator-Principal, X-Simulator-Token"
            })
    }

    fn service_headers<T>(mut reply: Response<T>) -> Response<T> {
        let headers = reply.headers_mut();
        if !Self::signed_object(headers) {
            headers
                .entry(header::CACHE_CONTROL)
                .or_insert(HeaderValue::from_static("no-store"));
        }
        headers.insert("x-tenkacloud-simulator", HeaderValue::from_static("true"));
        headers.insert(
            header::REFERRER_POLICY,
            HeaderValue::from_static("no-referrer"),
        );
        headers.entry(header::CONTENT_SECURITY_POLICY).or_insert(HeaderValue::from_static("default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data: blob:; font-src 'self' data:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'; sandbox allow-scripts allow-same-origin allow-downloads allow-forms"));
        reply
    }
}

#[cfg(all(test, not(target_family = "wasm")))]
mod tests {
    use super::*;
    use crate::NativeHost;

    #[cfg(all(feature = "aws", feature = "python"))]
    #[test]
    fn aws_gateway_route_order_and_decoded_provider_leaf() {
        let host = NativeHost::default();
        let db = schema::memory(&Default::default(), &host).unwrap();
        let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
        let call = |path: &str, auth: &str, target: &str, expected: &str| {
            let reply = sim.handle(
                Request::post(path)
                    .header(header::HOST, "127.0.0.1:9000")
                    .header(header::AUTHORIZATION, auth)
                    .header("x-amz-target", target)
                    .body(Vec::new())
                    .unwrap(),
            );
            let body = String::from_utf8_lossy(reply.body());
            assert!(body.contains(expected), "{path}: {body}");
        };
        // Explicit SimpleDB selection must not displace earlier native routes.
        for (scope, expected) in [
            ("sts", "Use root POST with STS Query parameters."),
            ("logs", "Use JSON 1.1 root POST without query parameters."),
            ("iam", "Use root POST with IAM Query parameters."),
        ] {
            let response = sim.handle(
                Request::post("/invalid")
                    .header(header::HOST, "127.0.0.1:9000")
                    .header("x-simulator-service", "sdb")
                    .header(
                        header::AUTHORIZATION,
                        format!("Credential=local/date/us-east-1/{scope}/aws4_request"),
                    )
                    .body(Vec::new())
                    .unwrap(),
            );
            assert_eq!(response.status(), 400);
            assert!(
                String::from_utf8_lossy(response.body()).contains(expected),
                "{scope}"
            );
        }
        let path = "/_simulator/providers/aws/%5Fexecute-api/invalid";
        call(
            path,
            "Credential=local/date/us-east-1/sts/aws4_request",
            "Logs_20140328.DescribeLogGroups",
            "Use root POST with STS Query parameters.",
        );
        call(
            path,
            "",
            "Logs_20140328.DescribeLogGroups",
            "Use JSON 1.1 root POST without query parameters.",
        );
        call(path, "", "", "Use a local regional API stage path.");
        call(
            "/_lambda-url/invalid",
            "Credential=local/date/us-east-1/apigateway/aws4_request",
            "",
            "Use dummy TCSIM credentials for this service.",
        );
        call(
            "/_lambda-url/invalid",
            "",
            "",
            "Use an HTTP method and /_lambda-url/",
        );
    }

    #[cfg(feature = "aws")]
    #[test]
    fn empty_queue_waits_without_an_async_runtime() {
        let host = NativeHost::default();
        let db = schema::memory(&Default::default(), &host).unwrap();
        let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
        let call = |op: &str, data: serde_json::Value| {
            let reply = sim.handle(
                Request::post("/")
                    .header(header::HOST, "127.0.0.1:9000")
                    .header(header::CONTENT_TYPE, "application/x-amz-json-1.0")
                    .header("x-amz-target", format!("AmazonSQS.{op}"))
                    .header("x-simulator-region", "us-east-1")
                    .body(serde_json::to_vec(&data).unwrap())
                    .unwrap(),
            );
            assert_eq!(reply.status(), StatusCode::OK);
            serde_json::from_slice::<serde_json::Value>(reply.body()).unwrap()
        };
        let queue = call("CreateQueue", serde_json::json!({"QueueName":"local-sync"}));
        let start = sim.host.elapsed();
        let empty = call(
            "ReceiveMessage",
            serde_json::json!({"QueueUrl":queue["QueueUrl"], "WaitTimeSeconds":1}),
        );
        assert_eq!(empty, serde_json::json!({}));
        assert!(sim.host.elapsed() - start >= std::time::Duration::from_secs(1));
    }

    #[cfg(feature = "aws")]
    #[test]
    fn simpledb_select_counts_connection_wait_and_recovers() {
        use std::time::Duration;
        let host = NativeHost::default();
        let db = schema::memory(&Default::default(), &host).unwrap();
        let token = "a".repeat(64);
        let sim = std::sync::Arc::new(Simulator::new(host, &token, db).unwrap());
        let call = |fields: &str| {
            Request::post("/")
                .header(header::HOST, "localhost")
                .header("x-simulator-token", &token)
                .header("x-simulator-service", "sdb")
                .header(header::CONTENT_TYPE, "application/x-www-form-urlencoded")
                .body(format!("Version=2009-04-15&{fields}").into_bytes())
                .unwrap()
        };
        assert_eq!(
            sim.handle(call("Action=CreateDomain&DomainName=Sample"))
                .status(),
            200
        );
        let select = || call("Action=Select&SelectExpression=select+%2A+from+Sample");
        let (send, recv) = std::sync::mpsc::channel();
        let runtime = tokio::runtime::Builder::new_current_thread()
            .build()
            .unwrap();
        let held = sim._state.lock().unwrap();
        let worker = sim.clone();
        let query = select();
        let job = runtime.spawn_blocking(move || {
            let start = worker.host.elapsed();
            let reply = worker.handle(query);
            send.send((reply, worker.host.elapsed() - start)).unwrap();
        });
        let result = recv.recv_timeout(Duration::from_secs(7));
        drop(held);
        runtime.block_on(job).unwrap();
        let (reply, elapsed) = result.expect("Select blocked on the database");
        assert!(elapsed >= Duration::from_secs(5));
        assert_eq!(reply.status(), 408);
        let body = std::str::from_utf8(reply.body()).unwrap();
        assert!(body.contains("<Code>QueryTimeout</Code>"));
        assert!(!body.contains("<Item>") && !body.contains("<NextToken>"));
        assert_eq!(sim.handle(select()).status(), 200);
    }

    #[cfg(feature = "aws-codeconnections")]
    #[test]
    fn catalog_create_reopen_and_delete() {
        use serde_json::{Value, json};
        let dir = tempfile::tempdir().unwrap();
        let start = || {
            let host = NativeHost::default();
            let db =
                schema::open(&dir.path().join("catalog.db"), &Default::default(), &host).unwrap();
            Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap()
        };
        let call = |sim: &Simulator<NativeHost>, op: &str, input: Value| {
            let reply = sim.handle(
                Request::post("/")
                    .header(header::HOST, "127.0.0.1:9000")
                    .header(header::CONTENT_TYPE, "application/x-amz-json-1.0")
                    .header("x-amz-target", format!("CodeConnections_20231201.{op}"))
                    .header("x-simulator-region", "us-east-1")
                    .body(serde_json::to_vec(&input).unwrap())
                    .unwrap(),
            );
            assert_eq!(
                reply.status(),
                200,
                "{op}: {}",
                String::from_utf8_lossy(reply.body())
            );
            serde_json::from_slice::<Value>(reply.body()).unwrap()
        };
        let sim = start();
        let created = call(
            &sim,
            "CreateConnection",
            json!({"ConnectionName":"sample","ProviderType":"GitHub"}),
        );
        let input = json!({"ConnectionArn":created["ConnectionArn"]});
        assert_eq!(
            call(&sim, "GetConnection", input.clone())["Connection"]["ConnectionStatus"],
            "PENDING"
        );
        drop(sim);
        let sim = start()
            .with_code_connections(["sample".to_owned()].into())
            .unwrap();
        assert_eq!(
            call(&sim, "GetConnection", input.clone())["Connection"]["ConnectionStatus"],
            "AVAILABLE"
        );
        call(&sim, "DeleteConnection", input);
        assert_eq!(
            call(&sim, "ListConnections", json!({}))["Connections"],
            json!([])
        );
    }

    #[cfg(feature = "sakura")]
    #[test]
    fn sakura_directory_requires_explicit_bound_scope() {
        let scope = schema::Sakura {
            environment: "local",
            project: "practice",
            zone: "is1a",
            owner: "learner",
        };
        let host = NativeHost::default();
        let db = schema::memory(
            &schema::Options {
                sakura: Some(scope),
                ..Default::default()
            },
            &host,
        )
        .unwrap();
        let token = "a".repeat(64);
        let sim = Simulator::new(host, &token, db).unwrap();
        let get = |sim: &Simulator<NativeHost>, owner: &str, marker: &str| {
            sim.handle(
                Request::get(
                    "/_simulator/providers/sakura/cloud/zone/is1a/api/cloud/1.1/zone/31001",
                )
                .header(header::HOST, "localhost")
                .header("x-simulator-token", &token)
                .header("x-simulator-principal", owner)
                .header(header::AUTHORIZATION, marker)
                .body(vec![])
                .unwrap(),
            )
        };
        use base64::{Engine, engine::general_purpose::STANDARD};
        // Public local protocol marker from docs/sakura.md.
        let encoded = STANDARD.encode(format!("{}:{}", "TCSIMSAKURA", "dummy-local-only"));
        let marker = format!("Basic {encoded}");
        let marker = marker.as_str();
        assert_eq!(get(&sim, "learner", marker).status(), 404);
        let sim = sim.with_sakura(Some(scope)).unwrap();
        assert_eq!(get(&sim, "other", marker).status(), 403);
        assert_eq!(get(&sim, "learner", "").status(), 401);
        let reply = get(&sim, "learner", marker);
        assert_eq!(reply.status(), 200);
        let zone: serde_json::Value = serde_json::from_slice(reply.body()).unwrap();
        assert_eq!(zone["Zone"]["Name"], "is1a");
    }

    #[cfg(feature = "gcp-cloudsql")]
    #[test]
    fn cloud_sql_provider_owns_its_methods() {
        let host = NativeHost::default();
        let db = schema::memory(&Default::default(), &host).unwrap();
        let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
        let get = |path: &str| {
            sim.handle(
                Request::get(path)
                    .header(header::HOST, "127.0.0.1:9000")
                    .body(Vec::new())
                    .unwrap(),
            )
        };
        let caps = get("/_simulator/v1/capabilities");
        let value: serde_json::Value = serde_json::from_slice(caps.body()).unwrap();
        assert_eq!(value["gcpCloudSQL"]["methods"].as_array().unwrap().len(), 9);
        assert_eq!(
            get("/_simulator/providers/gcp/sqladmin/v1/projects/tenkacloud-local/instances")
                .status(),
            200
        );
        let unknown = get("/_simulator/providers/gcp/sqladmin/v1/unknown");
        assert_eq!(unknown.status(), 501);
        assert!(String::from_utf8_lossy(unknown.body()).contains("notImplemented"));
        assert_eq!(get("/_simulator/providers/gcp/other").status(), 404);
    }

    #[cfg(feature = "gcp-bigquery")]
    #[test]
    fn bigquery_reads_project_datasets_through_http() {
        let host = NativeHost::default();
        let db = schema::memory(&Default::default(), &host).unwrap();
        for (project, id) in [
            ("tenkacloud-local", "z"),
            ("tenkacloud-local", "_hidden"),
            ("other", "b"),
            ("tenkacloud-local", "a"),
        ] {
            db.execute(
                "INSERT INTO gcp_bigquery_datasets(project,id,location,body,created,modified)
                 VALUES(?,?,'EU',?,1234,1234)",
                [
                    project,
                    id,
                    r#"{"friendlyName":"Sample","description":"Synthetic data"}"#,
                ],
            )
            .unwrap();
        }
        let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
        let caps = sim.handle(
            Request::get("/_simulator/v1/capabilities")
                .header(header::HOST, "127.0.0.1:9000")
                .body(Vec::new())
                .unwrap(),
        );
        let advertised: serde_json::Value = serde_json::from_slice(caps.body()).unwrap();
        assert_eq!(
            advertised["gcpBigQuery"]["methods"],
            serde_json::json!([
                "datasets.insert",
                "datasets.get",
                "datasets.list",
                "datasets.patch",
                "datasets.delete",
                "tables.insert",
                "tables.get",
                "tables.list",
                "tables.patch",
                "tables.delete",
                "tabledata.insertAll",
                "tabledata.list"
            ])
        );
        let get = |path: &str, status: u16| {
            let response = sim.handle(
                Request::get(format!(
                    "/_simulator/providers/gcp/bigquery/v2/projects/{path}"
                ))
                .header(header::HOST, "127.0.0.1:9000")
                .body(Vec::new())
                .unwrap(),
            );
            assert_eq!(response.status(), status, "{path}");
            serde_json::from_slice::<serde_json::Value>(response.body()).unwrap()
        };
        assert_eq!(
            get("tenkacloud-local/datasets?maxResults=0", 200),
            serde_json::json!({"kind":"bigquery#datasetList"})
        );
        let first = get("tenkacloud-local/datasets?maxResults=1", 200);
        assert_eq!(first["datasets"][0]["id"], "tenkacloud-local:a");
        assert!(first["datasets"][0].get("description").is_none());
        let token = first["nextPageToken"].as_str().unwrap();
        assert_eq!(token, "ZGF0YXNldHMKYQ");
        let last = get(&format!("tenkacloud-local/datasets?pageToken={token}"), 200);
        assert_eq!(last["datasets"].as_array().unwrap().len(), 1);
        assert_eq!(last["datasets"][0]["id"], "tenkacloud-local:z");
        assert!(last.get("nextPageToken").is_none());
        let all = get("tenkacloud-local/datasets?all=true", 200);
        assert_eq!(all["datasets"].as_array().unwrap().len(), 3);
        let detail = get("tenkacloud-local/datasets/a", 200);
        assert_eq!(detail["friendlyName"], "Sample");
        assert_eq!(detail["description"], "Synthetic data");
        assert_eq!(detail["location"], "EU");
        assert_eq!(
            get("tenkacloud-local/datasets/b", 404)["error"]["message"],
            "Not found: Dataset tenkacloud-local:b"
        );
        assert_eq!(
            get("other/datasets", 403)["error"]["errors"][0]["reason"],
            "accessDenied"
        );
        get("tenkacloud-local/datasets?maxResults=bad", 400);
        assert_eq!(
            get("tenkacloud-local/datasets/a/tables", 200)["totalItems"],
            0
        );
        get(
            "tenkacloud-local/datasets/a/tables/example/unsupported",
            501,
        );
    }

    #[test]
    fn unbundled_google_service_is_distinct_from_an_unknown_path() {
        let host = NativeHost::default();
        let db = schema::memory(&Default::default(), &host).unwrap();
        let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
        let get = |path: &str| {
            sim.handle(
                Request::get(path)
                    .header(header::HOST, "127.0.0.1:9000")
                    .body(Vec::new())
                    .unwrap(),
            )
        };
        let reply = get("/_simulator/providers/gcp/bigquery/v2/projects");
        assert_eq!(reply.status(), 501);
        let value: serde_json::Value = serde_json::from_slice(reply.body()).unwrap();
        assert_eq!(value["error"]["status"], "UNIMPLEMENTED");
        assert!(
            value["error"]["message"]
                .as_str()
                .unwrap()
                .contains("bigquery")
        );
        #[cfg(not(feature = "gcp-bigquery"))]
        for path in [
            "datasets",
            "datasets/a",
            "datasets/a/tables",
            "datasets/a/tables/example",
            "datasets/a/tables/example/data",
        ] {
            let reply = get(&format!(
                "/_simulator/providers/gcp/bigquery/v2/projects/tenkacloud-local/{path}"
            ));
            assert_eq!(reply.status(), 501);
        }
        // Batches are never served. The rest is missing only without Cloud Storage.
        let mut missing = vec!["/batch/storage/v1"];
        if cfg!(not(feature = "gcp-storage")) {
            missing.extend(["/upload/storage/v1/b", "/download/storage/v1/b"]);
        }
        for path in missing {
            let reply = get(&format!("/_simulator/providers/gcp{path}"));
            assert_eq!(reply.status(), 501);
            assert!(String::from_utf8_lossy(reply.body()).contains("storage"));
        }
        assert_eq!(get("/_simulator/providers/gcp/upload/other").status(), 404);
        assert_eq!(get("/_simulator/providers/gcp/other").status(), 404);
    }

    #[test]
    fn local_development_has_no_login_and_cannot_be_exposed() {
        let create = |address: &str| {
            let host = NativeHost::default();
            let db = schema::memory(&Default::default(), &host).unwrap();
            Simulator::development(host, address.parse().unwrap(), db)
        };
        assert!(create("0.0.0.0:9000").is_err());
        let sim = create("127.0.0.1:9000").unwrap();
        let get = |path: &str| {
            sim.handle(
                Request::get(path)
                    .header(header::HOST, "127.0.0.1:9000")
                    .body(vec![])
                    .unwrap(),
            )
        };
        assert_eq!(get("/_simulator/health").status(), StatusCode::OK);
        let login = get("/_simulator/login");
        assert_eq!(login.status(), StatusCode::NOT_FOUND);
        assert!(!login.headers().contains_key("x-simulator-authentication"));
        assert!(sim.with_remote_host(true).is_err());
    }

    #[test]
    fn development_uses_inner_origin_and_fetch_checks() {
        let host = NativeHost::default();
        let db = schema::memory(&Default::default(), &host).unwrap();
        let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
        let get = |path, origin, site| {
            sim.handle(
                Request::get(path)
                    .header(header::HOST, "127.0.0.1:9000")
                    .header(header::ORIGIN, origin)
                    .header("sec-fetch-mode", "navigate")
                    .header("sec-fetch-dest", "document")
                    .header("sec-fetch-site", site)
                    .body(Vec::new())
                    .unwrap(),
            )
        };
        let health = "/_simulator/health";
        for origin in [
            "",
            "HTTP://127.0.0.1:9000",
            "https://127.0.0.1:9000",
            "https://127.0.0.1:9000/path?x=1",
            "http://127.0.0.1:9000/?a=%no",
        ] {
            assert_eq!(get(health, origin, "same-origin").status(), 200, "{origin}");
        }
        for origin in [
            "null",
            "https://other",
            "https://127.0.0.1",
            "ftp://127.0.0.1:9000",
            "http://127.0.0.1:9000/%no",
            "http://127.0.0.1:9000/#%no",
        ] {
            let reply = get(health, origin, "cross-site");
            assert_eq!(reply.status(), 403, "{origin}");
            assert_eq!(reply.body(), b"Cross-origin requests are not allowed\n");
            assert_eq!(reply.headers()["x-tenkacloud-simulator"], "true");
            assert_eq!(reply.headers()[header::REFERRER_POLICY], "no-referrer");
        }
        let reply = get("/_simulator/login", "", "cross-site");
        assert_eq!(reply.status(), 403);
        assert_eq!(reply.body(), b"Cross-site requests are not allowed\n");
        assert!(!reply.headers().contains_key("x-simulator-authentication"));
    }

    #[cfg(feature = "aws")]
    #[test]
    fn private_topology_is_opt_in_and_incompatible_with_remote_in_either_order() {
        let local = || {
            let host = NativeHost::default();
            let db = schema::memory(&Default::default(), &host).unwrap();
            Simulator::new(host, &"a".repeat(64), db).unwrap()
        };
        let sim = local();
        assert!(!sim.catalog.validate_topology);
        let sim = sim.with_rds_private_postgres_topology(true).unwrap();
        assert!(sim.catalog.validate_topology);
        assert!(sim.with_remote_host(true).is_err());
        assert!(
            local()
                .with_remote_host(true)
                .unwrap()
                .with_rds_private_postgres_topology(true)
                .is_err()
        );
        let host = NativeHost::default();
        let db = schema::memory(&Default::default(), &host).unwrap();
        let sim = Simulator::development(host, "127.0.0.1:0".parse().unwrap(), db).unwrap();
        assert!(sim.with_rds_private_postgres_topology(true).is_err());
    }

    #[cfg(feature = "aws")]
    #[test]
    fn catalog_admission_selects_policy_and_audits_after_dispatch() {
        let host = NativeHost::default();
        let db = schema::memory(&Default::default(), &host).unwrap();
        let token = "a".repeat(64);
        let sim = Simulator::new(host, &token, db).unwrap();
        let call = |key: &str, user: &str, service: &str| {
            sim.handle(
                Request::builder()
                    .method("POST")
                    .uri("/")
                    .header(header::HOST, "localhost")
                    .header("x-amz-target", "Textract.ListAdapters")
                    .header("x-simulator-token", key)
                    .header("x-simulator-principal", user)
                    .header("x-simulator-service", service)
                    .body(b"{}".to_vec())
                    .unwrap(),
            )
        };
        assert_eq!(call("", "", "").status(), 401);
        assert_eq!(call(&token, "", "").status(), 200);
        assert_eq!(call(&token, "catalog-nobody", "").status(), 403);
        assert_ne!(call(&token, "", "ec2").status(), 200);
        let db = sim._state.lock().unwrap();
        let mut stmt = db
            .prepare(
                "SELECT username FROM aws_cloudtrail_events WHERE name='ListAdapters' ORDER BY seq",
            )
            .unwrap();
        let users = stmt
            .query_map([], |r| r.get::<_, String>(0))
            .unwrap()
            .collect::<Result<Vec<_>, _>>()
            .unwrap();
        assert_eq!(users, ["simulator-admin", "catalog-nobody"]);
    }

    #[test]
    fn only_registered_subtrees_redirect_after_authentication() {
        let host = NativeHost::default();
        let db = schema::memory(&Default::default(), &host).unwrap();
        let token = "a".repeat(64);
        let sim = Simulator::new(host, &token, db).unwrap();
        let call = |method: &str, path: &str, key: &str, origin: &str| {
            sim.handle(
                Request::builder()
                    .method(method)
                    .uri(format!("/_simulator/{path}"))
                    .header(header::HOST, "localhost")
                    .header(header::ORIGIN, origin)
                    .header("x-simulator-token", key)
                    .body(Vec::new())
                    .unwrap(),
            )
        };
        assert_eq!(call("GET", "providers", "", "").status(), 401);
        assert_eq!(
            call("GET", "providers", &token, "https://localhost").status(),
            403
        );
        for path in ["providers", "cloudfront/distributions", "cognito/pools"] {
            let reply = call("GET", path, &token, "");
            assert_eq!(reply.status(), 307);
            assert_eq!(
                reply.headers()[header::LOCATION],
                format!("/_simulator/{path}/")
            );
        }
        let get = call("GET", "providers?x=1&y=2", &token, "");
        assert_eq!(
            get.headers()[header::LOCATION],
            "/_simulator/providers/?x=1&y=2"
        );
        assert_eq!(
            get.body(),
            b"<a href=\"/_simulator/providers/?x=1&amp;y=2\">Temporary Redirect</a>.\n\n"
        );
        for method in ["HEAD", "POST"] {
            let reply = call(method, "providers", &token, "");
            assert_eq!(reply.status(), 307);
            assert!(reply.body().is_empty());
            assert_eq!(
                reply.headers().contains_key(header::CONTENT_TYPE),
                method == "HEAD"
            );
        }
        for path in ["v1/iam", "v1/lambda", "v1/events"] {
            let reply = call("GET", path, &token, "");
            assert_eq!(reply.status(), 404);
            assert_eq!(reply.body(), b"404 page not found\n");
        }
    }

    #[test]
    fn only_authenticated_requests_reach_providers() {
        let host = NativeHost::default();
        let db = schema::memory(&Default::default(), &host).unwrap();
        let token = "a".repeat(64);
        let mut sim = Simulator::new(host, &token, db).unwrap();
        sim.register_provider("example", |req| {
            let actor = req
                .extensions()
                .get::<std::sync::Arc<super::super::Principal>>()
                .unwrap();
            assert!(actor.is_operator());
            Response::new(req.uri().to_string().into_bytes())
        })
        .unwrap();
        let request = |key: &str| {
            sim.handle(
                Request::get("/_simulator/providers/example/a%2Fb?q=1")
                    .header(header::HOST, "localhost")
                    .header("x-simulator-token", key)
                    .body(vec![])
                    .unwrap(),
            )
        };
        assert_eq!(request("").status(), StatusCode::UNAUTHORIZED);
        assert_eq!(request(&token).body(), b"/a%2Fb?q=1");
    }

    #[test]
    fn remote_mode_still_requires_authentication() {
        let host = NativeHost::default();
        let db = schema::memory(&Default::default(), &host).unwrap();
        let token = "a".repeat(64);
        let sim = Simulator::new(host, &token, db)
            .unwrap()
            .with_remote_host(true)
            .unwrap();
        let get = |host: &str, key: &str| {
            sim.handle(
                Request::get("/_simulator/health")
                    .header(header::HOST, host)
                    .header("x-simulator-token", key)
                    .body(vec![])
                    .unwrap(),
            )
            .status()
        };
        assert_eq!(get("192.0.2.1", ""), StatusCode::UNAUTHORIZED);
        assert_eq!(get("192.0.2.1", &token), StatusCode::OK);
        assert_eq!(get("example.com", &token), StatusCode::FORBIDDEN);
    }
}
