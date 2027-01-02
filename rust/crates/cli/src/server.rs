mod beside;
mod builds;
mod companion;
mod containers;
mod pipelines;
mod registry;
mod sakura;
use anyhow::{Result, ensure};
use http_body_util::{BodyExt, Full};
use hyper::{
    Request, Response,
    body::{Bytes, Incoming},
    server::conn::http1,
    service::service_fn,
};
use hyper_util::rt::{TokioIo, TokioTimer};
use std::{
    io::{IsTerminal, Write},
    path::Path,
    sync::Arc,
    time::Duration,
};
use tenka_simulator::{NativeHost, Simulator, keys::operator_token, mqtt::Opened, schema};
use tenkacloud_simulator::Options;
use tokio::{net::TcpListener, task::JoinSet};

// net/http rejects a malformed path before the handler can observe it.
// Hyper permits literal '%' bytes. Leave query validation to each protocol.
pub(crate) fn malformed_path(uri: &hyper::Uri) -> bool {
    uri.path().split('%').skip(1).any(|suffix| {
        !suffix
            .as_bytes()
            .get(..2)
            .is_some_and(|pair| pair.iter().all(u8::is_ascii_hexdigit))
    })
}

// A disconnected connection can drop dispatch before the blocking pool
// starts its work. Cancel a queued request rather than executing it later.
pub(crate) struct AbortOnDrop(pub(crate) tokio::task::AbortHandle);
impl Drop for AbortOnDrop {
    fn drop(&mut self) {
        self.0.abort();
    }
}

#[cfg(test)]
async fn dispatch<B: hyper::body::Body<Data = Bytes> + Unpin>(
    tls: bool,
    peer: std::net::SocketAddr,
    closing: tokio::sync::watch::Receiver<bool>,
    req: Request<B>,
    handle: impl FnOnce(Request<Vec<u8>>) -> Response<Vec<u8>> + Send + 'static,
) -> Result<Response<Full<Bytes>>, std::convert::Infallible> {
    dispatch_within(None, tls, peer, closing, req, handle).await
}

