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
use tenka_simulator::{NativeHost, Simulator, keys::operator_token, schema};
use tenkacloud_simulator::Options;
use tokio::{net::TcpListener, task::JoinSet};

// net/http rejects a malformed path before the handler can observe it.
// Hyper permits literal '%' bytes. Leave query validation to each protocol.
fn malformed_path(uri: &hyper::Uri) -> bool {
    uri.path().split('%').skip(1).any(|suffix| {
        !suffix
            .as_bytes()
            .get(..2)
            .is_some_and(|pair| pair.iter().all(u8::is_ascii_hexdigit))
    })
}

async fn dispatch(
    tls: bool,
    peer: std::net::SocketAddr,
    sim: Arc<Simulator<NativeHost>>,
    req: Request<Incoming>,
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
    // Keep one byte past the form limit. The authenticated route chooses the
    // exact error (including method and permission checks before decoding).
    let limit = if tenka_simulator::management::iam_path(parts.uri.path()) {
        (32 << 10) + 1
    } else if parts
        .headers
        .get("authorization")
        .and_then(|v| v.to_str().ok())
        .is_some_and(tenka_sim_rules::sdk::reserved)
    {
        (256 << 10) + 1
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
        Ok::<_, hyper::Error>(bytes)
    };
    let http11 = parts.version == hyper::Version::HTTP_11;
    let mut response = match tokio::time::timeout(Duration::from_secs(30), read).await {
        Ok(Ok(bytes)) => sim.handle(Request::from_parts(parts, bytes)),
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
    if http11 && response.status() == hyper::StatusCode::PAYLOAD_TOO_LARGE {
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

#[tokio::main]
pub async fn run(opts: Options) -> Result<()> {
    if opts.command().is_empty() && opts.get("print-aws-catalog-services") == Some("true") {
        std::io::stdout().write_all(include_bytes!("../../../../docs/aws-catalog-services.md"))?;
        return Ok(());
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
    let startup = tenkacloud_simulator::startup::schema_options(&opts)?;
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
    let state = schema::open(Path::new(opts.get("state").unwrap()), &startup, &host)
        .map_err(anyhow::Error::from_boxed)?;
    let token = if development {
        None
    } else {
        Some(operator_token(Path::new(path), &host)?)
    };
    let sim = Arc::new(
        match &token {
            Some(value) => {
                Simulator::new(host, value, state).and_then(|sim| sim.with_remote_host(remote))
            }
            None => Simulator::development(host, addr, state),
        }
        .and_then(|sim| sim.with_ssm_key(key))
        .map_err(anyhow::Error::msg)?,
    );
    // The SDK endpoint file is observable before the startup line.
    let stop = shutdown()?;
    let profile = opts
        .get("aws-sdk-dir")
        .filter(|dir| !dir.is_empty())
        .map(|dir| {
            crate::profile::Profile::create(
                Path::new(dir),
                addr,
                token.as_deref().unwrap_or_default(),
            )
        })
        .transpose()?;
    let scheme = if profile.is_some() { "https" } else { "http" };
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
    }
    let mut workers = JoinSet::new();
    tokio::pin!(stop);
    let (close, _) = tokio::sync::watch::channel(false);
    loop {
        tokio::select! {
            result=&mut stop=>{result?;break}
            _=workers.join_next(),if !workers.is_empty()=>{}
            socket=listener.accept(),if workers.len()<1024=>{
                let (socket,peer)=socket?;
                let sim=sim.clone();
                let tls=profile.as_ref().map(|p|p.acceptor.clone());
                let mut closing=close.subscribe();
                workers.spawn(async move {
                    let secure=tls.is_some();
                    let Ok(socket)=crate::profile::stream(socket,tls).await else{return};
                    let mut server=http1::Builder::new();
                    server.timer(TokioTimer::new()).header_read_timeout(Duration::from_secs(5)).max_buf_size(32<<10);
                    let connection=server.serve_connection(TokioIo::new(socket),service_fn(move|req|dispatch(secure,peer,sim.clone(),req))).with_upgrades();
                    tokio::pin!(connection);
                    tokio::select!{
                        _=&mut connection=>{}
                        _=closing.changed()=>{connection.as_mut().graceful_shutdown();let _=connection.await;}
                    }
                });
            }
        }
    }
    drop(listener);
    close.send_replace(true);
    let drained = tokio::time::timeout(Duration::from_secs(8), async {
        while workers.join_next().await.is_some() {}
    })
    .await;
    workers.shutdown().await;
    if let Some(profile) = profile {
        profile.close()?;
    }
    drained.map_err(|_| anyhow::anyhow!("context deadline exceeded"))?;
    Ok(())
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

#[cfg(test)]
mod tests {
    use super::malformed_path;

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
