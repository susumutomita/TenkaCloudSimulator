//! One GET request to a public HTTPS address, through the proxy of the environment if
//! there is one, as Go's net/http sends it.
use crate::{clock::Ctx, form::unescape};
use anyhow::{Context, Result, anyhow, bail, ensure};
use base64::{Engine, prelude::BASE64_STANDARD};
use http::{
    Method, Request, Uri,
    header::{HOST, LOCATION, PROXY_AUTHORIZATION},
};
use http_body_util::{BodyExt, Empty};
use hyper::{body::Bytes, client::conn::http1};
use hyper_util::rt::TokioIo;
use openssl::{
    ssl::{SslConnector, SslMethod, SslVersion},
    x509::X509,
};
use std::{net::IpAddr, pin::Pin, time::Duration};
use tokio::{
    io::{AsyncRead, AsyncWrite},
    net::TcpStream,
};
use tokio_openssl::SslStream;

const CONNECT: Duration = Duration::from_secs(30);
const HANDSHAKE: Duration = Duration::from_secs(10);
const REDIRECTS: usize = 10;

/// Where the systems keep the certificates of public authorities.
const AUTHORITIES: [&str; 7] = [
    "/etc/ssl/certs/ca-certificates.crt",
    "/etc/pki/tls/certs/ca-bundle.crt",
    "/etc/ssl/ca-bundle.pem",
    "/etc/pki/tls/cacert.pem",
    "/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
    "/etc/ssl/cert.pem",
    "/opt/homebrew/etc/ca-certificates/cert.pem",
];

trait Stream: AsyncRead + AsyncWrite + Unpin + Send {}
impl<T: AsyncRead + AsyncWrite + Unpin + Send> Stream for T {}
type Connection = Box<dyn Stream>;

/// The value of the first of these variables that has one.
fn environment(names: [&str; 2]) -> String {
    let values = names.iter().filter_map(|name| std::env::var(name).ok());
    values
        .into_iter()
        .find(|value| !value.is_empty())
        .unwrap_or_default()
}

/// Whether requests to a host go around the proxy.
fn direct(host: &str, port: u16, without: &str) -> bool {
    let address = host.trim_matches(['[', ']']).parse::<IpAddr>().ok();
    if host == "localhost" || address.is_some_and(|address| address.is_loopback()) {
        return true;
    }
    without.split(',').any(|entry| {
        let entry = entry.trim().to_ascii_lowercase();
        if entry == "*" {
            return true;
        }
        let (name, own) = match entry.rsplit_once(':') {
            Some((name, own)) if !name.contains(':') => (name, Some(own)),
            _ => (entry.as_str(), None),
        };
        if name.is_empty() || own.is_some_and(|own| own != port.to_string()) {
            return false;
        }
        if let Some(address) = address {
            return name.parse() == Ok(address);
        }
        let name = name.strip_prefix('*').unwrap_or(name);
        let below = |name: &str| host.ends_with(&format!(".{name}"));
        match name.strip_prefix('.') {
            Some(name) => below(name),
            None => host == name || below(name),
        }
    })
}

#[expect(
    clippy::disallowed_methods,
    reason = "the public authorities of this computer"
)]
fn trusted() -> Result<SslConnector> {
    let mut tls = SslConnector::builder(SslMethod::tls_client())?;
    tls.set_min_proto_version(Some(SslVersion::TLS1_2))?;
    let own = std::env::var("SSL_CERT_FILE").ok();
    let files = match &own {
        Some(file) => vec![file.as_str()],
        None => AUTHORITIES.to_vec(),
    };
    let data = files.into_iter().find_map(|file| std::fs::read(file).ok());
    let data = data.context("this computer has no file with the public certificate authorities")?;
    for certificate in X509::stack_from_pem(&data)? {
        // A file can have the same certificate twice.
        let _ = tls.cert_store_mut().add_cert(certificate);
    }
    Ok(tls.build())
}

async fn secure(stream: Connection, host: &str) -> Result<Connection> {
    let host = host.trim_matches(['[', ']']);
    let mut stream = SslStream::new(trusted()?.configure()?.into_ssl(host)?, stream)?;
    tokio::time::timeout(HANDSHAKE, Pin::new(&mut stream).connect())
        .await
        .context("the TLS handshake took too long")??;
    Ok(Box::new(stream))
}

async fn plain(host: &str, port: u16) -> Result<Connection> {
    let address = (host.trim_matches(['[', ']']), port);
    let stream = tokio::time::timeout(CONNECT, TcpStream::connect(address))
        .await
        .with_context(|| format!("dial {host}:{port}: i/o timeout"))?
        .with_context(|| format!("dial {host}:{port}"))?;
    Ok(Box::new(stream))
}