/// `bounds` are the size and the time of a request that may go to the official AWS
/// Emulator.
async fn dispatch_within<B: hyper::body::Body<Data = Bytes> + Unpin>(
    bounds: Option<(usize, Duration)>,
    tls: bool,
    peer: std::net::SocketAddr,
    closing: tokio::sync::watch::Receiver<bool>,
    req: Request<B>,
    handle: impl FnOnce(Request<Vec<u8>>) -> Response<Vec<u8>> + Send + 'static,
) -> Result<Response<Full<Bytes>>, std::convert::Infallible> {
    if malformed_path(req.uri()) {
        return Ok(Response::builder()
            .status(hyper::StatusCode::BAD_REQUEST)
            .header(hyper::header::CONTENT_TYPE, "text/plain; charset=utf-8")
            .header(hyper::header::CONNECTION, "close")
            .body(Full::new(Bytes::from_static(b"400 Bad Request")))
            .expect("constant HTTP error response"));
    }
    let (mut parts, mut body) = req.into_parts();
    parts.extensions.insert(peer);
    // This marker comes only from the TLS listener and origin-form target.
    if tls && parts.uri.scheme().is_none() && parts.uri.authority().is_none() {
        parts.extensions.insert(tenka_sim_rules::sdk::s3::LocalTls);
    }
    // Derive the origin from the accepted socket. Do not rely on a
    // forwarded header or the scheme of an absolute-form request target.
    if tls || parts.uri.scheme().is_some() {
        let mut uri = parts.uri.into_parts();
        uri.authority = parts
            .headers
            .get(hyper::header::HOST)
            .and_then(|v| v.to_str().ok())
            .and_then(|v| v.parse().ok())
            .or(uri.authority);
        uri.scheme = Some(if tls {
            hyper::http::uri::Scheme::HTTPS
        } else {
            hyper::http::uri::Scheme::HTTP
        });
        let Ok(target) = hyper::Uri::from_parts(uri) else {
            let mut reply = Response::default();
            *reply.status_mut() = hyper::StatusCode::BAD_REQUEST;
            return Ok(reply);
        };
        parts.uri = target;
    }
    // The catalog selector uses only signed scope and protocol headers.
    let envelope = Request::from_parts(parts, Vec::new());
    let catalog = tenka_simulator::catalog_body_limit(&envelope);
    let (parts, _) = envelope.into_parts();
    // Keep one byte past the form limit. The authenticated route chooses the
    // exact error (including method and permission checks before decoding).
    let aws_path = tenka_simulator::registry::aws_path(parts.uri.path());
    let field = |name: &str| {
        parts.headers.get(name).map_or("", |v| {
            std::str::from_utf8(v.as_bytes()).unwrap_or("\u{fffd}")
        })
    };
    let service = field("x-simulator-service");
    let auth = field("authorization");
    let signed = tenka_sim_rules::sdk::reserved(auth);
    let selected = |name: &str| {
        service == name
            || auth
                .split_once("Credential=")
                .and_then(|(_, scope)| scope.split(',').next()?.split('/').nth(3))
                == Some(name)
    };
    let simpledb = service == "sdb" && field("x-amz-target").is_empty();
    let inference = aws_path
        .as_deref()
        .is_some_and(|path| tenka_simulator::bedrock_runtime_selected(&parts.headers, path));
    let claude = aws_path
        .as_deref()
        .and_then(|path| tenka_simulator::claude_platform_limit(&parts.headers, path));
    let limit = if let Some((limit, _)) = bounds {
        limit
    } else if parts
        .uri
        .path()
        .starts_with("/_simulator/providers/sakura/")
    {
        // Retain a sentinel byte so the admitted provider can enforce its 64 KiB limit.
        65536 + 1
    } else if let Some(limit) = tenka_simulator::control_limit(parts.uri.path()) {
        limit + 1
    } else if tenka_sim_rules::registry::bounds_itself(parts.uri.path()) {
        tenka_sim_rules::registry::PROVIDER_LIMIT + 1
    } else if tenka_simulator::management::iam_path(parts.uri.path())
        || parts
            .uri
            .path()
            .starts_with("/_simulator/v1/battle-capabilities/")
    {
        (32 << 10) + 1
    } else if parts.uri.path().starts_with("/_simulator/v1/lambda/") {
        6 * (1 << 20) + 1025
    } else if let Some(limit) = claude {
        limit + 1
    } else if inference {
        tenka_sim_rules::aws::bedrock_runtime::REQUEST_LIMIT + 1
    } else if !signed
        && (field("x-amz-target").starts_with("DynamoDB_20120810.")
            || simpledb
            || aws_path
                .as_deref()
                .is_some_and(|path| tenka_simulator::route53_selected(&parts.headers, path)))
        || selected("monitoring")
    {
        (1 << 20) + 1
    } else if aws_path.as_deref().is_some_and(|path| {
        path.starts_with("/_elb/") || tenka_sim_rules::aws::ec2::web::matches(service, path)
    }) || field("x-amz-target").starts_with(tenka_sim_rules::plans::TARGET)
        || selected(tenka_sim_rules::plans::SERVICE)
        || tenka_sim_rules::waf::matches(field("x-amz-target").as_bytes(), service.as_bytes(), auth)
    {
        (256 << 10) + 1
    } else if !signed
        && tenka_sim_rules::logs::matches(
            parts
                .headers
                .get("x-amz-target")
                .map_or(&[][..], |h| h.as_bytes()),
            service.as_bytes(),
            auth,
        )
    {
        tenka_sim_rules::logs::LIMIT + 1
    } else if let Some(limit) = catalog {
        limit + 1
    } else if aws_path.as_deref().is_some_and(|path| {
        tenka_sim_rules::apigateway::matches(service, path, auth)
            || (service.is_empty() && path.starts_with("/_lambda-url/"))
    }) {
        tenka_sim_rules::apigateway::EVENT_LIMIT + 1
    } else if tenka_sim_rules::lambda::selected(service, auth) {
        tenka_sim_rules::lambda::MAX_BODY + 1
    } else if signed {
        if parts
            .headers
            .get("authorization")
            .and_then(|v| v.to_str().ok())
            .is_some_and(tenka_sim_rules::sdk::s3::signed)
        {
            tenka_sim_rules::sdk::s3::LIMIT + 1
        } else {
            tenka_sim_rules::sdk::SIGNED_BODY_LIMIT + 1
        }
    } else if tenka_sim_rules::sns::selected(
        parts
            .headers
            .get("x-simulator-service")
            .and_then(|h| h.to_str().ok())
            .unwrap_or_default(),
        parts
            .headers
            .get("authorization")
            .and_then(|h| h.to_str().ok())
            .unwrap_or_default(),
    ) {
        tenka_sim_rules::sns::LIMIT + 1
    } else if tenka_sim_rules::logs::matches(
        parts
            .headers
            .get("x-amz-target")
            .map_or(&[][..], |h| h.as_bytes()),
        parts
            .headers
            .get("x-simulator-service")
            .map_or(&[][..], |h| h.as_bytes()),
        parts
            .headers
            .get("authorization")
            .and_then(|v| v.to_str().ok())
            .unwrap_or_default(),
    ) {
        tenka_sim_rules::logs::LIMIT + 1
    } else if tenka_sim_rules::roles::http::matches(
        parts
            .headers
            .get("x-simulator-service")
            .map(|v| v.as_bytes())
            .unwrap_or_default(),
        parts
            .headers
            .get("authorization")
            .and_then(|v| v.to_str().ok())
            .unwrap_or_default(),
    ) {
        tenka_sim_rules::roles::http::BODY_LIMIT + 1
    } else if tenka_sim_rules::sns::selected(field("x-simulator-service"), field("authorization")) {
        tenka_sim_rules::sns::LIMIT + 1
    } else if tenka_sim_rules::cfn::query::matches(
        parts.method.as_str(),
        parts
            .headers
            .get("content-type")
            .map_or(&[][..], |h| h.as_bytes()),
    ) {
        tenka_sim_rules::cfn::query::LIMIT + 1
    } else if field("x-amz-target").starts_with(tenka_sim_rules::sqs::TARGET) {
        tenka_sim_rules::sqs::REQUEST_LIMIT + 1
    } else {
        if parts
            .headers
            .get("x-amz-target")
            .is_some_and(|v| v.as_bytes().starts_with(b"AmazonSSM."))
        {
            if parts
                .headers
                .get("x-amz-target")
                .and_then(|v| v.to_str().ok())
                .and_then(tenka_sim_rules::documents::Operation::from_target)
                .is_some()
            {
                tenka_sim_rules::documents::REQUEST_LIMIT + 1
            } else {
                (48 << 10) + 1
            }
        } else if parts.method == hyper::Method::PUT
            || parts.method == hyper::Method::POST && parts.uri.query().is_some()
        {
            tenka_sim_rules::store::MAX_OBJECT_BYTES + 1
        } else {
            4097
        }
    };
    let read = async {
        let mut bytes = Vec::new();
        while let Some(frame) = body.frame().await {
            if let Ok(data) = frame?.into_data() {
                bytes.extend_from_slice(&data[..data.len().min(limit - bytes.len())]);
                if bytes.len() == limit {
                    break;
                }
            }
        }
        Ok::<_, B::Error>(bytes)
    };
    let http11 = parts.version == hyper::Version::HTTP_11;
    let mut full_input = false;
    let mut hang_up = true;
    let arrival = bounds.map_or(Duration::from_secs(30), |(_, time)| time);
    let mut response = match tokio::time::timeout(arrival, read).await {
        Ok(Ok(bytes)) => {
            full_input = bytes.len() == limit;
            hang_up = !tenka_sim_rules::registry::keeps_connection(parts.uri.path(), bytes.len());
            // Lambda waits for a native interpreter and can make synchronous
            // SDK calls. Keep the HTTP reactor available even with one worker.
            let mut request = Request::from_parts(parts, bytes);
            // A running blocking job cannot be aborted. Notify pending SQS receives,
            // runs of App Engine applications, computations of Earth Engine, and
            // SimpleDB or catalog transactions before they poll or commit.
            struct CancelOnDisconnect(Arc<std::sync::atomic::AtomicBool>);
            impl Drop for CancelOnDisconnect {
                fn drop(&mut self) {
                    self.0.store(true, std::sync::atomic::Ordering::Release);
                }
            }
            let _cancel = (simpledb
                || catalog.is_some()
                || inference
                || claude.is_some()
                || [
                    "/_simulator/providers/gcp/appspot/",
                    "/_simulator/providers/gcp/earthengine/",
                ]
                .iter()
                .any(|prefix| request.uri().path().starts_with(prefix))
                || request
                    .headers()
                    .get("x-amz-target")
                    .is_some_and(|target| target == "AmazonSQS.ReceiveMessage"))
            .then(|| {
                let cancel = CancelOnDisconnect(Arc::default());
                request.extensions_mut().insert(cancel.0.clone());
                cancel
            });
            let job = tokio::task::spawn_blocking(move || {
                // Once running, a blocking task cannot be aborted. Retain its
                // shutdown receiver until the handler releases the simulator.
                let _active = closing;
                handle(request)
            });
            let _abort = AbortOnDrop(job.abort_handle());
            job.await.unwrap_or_else(|_| {
                Response::builder()
                    .status(hyper::StatusCode::INTERNAL_SERVER_ERROR)
                    .header(hyper::header::CONTENT_TYPE, "text/plain; charset=utf-8")
                    .header(hyper::header::CACHE_CONTROL, "no-store")
                    .header(hyper::header::X_CONTENT_TYPE_OPTIONS, "nosniff")
                    .body(b"Internal Server Error\n".to_vec())
                    .expect("constant HTTP error response")
            })
        }
        other => {
            let mut reply = Response::default();
            *reply.status_mut() = if other.is_err() {
                hyper::StatusCode::REQUEST_TIMEOUT
            } else {
                hyper::StatusCode::BAD_REQUEST
            };
            reply
        }
    };
    // An oversized multipart result can come from a small, fully consumed
    // XML request. Only a capped S3 request needs the connection closed.
    if http11
        && hang_up
        && response.status() == hyper::StatusCode::PAYLOAD_TOO_LARGE
        && (full_input || !response.headers().contains_key("x-amz-request-id"))
    {
        response.headers_mut().insert(
            hyper::header::CONNECTION,
            hyper::header::HeaderValue::from_static("close"),
        );
    }
    // net/http can infer the size only while the response fits its 2 KiB
    // buffer. File responses declare their own length, even for large files.
    if http11
        && response.body().len() > 2048
        && !response
            .headers()
            .contains_key(hyper::header::CONTENT_LENGTH)
    {
        response
            .headers_mut()
            .entry(hyper::header::TRANSFER_ENCODING)
            .or_insert(hyper::header::HeaderValue::from_static("chunked"));
    }
    Ok(response.map(|body| Full::new(Bytes::from(body))))
}

