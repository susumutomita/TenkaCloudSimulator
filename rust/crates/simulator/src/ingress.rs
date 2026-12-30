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

#[cfg(feature = "aws")]
pub mod ports;
#[cfg(all(feature = "aws-lambda", target_family = "wasm"))]
mod worker;

type Reply = Response<Vec<u8>>;
enum Provider {
    #[cfg(feature = "aws-ssm")]
    Aws,
    External(Box<dyn Fn(Request<Vec<u8>>) -> Reply + Send + Sync>),
}

fn providers() -> Registry<Provider> {
    let registry = Registry::new("aws");
    #[cfg(feature = "aws-ssm")]
    let registry = {
        let mut registry = registry;
        registry
            .register("aws", Provider::Aws)
            .expect("unique provider");
        registry
    };
    registry
}
pub struct Simulator<H> {
    #[cfg(all(feature = "aws-lambda", target_family = "wasm"))]
    calls: std::cell::RefCell<worker::Calls>,
    providers: Registry<Provider>,
    host: H,
    #[cfg(any(feature = "aws", all(feature = "aws-lambda", target_family = "wasm")))]
    sequence: std::sync::atomic::AtomicU64,
    access: Option<Access>,
    remote: bool,
    persistent: bool,
    #[cfg(feature = "aws")]
    gateway_key: std::sync::OnceLock<[u8; 32]>,
    #[cfg(feature = "aws")]
    route_key: std::sync::OnceLock<[u8; 32]>,
    #[cfg(feature = "aws")]
    simpledb_key: std::sync::OnceLock<[u8; 32]>,
    #[cfg(feature = "aws")]
    connections: std::sync::Arc<tenka_sim_aws_catalog::connections::Connections>,
    #[cfg(feature = "aws")]
    ports: Option<tenka_sim_aws_catalog::ports::Directory>,
    #[cfg(feature = "aws")]
    quotas: std::sync::OnceLock<tenka_sim_aws_catalog::quota::History>,
    #[cfg(feature = "aws")]
    rds_private_postgres_topology: bool,
    #[cfg(feature = "aws-ssm")]
    ssm_key: Option<[u8; 32]>,
    #[cfg(any(
        all(feature = "aws", feature = "python", not(target_family = "wasm")),
        all(feature = "aws-lambda", target_family = "wasm")
    ))]
    lambda: tenka_sim_aws::lambda::Runtime,
    #[cfg(all(feature = "aws", feature = "python", not(target_family = "wasm")))]
    stack_wake: std::sync::atomic::AtomicBool,
    _state: std::sync::Arc<Mutex<schema::Database>>,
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