/// A connection to `host` behind a proxy.
async fn tunnel(proxy: &str, host: &str, port: u16) -> Result<Connection> {
    let named = if proxy.contains("://") {
        proxy.to_owned()
    } else {
        format!("http://{proxy}")
    };
    let invalid = || anyhow!("invalid proxy address in the environment");
    let uri: Uri = named.parse().map_err(|_| invalid())?;
    let authority = uri.authority().ok_or_else(invalid)?;
    let encrypted = match uri.scheme_str() {
        Some("http") => false,
        Some("https") => true,
        _ => bail!("the proxy in the environment must use http or https"),
    };
    let own = uri.port_u16().unwrap_or(if encrypted { 443 } else { 80 });
    let mut stream = plain(authority.host(), own).await?;
    if encrypted {
        stream = secure(stream, authority.host()).await?;
    }
    let (mut sender, connection) = http1::handshake(TokioIo::new(stream)).await?;
    tokio::spawn(connection.with_upgrades());
    let target = format!("{host}:{port}");
    let mut request = Request::builder()
        .method(Method::CONNECT)
        .uri(&target)
        .header(HOST, &target);
    if let Some((user, _)) = authority.as_str().rsplit_once('@') {
        let user = unescape(user).ok_or_else(invalid)?;
        let user = if user.contains(':') { user } else { user + ":" };
        let basic = format!("Basic {}", BASE64_STANDARD.encode(user));
        request = request.header(PROXY_AUTHORIZATION, basic);
    }
    let reply = sender.send_request(request.body(Empty::<Bytes>::new())?);
    let reply = reply.await?;
    ensure!(reply.status() == 200, "the proxy: {}", reply.status());
    Ok(Box::new(TokioIo::new(hyper::upgrade::on(reply).await?)))
}

async fn fetch(url: &str, limit: usize) -> Result<Vec<u8>> {
    let mut uri: Uri = url.parse()?;
    for _ in 0..REDIRECTS {
        ensure!(uri.scheme_str() == Some("https"), "unsupported protocol");
        let host = uri.host().context("no Host in request URL")?.to_lowercase();
        let port = uri.port_u16().unwrap_or(443);
        let proxy = environment(["HTTPS_PROXY", "https_proxy"]);
        let stream =
            if proxy.is_empty() || direct(&host, port, &environment(["NO_PROXY", "no_proxy"])) {
                plain(&host, port).await?
            } else {
                tunnel(&proxy, &host, port).await?
            };
        let stream = TokioIo::new(secure(stream, &host).await?);
        let (mut sender, connection) = http1::handshake(stream).await?;
        tokio::spawn(connection);
        let authority = uri.authority().map(|one| one.as_str()).unwrap_or_default();
        let request = Request::builder()
            .uri(uri.path_and_query().map_or("/", |target| target.as_str()))
            .header(HOST, authority)
            .header("user-agent", "TenkaCloudSimulator")
            .body(Empty::<Bytes>::new())?;
        let reply = sender.send_request(request).await?;
        if reply.status().is_redirection()
            && let Some(next) = reply.headers().get(LOCATION)
        {
            let next: Uri = next.to_str()?.parse()?;
            uri = match next.authority() {
                Some(_) => next,
                None => format!("https://{authority}{next}").parse()?,
            };
            continue;
        }
        ensure!(reply.status() == 200, "{}", reply.status());
        let mut body = reply.into_body();
        let mut content = Vec::new();
        while let Some(frame) = body.frame().await {
            if let Ok(data) = frame?.into_data() {
                content.extend_from_slice(&data[..data.len().min(limit - content.len())]);
                if content.len() == limit {
                    break;
                }
            }
        }
        return Ok(content);
    }
    bail!("stopped after {REDIRECTS} redirects")
}

pub async fn get(ctx: &Ctx, url: &str, limit: usize) -> Result<Vec<u8>> {
    ctx.check()?;
    tokio::select! {
        content = fetch(url, limit) => content,
        ended = ctx.end() => Err(ended.into()),
    }
}

#[test]
fn the_environment_names_hosts_without_a_proxy() {
    let host = "files.pythonhosted.org";
    for without in [
        "*",
        "pythonhosted.org",
        ".pythonhosted.org",
        "*.pythonhosted.org",
        "a.example, files.pythonhosted.org:443",
    ] {
        assert!(direct(host, 443, without), "{without}");
    }
    for without in [
        "",
        "hosted.org",
        ".files.pythonhosted.org",
        "pythonhosted.org:80",
    ] {
        assert!(!direct(host, 443, without), "{without}");
    }
    assert!(direct("127.0.0.1", 443, "") && direct("10.1.2.3", 443, "10.1.2.3"));
}