// Register both signals synchronously, before announcing the endpoint.
// A caller can request shutdown as soon as it reads the startup line.
#[cfg(unix)]
fn shutdown() -> Result<impl Future<Output = Result<()>>> {
    use tokio::signal::unix::{SignalKind, signal};
    let mut term = signal(SignalKind::terminate())?;
    let mut interrupt = signal(SignalKind::interrupt())?;
    Ok(async move {
        tokio::select! {_=interrupt.recv()=>{},_=term.recv()=>{}}
        Ok(())
    })
}

#[cfg(not(unix))]
fn shutdown() -> Result<impl Future<Output = Result<()>>> {
    Ok(async { Ok(tokio::signal::ctrl_c().await?) })
}

const HEALTH_FILE: &str = "--health-events-file must name a regular JSON file of at most 1 MiB";
const PACKAGE_FILE: &str =
    "--continuum-package-file must name a regular JSON file of at most 1 MiB";

#[tokio::main]
pub async fn run(opts: Options) -> Result<()> {
    if opts.command().is_empty() && opts.get("print-aws-catalog-services") == Some("true") {
        std::io::stdout().write_all(include_bytes!("../../../../docs/aws-catalog-services.md"))?;
        return Ok(());
    }
    if opts.command().is_empty() {
        tenka_simulator::check_handed_over()?;
    }
    if opts.command().is_empty() && opts.get("print-aws-delegation") == Some("true") {
        ensure!(
            !opts.supplied("aws-route"),
            "--aws-route cannot be combined with --aws-delegation-policy or --print-aws-delegation"
        );
        ensure!(
            !opts.supplied("aws-delegation-policy"),
            "custom delegation policies are not implemented"
        );
        let browser = opts.get("aws-sdk-dir").is_some_and(|s| !s.is_empty())
            && opts.get("state") == Some(":memory:");
        tenka_simulator::write_default_delegation(std::io::stdout().lock(), browser)?;
        return Ok(());
    }
    let mut startup = tenkacloud_simulator::startup::schema_options(&opts)?;
    let ledger_key =
        tenkacloud_simulator::startup::ledger_key(opts.get("universal-ledger-operator-key-file"))
            .map_err(anyhow::Error::msg)?;
    startup.universal_ledger_key = ledger_key.as_deref();
    let price = tenkacloud_simulator::startup::byte_day_price(&opts)?;
    // An Apple helper answers a check before the simulator makes any file.
    let inference =
        tokio::task::block_in_place(|| tenkacloud_simulator::startup::inference(&opts))?
            .map(Arc::new);
    let address = opts.get("listen").unwrap();
    let remote = opts.get("allow-remote") == Some("true");
    let development = opts.get("unsafe-no-auth") == Some("true");
    let name = tenkacloud_simulator::startup::listen_host(address)?;
    let numeric = name.parse::<std::net::IpAddr>();
    let port = address.rsplit_once(':').expect("validated listener").1;
    ensure!(
        remote
            || numeric
                .as_ref()
                .is_ok_and(|addr| addr.to_canonical().is_loopback()),
        "non-loopback binding requires --allow-remote; use a trusted authenticated host proxy"
    );
    let port = tcp_port(port)?;
    #[cfg(unix)]
    if let Some(path) = opts.get("battle-runtime-config").filter(|s| !s.is_empty()) {
        use tenka_simulator::{Host, battle};
        battle::validate_platform()?;
        battle::read_runtime_file(Path::new(path), NativeHost::default().unix_millis())?;
        #[cfg(not(any(target_os = "linux", target_os = "macos")))]
        anyhow::bail!("unsupported startup option: --battle-runtime-config");
    }
    let plan = beside::plan(&opts)?;
    let companion::Chosen { choice, support } = companion::open(&opts, plan.as_ref()).await?;
    let sdk = opts.get("aws-sdk-dir").filter(|dir| !dir.is_empty());
    let identity = sdk
        .map(|_| crate::profile::Identity::create())
        .transpose()?;
    let beside = match &plan {
        Some(plan) => {
            let tls = identity.as_ref().map(|one| one.beside.clone());
            Some(beside::Beside::open(&opts, plan, &choice, support, tls).await?)
        }
        None => {
            // Nobody gives a build its service role then.
            containers::check(&opts, &choice, false).await?;
            None
        }
    };
    let containers = beside.as_ref().and_then(|beside| beside.builds.clone());
    let listener = match numeric {
        Ok(ip) => TcpListener::bind(std::net::SocketAddr::new(ip, port)).await?,
        Err(_) if name.is_empty() => {
            TcpListener::bind((std::net::Ipv6Addr::UNSPECIFIED, port)).await?
        }
        Err(_) => TcpListener::bind((name, port)).await?,
    };
    let addr = listener.local_addr()?;
    let host = NativeHost::default();
    let path = opts.get("token-file").unwrap();
    let key = opts
        .get("ssm-key-file")
        .filter(|v| !v.is_empty())
        .map(|file| {
            tenka_simulator::keys::ssm_key(
                Path::new(file),
                Path::new(path),
                Path::new(opts.get("state").unwrap()),
                &host,
            )
        })
        .transpose()?;
    let (connections, repositories) =
        tenkacloud_simulator::startup::connections(opts.values("code-connection"))
            .map_err(anyhow::Error::msg)?;
    // Pipelines and container builds read the same repositories.
    let repositories = repositories.map(Arc::new);
    let clones = repositories.clone().map(|git| git as _);
    let builds = builds::options(&opts)?;
    let codecatalyst =
        tenkacloud_simulator::startup::codecatalyst(opts.get("codecatalyst-fixture"))
            .map_err(anyhow::Error::msg)?;
    let health_events =
        tenkacloud_simulator::startup::operator_file(opts.get("health-events-file"), HEALTH_FILE)
            .map_err(anyhow::Error::msg)?;
    let packages = tenkacloud_simulator::startup::operator_file(
        opts.get("continuum-package-file"),
        PACKAGE_FILE,
    )
    .map_err(anyhow::Error::msg)?;
    let local_ports =
        if !development && !remote && opts.get("battle-runtime").unwrap_or_default().is_empty() {
            Some(tenkacloud_simulator::ports::LocalPorts::new(
                time::OffsetDateTime::from_unix_timestamp_nanos(
                    tenka_simulator::Host::unix_nanos(&host),
                )?,
            )?)
        } else {
            None
        };
    let state = schema::open(Path::new(opts.get("state").unwrap()), &startup, &host)
        .map_err(anyhow::Error::from_boxed)?;
    let token = if development {
        None
    } else {
        Some(operator_token(Path::new(path), &host)?)
    };
    let routes = plan
        .as_ref()
        .map_or(opts.values("aws-route"), |plan| &plan.routes);
    let forwarding = beside.as_ref().map(|beside| &beside.forwarding);
    let sim = match &token {
        Some(value) => {
            Simulator::new(host, value, state).and_then(|sim| sim.with_remote_host(remote))
        }
        None => Simulator::development(host, addr, state),
    }
    .and_then(|sim| sim.with_sakura(startup.sakura))
    .and_then(|sim| sim.with_vmware_cloud(startup.vmware_cloud))
    .and_then(|sim| {
        sim.with_rds_private_postgres_topology(
            opts.get("rds-private-postgres-topology") == Some("true"),
        )
    })
    .map(|sim| match &local_ports {
        // The same listener as for local ports: loopback with a login.
        Some(ports) => sim
            .with_local_ports(Some(ports.directory()))
            .with_tag_setting(addr),
        None => sim,
    })
    .and_then(|sim| sim.with_ssm_key(key))
    .and_then(|sim| sim.with_code_connections(connections))
    .and_then(|sim| {
        let events = beside.as_ref().map(|beside| beside.events(&sim));
        let events = events.transpose()?.flatten();
        sim.with_pipelines(repositories.map(|git| git as _), events)
    })
    .and_then(|sim| sim.with_local_routes(routes))
    .and_then(|sim| sim.with_emulator(forwarding.cloned().zip(token.as_deref())))
    .map(|sim| sim.with_builds(builds))
    .map(|sim| sim.with_delegation(beside.as_ref().map(beside::Beside::delegation)))
    .and_then(|sim| sim.with_codecatalyst_fixture(codecatalyst.as_deref()))
    .and_then(|sim| sim.with_health_events(health_events))
    .map(|sim| sim.with_container_builds(containers.clone(), clones))
    .map(|sim| sim.with_cost_explorer(price))
    .and_then(|sim| sim.with_inference(inference.clone()))
    .map_err(anyhow::Error::msg)
    .and_then(|sim| {
        sim.with_continuum_packages(packages)
            .map_err(anyhow::Error::msg)
    })?;
    let scheme = match opts.get("aws-sdk-dir") {
        Some(dir) if !dir.is_empty() => "https",
        _ => "http",
    };
    #[cfg(any(target_os = "linux", target_os = "macos"))]
    let (sim, mut machines) = {
        let machines = opts
            .get("battle-runtime-config")
            .filter(|path| !path.is_empty())
            .map(|path| machines(Path::new(path), &format!("{scheme}://{addr}"), &sim))
            .transpose()?;
        let vm = machines.as_ref().and_then(|m| m.handler().cloned());
        let sim = Arc::new(sim.with_vm(vm.clone()));
        if let Some(vm) = vm {
            vm.serve(&sim);
        }
        (sim, machines)
    };
    #[cfg(not(any(target_os = "linux", target_os = "macos")))]
    let sim = Arc::new(sim);
    if let Some((beside, token)) = beside.as_ref().zip(token.as_deref()) {
        beside.connect(&sim, addr, token);
    }
    // The SDK endpoint file is observable before the startup line.
    let stop = shutdown()?;
    let profile = sdk
        .zip(identity.as_ref())
        .map(|(dir, identity)| {
            crate::profile::Profile::create(
                Path::new(dir),
                addr,
                token.as_deref().unwrap_or_default(),
                identity,
                |dir| match &beside {
                    Some(beside) => {
                        tokio::task::block_in_place(|| beside.serve(dir, &identity.authority))
                            .map(Some)
                    }
                    None => Ok(None),
                },
            )
        })
        .transpose()?;
    containers::attach(&opts, containers.as_deref(), addr)?;
    if let Some(beside) = &beside {
        beside.attach(&opts, addr)?;
    }
    {
        let mut out = std::io::stdout().lock();
        if let Some(token) = token {
            writeln!(
                out,
                "Operator token file: {path} (never share with participants)"
            )?;
            if opts.get("show-token") == Some("true")
                && std::env::var_os("CI").is_none()
                && out.is_terminal()
            {
                writeln!(out, "Operator access token: {token}")?;
            } else {
                writeln!(out, "Sign in using the operator token saved in that file.")?;
            }
        }
        writeln!(
            out,
            "TenkaCloud Simulator · independent local simulation\nConsole {scheme}://{addr}/_simulator/console/\nAWS simulation endpoint {scheme}://{addr}"
        )?;
        if let Some(inference) = &inference {
            let backend = inference.backend_name();
            let models = inference.model_ids().len();
            if models > 0 {
                writeln!(
                    out,
                    "Bedrock Runtime: local {backend} backend, {models} mapped model(s); no cloud or synthetic fallback"
                )?;
            }
            let models = inference.claude_model_ids().len();
            if models > 0 {
                writeln!(
                    out,
                    "Claude Platform on AWS: a local {backend} model, not Claude, answers for {models} mapped model ID(s)"
                )?;
            }
        }
    }
    let mut workers = JoinSet::new();
    tokio::pin!(stop);
    let (close, closing) = tokio::sync::watch::channel(false);
    let port_worker = local_ports.map(|p| tokio::spawn(p.run(sim.clone(), closing.clone())));
    let stacks = tokio::spawn(stack_worker(sim.clone(), closing.clone()));
    let health = tokio::spawn(health_worker(sim.clone(), closing.clone()));
    let pipelines = tokio::spawn(pipelines::worker(sim.clone(), closing.clone()));
    let iot = tokio::spawn(iot_worker(sim.clone(), closing.clone()));
    let mut google = JoinSet::new();
    for worker in sim.google_workers() {
        let sim = sim.clone();
        let closing = closing.clone();
        google.spawn_blocking(move || sim.run_google_worker(worker, &|| *closing.borrow()));
    }
    let lifecycle = tokio::spawn(lifecycle_worker(sim.clone(), closing));
    let result = loop {
        tokio::select! {
            result=&mut stop=>break result,
            _=workers.join_next(),if !workers.is_empty()=>{}
            socket=listener.accept(),if workers.len()<1024=>{
                let (socket,peer)=match socket { Ok(pair)=>pair, Err(e)=>break Err(e.into()) };
                let address=socket.local_addr();
                let _=socket.set_nodelay(true);
                let sim=sim.clone();
                let forwarding=beside.as_ref().map(|beside|beside.forwarding.clone());
                let sakura_zone = startup.sakura.map(|s| s.zone.to_owned());
                let tls=profile.as_ref().map(|p|p.acceptor.clone());
                let mut closing=close.subscribe();
                workers.spawn(async move {
                    let secure=tls.is_some();
                    let Ok(socket)=crate::profile::stream(socket,tls).await else{return};
                    let socket = sakura::stream(socket,sakura_zone);
                    let mut server=http1::Builder::new();
                    server.timer(TokioTimer::new()).header_read_timeout(Duration::from_secs(5)).max_buf_size(32<<10);
                    let active = closing.clone();
                    let service = service_fn(move |req: Request<Incoming>| {
                        let (sim, engine, active) = (sim.clone(), sim.clone(), active.clone());
                        let address = address.as_ref().ok().copied();
                        let bounds = forwarding.as_ref().and_then(|f| f.bounds(req.headers()));
                        async move {
                            if registry::selected(&sim, &req) {
                                return registry::serve(sim, active, req).await;
                            }
                            let handle = move |mut request: Request<Vec<u8>>| {
                                if let Some(address) = address {
                                    request
                                        .extensions_mut()
                                        .insert(tenka_sim_rules::sdk::Arrived { address, secure });
                                }
                                sim.handle(request)
                            };
                            let mut reply =
                                dispatch_within(bounds, secure, peer, active, req, handle).await?;
                            if let Some(opened) = reply.extensions_mut().remove::<Opened>() {
                                tokio::spawn(crate::mqtt::serve(engine, opened));
                            }
                            Ok(reply.map(registry::Reply::Whole))
                        }
                    });
                    let connection=server.serve_connection(TokioIo::new(socket),service).with_upgrades();
                    tokio::pin!(connection);
                    tokio::select!{
                        _=&mut connection=>{}
                        _=closing.changed()=>{connection.as_mut().graceful_shutdown();let _=connection.await;}
                    }
                });
            }
        }
    };
    let served = async {
        drop(listener);
        close.send_replace(true);
        // A generation may take minutes. End each one as soon as the stop begins.
        if let Some(inference) = &inference {
            inference.close();
        }
        sim.close_connections().await;
        if let Some(beside) = &beside {
            beside.close().await;
        }
        let drained = tokio::time::timeout(Duration::from_secs(8), async {
            while workers.join_next().await.is_some() {}
        })
        .await;
        workers.shutdown().await;
        // Cancellation must also work when every blocking worker is waiting
        // for a Lambda slot, including a queued lifecycle sweep.
        sim.close_lambda();
        if let Some(worker) = port_worker {
            worker.await?;
        }
        while let Some(ended) = google.join_next().await {
            ended?;
        }
        let worker_result = lifecycle.await;
        // Dropping a connection does not interrupt a running synchronous call.
        // Drain those calls as well before removing SDK files and closing state.
        close.closed().await;
        sim.close_builds().await;
        if let Some(beside) = &beside {
            beside.closed().await?;
        }
        if let Some(profile) = profile {
            profile.close()?;
        }
        stacks.await??;
        health.await??;
        pipelines.await??;
        iot.await??;
        worker_result??;
        result?;
        drained.map_err(|_| anyhow::anyhow!("context deadline exceeded"))?;
        Ok(())
    }
    .await;
    drop(sim);
    // No request and no step of a stack uses a machine any more.
    #[cfg(any(target_os = "linux", target_os = "macos"))]
    if let Some(machines) = &mut machines {
        machines.shutdown(async |vm| vm.shutdown().await).await?;
    }
    served
}