fn request_host(request: &Request<Vec<u8>>) -> &str {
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

fn validate_development(request: &Request<Vec<u8>>) -> Result<(), &'static str> {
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
    #[cfg(feature = "aws-ssm")]
    fn dispatch_ssm(
        &self,
        db: &mut schema::Database,
        actor: &super::Principal,
        request: &Request<Vec<u8>>,
    ) -> Reply {
        let session = request.extensions().get::<tenka_sim_aws::sdk::Session>();
        use tenka_sim_aws::parameters::Principal;
        let who = match session {
            Some(session) => Principal::Live(session, actor.console_scope.as_ref()),
            None => Principal::Local(&actor.selected),
        };
        if request
            .headers()
            .get("x-amz-target")
            .and_then(|v| v.to_str().ok())
            .is_some_and(tenka_sim_aws::documents::owns)
        {
            tenka_sim_aws::documents::handle(db, &self.host, who, request)
        } else {
            tenka_sim_aws::ssm::handle(db, &self.host, self.ssm_key.as_ref(), who, request)
        }
    }

    pub fn new(host: H, operator: &str, state: schema::Database) -> Result<Self, &'static str> {
        Ok(Self {
            #[cfg(all(feature = "aws-lambda", target_family = "wasm"))]
            calls: Default::default(),
            providers: providers(),
            #[cfg(any(feature = "aws", all(feature = "aws-lambda", target_family = "wasm")))]
            sequence: Default::default(),
            host,
            access: Some(Access::new(operator)?),
            remote: false,
            persistent: state.path().is_some_and(|path| !path.is_empty()),
            #[cfg(feature = "aws")]
            gateway_key: Default::default(),
            #[cfg(feature = "aws")]
            route_key: Default::default(),
            #[cfg(feature = "aws")]
            simpledb_key: Default::default(),
            #[cfg(feature = "aws")]
            connections: Default::default(),
            #[cfg(feature = "aws")]
            ports: None,
            #[cfg(feature = "aws")]
            quotas: Default::default(),
            #[cfg(feature = "aws")]
            rds_private_postgres_topology: false,
            #[cfg(feature = "aws-ssm")]
            ssm_key: None,
            #[cfg(any(
                all(feature = "aws", feature = "python", not(target_family = "wasm")),
                all(feature = "aws-lambda", target_family = "wasm")
            ))]
            lambda: Default::default(),
            #[cfg(all(feature = "aws", feature = "python", not(target_family = "wasm")))]
            stack_wake: std::sync::atomic::AtomicBool::new(true),
            _state: std::sync::Arc::new(Mutex::new(state)),
        })
    }
    #[cfg(not(target_family = "wasm"))]
    pub fn with_remote_host(mut self, enabled: bool) -> Result<Self, &'static str> {
        if enabled && self.access.is_none() {
            return Err("--unsafe-no-auth cannot be combined with --allow-remote");
        }
        #[cfg(feature = "aws")]
        if enabled && self.rds_private_postgres_topology {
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
            providers: providers(),
            #[cfg(any(feature = "aws", all(feature = "aws-lambda", target_family = "wasm")))]
            sequence: Default::default(),
            host,
            access: None,
            remote: false,
            persistent: state.path().is_some_and(|path| !path.is_empty()),
            #[cfg(feature = "aws")]
            gateway_key: Default::default(),
            #[cfg(feature = "aws")]
            route_key: Default::default(),
            #[cfg(feature = "aws")]
            simpledb_key: Default::default(),
            #[cfg(feature = "aws")]
            connections: Default::default(),
            #[cfg(feature = "aws")]
            ports: None,
            #[cfg(feature = "aws")]
            quotas: Default::default(),
            #[cfg(feature = "aws")]
            rds_private_postgres_topology: false,
            #[cfg(feature = "aws-ssm")]
            ssm_key: None,
            #[cfg(any(
                all(feature = "aws", feature = "python", not(target_family = "wasm")),
                all(feature = "aws-lambda", target_family = "wasm")
            ))]
            lambda: Default::default(),
            #[cfg(all(feature = "aws", feature = "python", not(target_family = "wasm")))]
            stack_wake: std::sync::atomic::AtomicBool::new(true),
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
        self.rds_private_postgres_topology = enabled;
        Ok(self)
    }

    #[cfg(feature = "aws")]
    pub fn with_code_connections(
        mut self,
        names: std::collections::BTreeSet<String>,
    ) -> Result<Self, &'static str> {
        let connections = tenka_sim_aws_catalog::connections::Connections(names);
        if !connections.0.is_empty() {
            let db = self._state.lock().map_err(|_| "state unavailable")?;
            connections
                .complete(&db)
                .map_err(|_| "cannot complete CodeConnections handshakes")?;
        }
        self.connections = std::sync::Arc::new(connections);
        Ok(self)
    }

    #[cfg(feature = "aws-ssm")]
    pub fn with_ssm_key(mut self, key: Option<[u8; 32]>) -> Result<Self, &'static str> {
        let db = self._state.lock().map_err(|_| "state unavailable")?;
        tenka_sim_aws::parameters::check_key(&db, key.as_ref())?;
        drop(db);
        self.ssm_key = key;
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
    pub fn check_targets(&self, stopping: impl Fn() -> bool) {
        let ctx = tenka_sim_aws::lambda::Context {
            runtime: &self.lambda,
            sequence: &self.sequence,
            state: &self._state,
            host: &self.host,
            principal: "",
            bound: false,
            key: self.ssm_key.as_ref(),
        };
        tenka_sim_aws::elb::check_targets(&ctx, stopping);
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
        let context = tenka_sim_aws::lambda::Context {
            runtime: &self.lambda,
            state: &self._state,
            sequence: &self.sequence,
            host: &self.host,
            principal: "",
            bound: false,
            key: self.ssm_key.as_ref(),
        };
        if tenka_sim_aws::cfn::driver::drive(&context, id, stopping).is_err() {
            self.host.log("Could not advance CloudFormation stack");
            self.stack_wake
                .store(true, std::sync::atomic::Ordering::Release);
        }
    }

    #[cfg(feature = "aws")]
    pub fn with_local_ports(
        mut self,
        directory: Option<tenka_sim_aws_catalog::ports::Directory>,
    ) -> Self {
        if self.access.is_some() && !self.remote {
            self.ports = directory;
        }
        self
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

    fn response_headers(mut reply: Reply, auth_header: bool) -> Reply {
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
    fn route(&self, mut request: Request<Vec<u8>>) -> Reply {
        if self.access.is_some() {
            if let Err((status, msg)) = validate(&request, self.remote) {
                return error(status, msg);
            }
            if let Some(reply) = self
                .access
                .as_ref()
                .and_then(|access| access.terminal_entry(&request))
            {
                return reply;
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
        let path = request.uri().path();
        let login =
            self.access.is_some() && request.method() == "GET" && path == "/_simulator/login";
        let asset = request.method() == "GET"
            && path.starts_with("/_simulator/console/")
            && (path.ends_with(".js") || path.ends_with(".css"));
        #[cfg(all(feature = "console", not(target_family = "wasm")))]
        let asset = asset || tenka_sim_web::landing::is_public(path);
        if !login && !asset {
            let actor = match &self.access {
                #[cfg(feature = "aws-ssm")]
                Some(access) => access.admit(&self.host, &mut request, &self._state),
                #[cfg(not(feature = "aws-ssm"))]
                Some(access) => access.handle(&self.host, &request),
                None => {
                    let admin = tenka_sim_rules::policy::ADMINISTRATOR;
                    let requested = request
                        .headers()
                        .get("x-simulator-principal")
                        .map(|v| v.as_bytes())
                        .unwrap_or_default();
                    Ok(super::Principal {
                        authenticated: admin.into(),
                        selected: access::select(admin, requested, false)
                            .expect("operator selection"),
                        console_scope: None,
                    })
                }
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
                        } else if let Some(directory) = self.ports.as_ref().filter(|_| !self.remote)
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
                    if let Some(reply) = super::cloudshell::unavailable(&request) {
                        return Self::service_headers(reply);
                    }
                    #[cfg(feature = "aws-ssm")]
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
                        #[cfg(feature = "aws-ssm")]
                        {
                            let types = if self.ssm_key.is_some() {
                                &["String", "StringList", "SecureString"][..]
                            } else {
                                &["String", "StringList"][..]
                            };
                            capabilities["services"]["ssm"] =
                                tenka_sim_aws::documents::ssm_capabilities(types);
                        }
                        #[cfg(feature = "aws")]
                        {
                            capabilities["services"]["catalog"] = super::catalog::capabilities();
                            capabilities["services"]["kms"] = tenka_sim_aws::kms::capabilities();
                            capabilities["services"]["autoscaling-plans"] =
                                tenka_sim_aws::plans::capabilities();
                            capabilities["services"]["dynamodb"] =
                                tenka_sim_aws::dynamodb::capabilities();
                            capabilities["services"]["cloudwatch"] =
                                tenka_sim_aws::monitoring::capabilities();
                            capabilities["services"]["elasticloadbalancing"] =
                                tenka_sim_aws::elb::capabilities();
                            capabilities["services"]["route53"] =
                                tenka_sim_aws::route53::capabilities();
                            capabilities["services"]["ec2"] = tenka_sim_aws::ec2::capabilities();
                            capabilities["services"]["iam"] = tenka_sim_aws::roles::capabilities();
                            capabilities["services"]["cloudformation"] =
                                tenka_sim_aws::cfn::capabilities();
                            capabilities["services"]["simpledb"] =
                                tenka_sim_aws::simpledb::capabilities();
                            capabilities["services"]["sns"] = tenka_sim_aws::sns::capabilities();
                            capabilities["services"]["sqs"] = tenka_sim_aws::sqs::capabilities();
                            capabilities["services"]["logs"] = tenka_sim_aws::logs::capabilities();
                            #[cfg(all(
                                feature = "aws",
                                feature = "python",
                                not(target_family = "wasm")
                            ))]
                            {
                                capabilities["services"]["lambda"] =
                                    tenka_sim_aws::lambda::capabilities();
                                capabilities["services"]["apigateway"] =
                                    tenka_sim_aws::apigateway::capabilities();
                                capabilities["services"]["logs"]["automaticLambdaDelivery"] =
                                    serde_json::json!(true);
                            }
                            capabilities["provider"] = serde_json::json!("aws");
                            capabilities["service"] = serde_json::json!("s3");
                            let operations = tenka_sim_aws::buckets::OPERATIONS;
                            capabilities["services"]["s3"] =
                                serde_json::json!({"operations":operations});
                            capabilities["operations"] = serde_json::json!(operations);
                        }
                        #[cfg(all(feature = "aws-lambda", target_family = "wasm"))]
                        {
                            capabilities["services"]["lambda"] =
                                tenka_sim_aws::lambda::capabilities();
                            capabilities["services"]["iam"] = tenka_sim_aws::roles::capabilities();
                            capabilities["services"]["logs"] = tenka_sim_aws::logs::capabilities();
                            capabilities["services"]["logs"]["automaticLambdaDelivery"] =
                                serde_json::json!(true);
                            #[cfg(not(feature = "aws"))]
                            {
                                capabilities["services"]["logs"]["cloudFormation"] =
                                    serde_json::json!(false);
                                capabilities["services"]["iam"]["instanceProfileCloudFormation"] =
                                    serde_json::json!(false);
                            }
                        }
                        if let Some(scope) = principal.console_scope {
                            capabilities["consoleScope"] = serde_json::json!(scope);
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
        if path.starts_with(PREFIX)
            || (!path.starts_with("/_simulator/") && self.providers.names().contains(&"aws"))
        {
            return Self::service_headers(match self.providers.route(request) {
                Ok((Provider::External(handler), request)) => handler(request),
                #[cfg(feature = "aws")]
                Ok((Provider::Aws, request)) => {
                    let Some(actor) = request
                        .extensions()
                        .get::<std::sync::Arc<super::Principal>>()
                    else {
                        return error(StatusCode::UNAUTHORIZED, "Unauthorized");
                    };
                    #[cfg(all(feature = "aws-lambda", target_family = "wasm"))]
                    if let Some(reply) = self.function(actor, &request) {
                        return Self::service_headers(reply);
                    }
                    if actor.console_scope.is_none() && tenka_sim_aws::dynamodb::matches(&request) {
                        let Ok(mut db) = self._state.lock() else {
                            return error(
                                StatusCode::INTERNAL_SERVER_ERROR,
                                "Internal Server Error",
                            );
                        };
                        return Self::service_headers(tenka_sim_aws::dynamodb::handle(
                            &mut db,
                            &self.host,
                            &actor.selected,
                            &request,
                        ));
                    }
                    if tenka_sim_aws::monitoring::matches(&request) {
                        let Ok(mut db) = self._state.lock() else {
                            return error(
                                StatusCode::INTERNAL_SERVER_ERROR,
                                "Internal Server Error",
                            );
                        };
                        return Self::service_headers(tenka_sim_aws::monitoring::handle(
                            &mut db,
                            &self.host,
                            &actor.selected,
                            actor.console_scope.is_some(),
                            &request,
                        ));
                    }
                    if tenka_sim_aws::ec2::matches(&request) {
                        let Ok(mut db) = self._state.lock() else {
                            return error(
                                StatusCode::INTERNAL_SERVER_ERROR,
                                "Internal Server Error",
                            );
                        };
                        return Self::service_headers(tenka_sim_aws::ec2::handle(
                            &mut db,
                            &self.host,
                            &actor.selected,
                            actor.console_scope.as_ref(),
                            &request,
                            &self.sequence,
                            tenka_sim_aws::ec2::RoutePages {
                                key: &self.route_key,
                                gateway_key: &self.gateway_key,
                                actor: [
                                    &actor.authenticated,
                                    &actor.selected,
                                    if actor.is_operator() {
                                        "operator"
                                    } else {
                                        "participant"
                                    },
                                ],
                            },
                        ));
                    }
                    if tenka_sim_aws::elb::matches(&request) {
                        #[cfg(all(feature = "python", not(target_family = "wasm")))]
                        if request.uri().path().starts_with("/_elb/")
                            && [
                                "authorization",
                                "x-simulator-service",
                                "x-simulator-region",
                                "x-simulator-principal",
                                "x-amz-target",
                                "x-amz-security-token",
                            ]
                            .iter()
                            .all(|key| request.headers().get_all(*key).iter().count() <= 1)
                        {
                            let ctx = tenka_sim_aws::lambda::Context {
                                runtime: &self.lambda,
                                sequence: &self.sequence,
                                state: &self._state,
                                host: &self.host,
                                principal: "",
                                bound: false,
                                key: self.ssm_key.as_ref(),
                            };
                            return Self::service_headers(tenka_sim_aws::elb::traffic(
                                &ctx, request,
                            ));
                        }
                        let Ok(mut db) = self._state.lock() else {
                            return error(
                                StatusCode::INTERNAL_SERVER_ERROR,
                                "Internal Server Error",
                            );
                        };
                        return Self::service_headers(tenka_sim_aws::elb::handle(
                            &mut db,
                            &self.host,
                            &actor.selected,
                            actor.console_scope.is_some(),
                            &request,
                            &self.sequence,
                        ));
                    }
                    if tenka_sim_aws::kms::matches(&request)
                        && !tenka_sim_aws::logs::matches(&request)
                    {
                        let Ok(mut db) = self._state.lock() else {
                            return error(
                                StatusCode::INTERNAL_SERVER_ERROR,
                                "Internal Server Error",
                            );
                        };
                        return Self::service_headers(tenka_sim_aws::kms::handle(
                            &mut db,
                            &self.host,
                            &actor.selected,
                            &request,
                        ));
                    }
                    if tenka_sim_aws::plans::matches(&request) {
                        let Ok(mut db) = self._state.lock() else {
                            return error(
                                StatusCode::INTERNAL_SERVER_ERROR,
                                "Internal Server Error",
                            );
                        };
                        return Self::service_headers(tenka_sim_aws::plans::handle(
                            &mut db,
                            &self.host,
                            &actor.selected,
                            actor.console_scope.is_some(),
                            &request,
                        ));
                    }
                    if actor.console_scope.is_none() && tenka_sim_aws::route53::matches(&request) {
                        let Ok(mut db) = self._state.lock() else {
                            return error(
                                StatusCode::INTERNAL_SERVER_ERROR,
                                "Internal Server Error",
                            );
                        };
                        return Self::service_headers(tenka_sim_aws::route53::handle(
                            &mut db,
                            &self.host,
                            &actor.selected,
                            &request,
                        ));
                    }
                    #[cfg(all(feature = "aws", feature = "python", not(target_family = "wasm")))]
                    {
                        let visit = request.uri().path().starts_with("/_lambda-url/")
                            && request
                                .headers()
                                .get("x-simulator-service")
                                .is_none_or(|h| h.is_empty());
                        let api = tenka_sim_aws::apigateway::matches(&request);
                        if !super::catalog::owns(&request)
                            && (visit || api || tenka_sim_aws::lambda::matches(&request))
                        {
                            let context = tenka_sim_aws::lambda::Context {
                                runtime: &self.lambda,
                                sequence: &self.sequence,
                                state: &self._state,
                                host: &self.host,
                                principal: &actor.selected,
                                bound: actor.console_scope.is_some(),
                                key: self.ssm_key.as_ref(),
                            };
                            return Self::service_headers(if visit {
                                context.visit(&request)
                            } else if api {
                                tenka_sim_aws::apigateway::handle(&context, &request)
                            } else {
                                context.handle(&request)
                            });
                        }
                    }
                    let Ok(mut db) = self._state.lock() else {
                        return error(StatusCode::INTERNAL_SERVER_ERROR, "Internal Server Error");
                    };
                    if let Some(reply) = tenka_sim_aws::query::sts(
                        &mut db,
                        &self.host,
                        self.access.as_ref().map(|a| &a.authority),
                        &request,
                        &self.sequence,
                    ) {
                        reply
                    } else if tenka_sim_aws::waf::matches(&request) {
                        tenka_sim_aws::waf::handle(
                            &mut db,
                            &self.host,
                            &actor.selected,
                            actor.console_scope.is_some(),
                            &request,
                        )
                    } else if actor.console_scope.is_none() && tenka_sim_aws::sns::matches(&request)
                    {
                        tenka_sim_aws::sns::handle(
                            &mut db,
                            &self.host,
                            &actor.selected,
                            &request,
                            &self.sequence,
                        )
                    } else if actor.console_scope.is_none() && super::catalog::owns(&request) {
                        let actor = actor.clone();
                        let mut request = request;
                        request.extensions_mut().insert(self.connections.clone());
                        if let Some(directory) = self.ports.clone() {
                            request.extensions_mut().insert(directory);
                        }
                        super::catalog::handle(
                            &db,
                            &self.host,
                            &actor.selected,
                            request,
                            &self.quotas,
                            self.rds_private_postgres_topology,
                        )
                        .unwrap_or_else(|| {
                            error(StatusCode::INTERNAL_SERVER_ERROR, "Internal Server Error")
                        })
                    } else if actor.console_scope.is_none()
                        && tenka_sim_aws::logs::matches(&request)
                    {
                        tenka_sim_aws::logs::handle(&mut db, &self.host, &actor.selected, &request)
                    } else if let Some(reply) = actor
                        .console_scope
                        .is_none()
                        .then(|| {
                            tenka_sim_aws::roles::http::handle(
                                &mut db,
                                &self.host,
                                &actor.selected,
                                &request,
                                &self.sequence,
                            )
                        })
                        .flatten()
                    {
                        reply
                    } else if tenka_sim_aws::simpledb::matches(&request) {
                        tenka_sim_aws::simpledb::handle(
                            &mut db,
                            &self.host,
                            &self.simpledb_key,
                            &actor.selected,
                            actor.console_scope.is_some(),
                            &request,
                        )
                    } else if let Some(reply) = actor
                        .console_scope
                        .is_none()
                        .then(|| {
                            tenka_sim_aws::cfn::handle(
                                &mut db,
                                &self.host,
                                &actor.selected,
                                !actor.is_operator(),
                                &request,
                            )
                        })
                        .flatten()
                    {
                        #[cfg(all(
                            feature = "aws",
                            feature = "python",
                            not(target_family = "wasm")
                        ))]
                        if reply
                            .extensions()
                            .get::<tenka_sim_aws::cfn::StackChanged>()
                            .is_some()
                        {
                            self.stack_wake
                                .store(true, std::sync::atomic::Ordering::Release);
                        }
                        reply
                    } else if actor.console_scope.is_none() && tenka_sim_aws::sqs::matches(&request)
                    {
                        drop(db);
                        tenka_sim_aws::sqs::handle(
                            &self._state,
                            &self.host,
                            &actor.selected,
                            &request,
                        )
                    } else if request
                        .headers()
                        .get("x-amz-target")
                        .is_some_and(|v| v.as_bytes().starts_with(b"AmazonSSM."))
                    {
                        self.dispatch_ssm(&mut db, actor, &request)
                    } else if actor.console_scope.is_some() {
                        error(
                            StatusCode::FORBIDDEN,
                            "Request outside console session scope",
                        )
                    } else {
                        tenka_sim_aws::buckets::handle(
                            &mut db,
                            &self.host,
                            &actor.selected,
                            "us-east-1",
                            &request,
                        )
                        .unwrap_or_else(|| handle_public(&request))
                    }
                }
                #[cfg(all(feature = "aws-ssm", not(feature = "aws")))]
                Ok((Provider::Aws, request)) => {
                    let Some(actor) = request
                        .extensions()
                        .get::<std::sync::Arc<super::Principal>>()
                    else {
                        return error(StatusCode::UNAUTHORIZED, "Unauthorized");
                    };
                    #[cfg(all(feature = "aws-lambda", target_family = "wasm"))]
                    {
                        if let Some(reply) = self.function(actor, &request) {
                            return Self::service_headers(reply);
                        }
                        if actor.console_scope.is_none() {
                            let Ok(mut db) = self._state.lock() else {
                                return error(
                                    StatusCode::INTERNAL_SERVER_ERROR,
                                    "Internal Server Error",
                                );
                            };
                            if tenka_sim_aws::logs::matches(&request) {
                                return Self::service_headers(tenka_sim_aws::logs::handle(
                                    &mut db,
                                    &self.host,
                                    &actor.selected,
                                    &request,
                                ));
                            }
                            if let Some(reply) = tenka_sim_aws::roles::http::handle(
                                &mut db,
                                &self.host,
                                &actor.selected,
                                &request,
                                &self.sequence,
                            ) {
                                return Self::service_headers(reply);
                            }
                        }
                    }
                    if request
                        .headers()
                        .get("x-amz-target")
                        .is_some_and(|v| v.as_bytes().starts_with(b"AmazonSSM."))
                    {
                        let Ok(mut db) = self._state.lock() else {
                            return error(
                                StatusCode::INTERNAL_SERVER_ERROR,
                                "Internal Server Error",
                            );
                        };
                        self.dispatch_ssm(&mut db, actor, &request)
                    } else {
                        tenka_sim_wire::json(StatusCode::NOT_IMPLEMENTED,
                            br#"{"__type":"NotImplemented","message":"This AWS service is not available in this build."}"#)
                    }
                }
                Err(missing) => missing.response(),
            });
        }
        // Unmatched management routes use the same 404 as the Go HTTP mux.
        // Paths owned by the provider registry keep their protocol response.
        if path.starts_with("/_simulator/") && path != "/_simulator/health" {
            return Self::service_headers(error(StatusCode::NOT_FOUND, "404 page not found"));
        }
        Self::service_headers(handle_public(&request))
    }

    fn signed_object(headers: &http::HeaderMap) -> bool {
        headers.contains_key("x-amz-request-id")
            && headers.get(header::VARY).is_some_and(|v| {
                v == "Authorization, Cookie, X-Simulator-Principal, X-Simulator-Token"
            })
    }

    fn service_headers(mut reply: Reply) -> Reply {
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
        assert!(!sim.rds_private_postgres_topology);
        let sim = sim.with_rds_private_postgres_topology(true).unwrap();
        assert!(sim.rds_private_postgres_topology);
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