#[cfg(any(target_os = "linux", target_os = "macos"))]
type Vm = Arc<tenka_simulator::vm::Machines>;
#[cfg(any(target_os = "linux", target_os = "macos"))]
type Loaded = tenka_simulator::battle::loader::Loaded<Vm, fn(&mut Vm) -> Result<()>>;
/// Checks the pinned files of the operator and prepares the virtual machines.
#[cfg(any(target_os = "linux", target_os = "macos"))]
fn machines(path: &Path, origin: &str, sim: &Simulator<NativeHost>) -> Result<Loaded> {
    use tenka_simulator::{Host, battle::loader, vm::Machines};
    loader::new_battle_server(
        &Default::default(),
        path,
        NativeHost::default().unix_millis(),
        None,
        |command, monotonic, runtime| {
            let machines = Machines::new(sim.state(), origin, command, monotonic, runtime)?;
            let close: fn(&mut Vm) -> Result<()> = |_| Ok(());
            Ok((machines, close))
        },
    )
}

async fn health_worker(
    sim: Arc<Simulator<NativeHost>>,
    mut closing: tokio::sync::watch::Receiver<bool>,
) -> Result<()> {
    let mut timer = tokio::time::interval(Duration::from_secs(1));
    timer.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
    timer.tick().await;
    loop {
        tokio::select! {
            biased;
            _=closing.changed()=>return Ok(()),
            _=timer.tick()=>{
                let sim=sim.clone();
                let stop=closing.clone();
                tokio::task::spawn_blocking(move||sim.check_targets(||*stop.borrow())).await?;
            }
        }
    }
}

// Functions run beside the rules, so a slow one delays no other action.
async fn iot_worker(
    sim: Arc<Simulator<NativeHost>>,
    mut closing: tokio::sync::watch::Receiver<bool>,
) -> Result<()> {
    let mut timer = tokio::time::interval(Duration::from_secs(1));
    timer.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
    timer.tick().await;
    let mut counted = false;
    let runner = sim.event_runner().map_err(anyhow::Error::msg)?;
    let mut functions = JoinSet::new();
    loop {
        tokio::select! {
            biased;
            _=closing.changed()=>break,
            _=timer.tick()=>{
                let (rules,stop)=(sim.clone(),closing.clone());
                counted=tokio::task::spawn_blocking(move||{
                    let counted=counted||rules.count_iot_start();
                    rules.run_iot_rules(&||*stop.borrow());
                    counted
                }).await?;
                while functions.try_join_next().is_some() {}
                if functions.is_empty() {
                    let (events,stop)=(sim.clone(),closing.clone());
                    functions.spawn_blocking(move||events.run_iot_functions(runner,&||*stop.borrow()));
                }
            }
        }
    }
    while let Some(ended) = functions.join_next().await {
        ended?;
    }
    Ok(())
}

// The first tick is immediate. Wait for each blocking sweep to finish before
// accepting another tick so that two sweeps can never overlap.
async fn lifecycle_worker(
    sim: Arc<Simulator<NativeHost>>,
    mut closing: tokio::sync::watch::Receiver<bool>,
) -> Result<()> {
    let mut timer = tokio::time::interval(Duration::from_secs(60));
    timer.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
    loop {
        tokio::select! {
            biased;
            _ = closing.changed() => return Ok(()),
            _ = timer.tick() => {
                let sim = sim.clone();
                let stop = closing.clone();
                tokio::task::spawn_blocking(move || sim.expire_until(|| *stop.borrow())).await?;
            }
        }
    }
}

// TCP service aliases follow the host services file, with IANA defaults for
// minimal images. Resolve only the port here, never a host before admission.
#[expect(clippy::disallowed_methods, reason = "native TCP service name lookup")]
fn tcp_port(service: &str) -> Result<u16> {
    let digits = service.strip_prefix(['+', '-']).unwrap_or(service);
    if digits.is_empty() {
        return Ok(0);
    }
    if digits.bytes().all(|b| b.is_ascii_digit()) {
        return service
            .parse::<i64>()
            .ok()
            .and_then(|n| u16::try_from(n).ok())
            .ok_or_else(|| anyhow::anyhow!("listen tcp: address {service}: invalid port"));
    }
    let name = service.to_ascii_lowercase();
    if let Ok(data) = std::fs::read_to_string("/etc/services") {
        for line in data.lines() {
            let mut fields = line
                .split('#')
                .next()
                .unwrap_or_default()
                .split_ascii_whitespace();
            let Some(primary) = fields.next() else {
                continue;
            };
            let Some(number) = fields.next().and_then(|s| s.strip_suffix("/tcp")) else {
                continue;
            };
            if (primary == name || fields.any(|alias| alias == name))
                && let Ok(port) = number.parse()
            {
                return Ok(port);
            }
        }
    }
    Ok(match name.as_str() {
        "ftp" => 21,
        "ssh" => 22,
        "telnet" => 23,
        "smtp" => 25,
        "gopher" => 70,
        "http" => 80,
        "pop3" => 110,
        "imap2" => 143,
        "imap3" => 220,
        "https" => 443,
        "submissions" => 465,
        "ftps" => 990,
        "imaps" => 993,
        "pop3s" => 995,
        _ => anyhow::bail!("listen tcp: lookup tcp/{service}: unknown port"),
    })
}

#[test]
fn tcp_service_names_and_bounds() {
    for (port, expected) in [
        ("", 0),
        ("-0", 0),
        ("65535", 65535),
        ("http", 80),
        ("HTTPS", 443),
    ] {
        assert_eq!(tcp_port(port).unwrap(), expected);
    }
    for port in ["65536", "-1", "unknown-simulator-service"] {
        assert!(tcp_port(port).is_err());
    }
}

// A simulator owns its workers. Resume incomplete generations on startup,
// scan after mutations and again after releasing each generation.
async fn stack_worker(
    sim: Arc<Simulator<NativeHost>>,
    mut closing: tokio::sync::watch::Receiver<bool>,
) -> Result<()> {
    let mut timer = tokio::time::interval(Duration::from_millis(100));
    timer.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
    let mut active = std::collections::BTreeSet::<String>::new();
    let mut jobs = JoinSet::<String>::new();
    let mut recheck = false;
    loop {
        tokio::select! {
            biased;
            _ = closing.changed() => break,
            Some(done) = jobs.join_next(), if !jobs.is_empty() => {
                active.remove(&done?);
                // A delete can commit after the worker's final read but
                // before this generation is free for another worker.
                recheck=true;
            }
            _ = timer.tick() => {
                for id in sim.pending_stacks(std::mem::take(&mut recheck)) {
                    if active.insert(id.clone()) {
                        let team=sim.clone();
                        let stop=closing.clone();
                        jobs.spawn_blocking(move || {
                            team.drive_stack(&id, || *stop.borrow());
                            id
                        });
                    }
                }
            }
        }
    }
    while let Some(done) = jobs.join_next().await {
        done?;
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::{dispatch, malformed_path};
    use http_body_util::{BodyExt, Full};
    use hyper::{Request, Response, body::Bytes};
    use std::{sync::mpsc, time::Duration};
    use tokio::sync::{oneshot, watch};

    #[tokio::test(flavor = "current_thread")]
    async fn simpledb_disconnect_before_commit_does_not_create_domain() {
        use super::{NativeHost, Simulator, schema};
        use std::sync::Arc;
        let host = NativeHost::default();
        let db = schema::memory(&Default::default(), &host).unwrap();
        let token = "a".repeat(64);
        let sim = Arc::new(Simulator::new(host, &token, db).unwrap());
        let query = |action: &str| {
            Request::post("/")
                .header("host", "localhost")
                .header("x-simulator-token", &token)
                .header("x-simulator-service", "sdb")
                .header("content-type", "application/x-www-form-urlencoded")
                .body(format!("Version=2009-04-15&Action={action}").into_bytes())
                .unwrap()
        };
        let create = || query("CreateDomain&DomainName=pending");
        let list = || {
            let res = sim.handle(query("ListDomains"));
            assert_eq!(res.status(), 200);
            String::from_utf8(res.into_body())
                .unwrap()
                .contains("<DomainName>pending</DomainName>")
        };
        let (started, wait_started) = oneshot::channel();
        let (release, wait) = mpsc::channel();
        let (done, completed) = oneshot::channel();
        let (_shutdown, active) = watch::channel(false);
        let worker = sim.clone();
        let pending = tokio::spawn(dispatch(
            false,
            "127.0.0.1:4040".parse().unwrap(),
            active,
            create().map(|b| Full::new(Bytes::from(b))),
            move |request| {
                started.send(()).unwrap();
                wait.recv_timeout(Duration::from_secs(5)).unwrap();
                let reply = worker.handle(request);
                done.send(()).unwrap();
                reply
            },
        ));
        wait_started.await.unwrap();
        pending.abort();
        assert!(pending.await.unwrap_err().is_cancelled());
        release.send(()).unwrap();
        completed.await.unwrap();
        assert!(!list());
        assert_eq!(sim.handle(create()).status(), 200);
        assert!(list());
    }

    #[tokio::test(flavor = "current_thread")]
    async fn api_body_limit_follows_decoded_aws_leaf_and_service_precedence() {
        let limit = tenka_sim_rules::apigateway::EVENT_LIMIT;
        for (path, target, size, expected) in [
            ("/_execute-api/stage", "", limit, limit),
            (
                "/_simulator/providers/aws/_execute-api/stage",
                "",
                limit,
                limit,
            ),
            ("/%5Fexecute-api/stage", "", limit + 2, limit + 1),
            (
                "/_simulator/providers/aws/%5fexecute-api/stage",
                "",
                limit + 2,
                limit + 1,
            ),
            ("/%255Fexecute-api/stage", "", limit, 4097),
            (
                "/_simulator/providers/other/_execute-api/stage",
                "",
                limit,
                4097,
            ),
            (
                "/_simulator/providers/gcp/pubsub/v1/projects/p/topics/t:publish",
                "",
                limit,
                limit,
            ),
            (
                "/_simulator/providers/azure-arm/subscriptions",
                "",
                limit,
                limit,
            ),
            (
                "/_execute-api/stage",
                "Logs_20140328.PutLogEvents",
                limit + 2,
                limit + 2,
            ),
        ] {
            let request = Request::post(path)
                .header("x-amz-target", target)
                .body(Full::new(Bytes::from(vec![b'a'; size])))
                .unwrap();
            let (_shutdown, closing) = watch::channel(false);
            let reply = dispatch(
                false,
                "127.0.0.1:4040".parse().unwrap(),
                closing,
                request,
                |request| Response::new(request.into_body()),
            )
            .await
            .unwrap();
            assert_eq!(
                reply.into_body().collect().await.unwrap().to_bytes().len(),
                expected,
                "{path}"
            );
        }
    }

    #[tokio::test(flavor = "current_thread")]
    async fn blocking_invoke_allows_another_request_and_drains_after_disconnect() {
        let peer = "127.0.0.1:4040".parse().unwrap();
        let (shutdown, active) = watch::channel(false);
        let (began, started) = oneshot::channel();
        let (release, wait) = mpsc::channel();
        let invoke = Request::post("/2015-03-31/functions/example/invocations")
            .header("x-simulator-service", "lambda")
            .body(Full::new(Bytes::from_static(b"{}")))
            .unwrap();
        let slow = tokio::spawn(dispatch(
            false,
            peer,
            active.clone(),
            invoke,
            move |request| {
                assert_eq!(request.body(), b"{}");
                began.send(()).unwrap();
                // The timeout only bounds a regression that blocks the reactor.
                wait.recv_timeout(Duration::from_secs(5)).unwrap();
                Response::new(Vec::new())
            },
        ));
        started.await.unwrap();

        let health = Request::get("/_simulator/health")
            .body(Full::new(Bytes::new()))
            .unwrap();
        let reply = dispatch(false, peer, active, health, move |request| {
            assert_eq!(
                request.extensions().get::<std::net::SocketAddr>(),
                Some(&peer)
            );
            Response::builder()
                .header("x-tenkacloud-simulator", "true")
                .body(b"ready".to_vec())
                .unwrap()
        })
        .await
        .unwrap();
        assert_eq!(reply.headers()["x-tenkacloud-simulator"], "true");
        assert_eq!(
            reply.into_body().collect().await.unwrap().to_bytes(),
            "ready"
        );
        assert!(!slow.is_finished());
        shutdown.send_replace(true);
        slow.abort();
        assert!(slow.await.unwrap_err().is_cancelled());
        assert_eq!(shutdown.receiver_count(), 1);
        release.send(()).unwrap();
        tokio::time::timeout(Duration::from_secs(5), shutdown.closed())
            .await
            .unwrap();
    }

    #[tokio::test]
    async fn blocking_dispatch_keeps_http11_size_and_transfer_headers() {
        let peer = "127.0.0.1:4040".parse().unwrap();
        let (_, active) = watch::channel(false);
        let req = Request::get("/").body(Full::new(Bytes::new())).unwrap();
        let reply = dispatch(false, peer, active, req, |_| {
            Response::builder().status(413).body(vec![0; 2049]).unwrap()
        })
        .await
        .unwrap();
        assert_eq!(reply.status(), 413);
        assert_eq!(reply.headers()["connection"], "close");
        assert_eq!(reply.headers()["transfer-encoding"], "chunked");
        for (path, size, kept) in [
            ("azure/a/b/c", 70_000, true),
            ("azure/a/b/c", 256 << 10, false),
            ("azure-arm/subscriptions", 70_000, false),
            ("gcp/storage", 70_000, false),
        ] {
            let (_, active) = watch::channel(false);
            let req = Request::get(format!("/_simulator/providers/{path}"))
                .body(Full::new(Bytes::from(vec![b'x'; size])))
                .unwrap();
            let refuse = |_| Response::builder().status(413).body(vec![]).unwrap();
            let reply = dispatch(false, peer, active, req, refuse).await.unwrap();
            assert_eq!(reply.headers().contains_key("connection"), !kept, "{path}");
        }
    }

    #[test]
    fn path_escapes_are_checked_before_decoding_and_independently_of_query() {
        for target in ["/a/%", "/a/%0", "/a/%GG", "/a/%1%20", "/a/%20%0g?q=ok"] {
            assert!(malformed_path(&target.parse().unwrap()), "{target}");
        }
        for target in [
            "/a/%25ZZ",
            "/a/%23%3f",
            "/a/%fF",
            "/a?query=%zz",
            "/a/%2F?q=%",
        ] {
            assert!(!malformed_path(&target.parse().unwrap()), "{target}");
        }
    }
}
