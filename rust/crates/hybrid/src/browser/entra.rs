//! The directory of a local Entra (entra-graph serve). It exists while that program
//! runs, and each run has another port and another authority. Every request therefore
//! reads both. Without the program a request fails: it never goes to Microsoft.
#![expect(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "reads the private files of a native program"
)]
use super::site::{self, Body, Later, Site, bare, incoming};
use anyhow::{Context, Result, bail};
use base64::{Engine, prelude::BASE64_STANDARD};
use http::{StatusCode, Uri, header::HOST};
use hyper::{Request, Response, client::conn::http1};
use hyper_util::rt::TokioIo;
use openssl::{
    ssl::{SslConnector, SslMethod, SslVersion},
    x509::{X509, store::X509StoreBuilder},
};
use std::{
    fs,
    io::Read,
    net::SocketAddr,
    path::{Path, PathBuf},
    pin::Pin,
    time::Duration,
};
use tokio::net::TcpStream;
use tokio_openssl::SslStream;

/// The public addresses of Microsoft Entra ID that programs have built in.
pub const HOSTS: [&str; 2] = ["graph.microsoft.com", "login.microsoftonline.com"];

/// Has the pin of an entra-saml program.
const PIN_FILE: &str = "browser-pin";
const FILE: u64 = 64 << 10;

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Directory {
    path: PathBuf,
    /// The directory is any one in `path`.
    inside: bool,
}

/// What a browser needs to open the sign-in pages of the local Entra programs. It is
/// empty while no such program runs.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct SignInPages {
    /// Of the public keys of their listeners, with commas.
    pub pins: String,
    /// In PEM, of the directory.
    pub authority: String,
}

/// The directories in `parent` that have a regular file with this name.
fn neighbours(parent: &Path, file: &str) -> Vec<PathBuf> {
    let entries = fs::read_dir(parent).into_iter().flatten().flatten();
    let mut found: Vec<_> = entries
        .filter(|entry| entry.file_type().is_ok_and(|kind| kind.is_dir()))
        .map(|entry| entry.path())
        .filter(|path| fs::symlink_metadata(path.join(file)).is_ok_and(|info| info.is_file()))
        .collect();
    found.sort();
    found
}

/// A pin becomes a part of a list in a browser's command line.
fn listed_pin(text: &str) -> Option<String> {
    let pin = BASE64_STANDARD.decode(text).ok()?;
    (pin.len() == 32).then(|| BASE64_STANDARD.encode(pin))
}

/// Reads a regular file without waiting for a writer of a pipe.
pub(crate) fn open_file(path: &Path) -> std::io::Result<fs::File> {
    let mut options = fs::OpenOptions::new();
    options.read(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.custom_flags(NONBLOCK);
    }
    let file = options.open(path)?;
    if !file.metadata()?.is_file() {
        return Err(std::io::ErrorKind::InvalidInput.into());
    }
    Ok(file)
}

#[cfg(target_os = "linux")]
const NONBLOCK: i32 = 0o4000;
#[cfg(all(unix, not(target_os = "linux")))]
const NONBLOCK: i32 = 0x4;

fn read(path: &Path) -> Result<Vec<u8>> {
    let missing = "the local Entra directory is not running";
    let mut data = Vec::new();
    open_file(path)
        .context(missing)?
        .take(FILE)
        .read_to_end(&mut data)
        .context(missing)?;
    Ok(data)
}

impl Directory {
    pub fn named(path: &Path) -> Self {
        Self {
            path: path.into(),
            inside: false,
        }
    }

    /// The programs whose private directories are in this one, whenever they start.
    pub fn neighbours(path: &Path) -> Self {
        Self {
            path: path.into(),
            inside: true,
        }
    }

    /// The directory of the program that runs now.
    fn find(&self) -> Result<PathBuf> {
        if !self.inside {
            return Ok(self.path.clone());
        }
        match &neighbours(&self.path, "graph-id")[..] {
            [] => bail!("the local Entra directory is not running"),
            [one] => Ok(one.clone()),
            _ => bail!(
                "more than one local Entra directory is running, so --entra-directory must name one"
            ),
        }
    }

    /// The files that certify the federation metadata.
    pub fn authorities(&self) -> Vec<PathBuf> {
        if !self.inside {
            return vec![self.path.join("ca.pem")];
        }
        let of = |file: &'static str, authority: &'static str| {
            let found = neighbours(&self.path, file).into_iter();
            found.map(move |directory| directory.join(authority))
        };
        of("graph-id", "ca.pem")
            .chain(of("local-ca.pem", "local-ca.pem"))
            .collect()
    }

    /// Describes the programs that run now.
    pub fn sign_in_pages(&self) -> SignInPages {
        let mut pages = SignInPages::default();
        let mut pins = Vec::new();
        if let Some((pin, authority)) = self.sign_in() {
            pins.push(pin);
            pages.authority = authority;
        }
        if self.inside {
            for directory in neighbours(&self.path, PIN_FILE) {
                let text = read(&directory.join(PIN_FILE)).unwrap_or_default();
                let text = String::from_utf8_lossy(&text);
                pins.extend(listed_pin(text.trim()));
            }
        }
        pages.pins = pins.join(",");
        pages
    }

    /// The pin and the authority of the directory, if it signs users in.
    fn sign_in(&self) -> Option<(String, String)> {
        let directory = self.find().ok()?;
        let record = read(&directory.join("saml.json")).ok()?;
        let authority = String::from_utf8(read(&directory.join("ca.pem")).ok()?).ok()?;
        let public: serde_json::Value = serde_json::from_slice(&record).ok()?;
        certificates(authority.as_bytes()).ok()?;
        let pin = listed_pin(public["tlsPin"].as_str().unwrap_or_default())?;
        Some((pin, authority))
    }

    /// The address of the program that runs now.
    pub fn address(&self) -> Result<SocketAddr> {
        let endpoint = read(&self.find()?.join("endpoint"))?;
        local_origin(String::from_utf8_lossy(&endpoint).trim()).context(NO_ADDRESS)
    }

    pub(crate) async fn send(&self, request: Request<Body>) -> Result<Response<Body>, site::Error> {
        let address = self.address()?;
        let authority = read(&self.find()?.join("ca.pem"))?;
        let mut roots = X509StoreBuilder::new()?;
        for certificate in certificates(&authority)? {
            roots.add_cert(certificate)?;
        }
        let mut tls = SslConnector::builder(SslMethod::tls_client())?;
        tls.set_cert_store(roots.build());
        tls.set_min_proto_version(Some(SslVersion::TLS1_2))?;
        let tls = tls
            .build()
            .configure()?
            .into_ssl(&address.ip().to_string())?;
        let socket = TcpStream::connect(address).await?;
        socket.set_nodelay(true)?;
        let mut stream = SslStream::new(tls, socket)?;
        tokio::time::timeout(Duration::from_secs(10), Pin::new(&mut stream).connect()).await??;
        let (mut sender, connection) = http1::Builder::new()
            .title_case_headers(true)
            .handshake(TokioIo::new(stream))
            .await?;
        tokio::spawn(connection);
        let (mut parts, body) = request.into_parts();
        parts.headers.insert(HOST, address.to_string().parse()?);
        let target = parts.uri.path_and_query().map_or("/", |t| t.as_str());
        parts.uri = target.parse::<Uri>()?;
        parts.version = http::Version::HTTP_11;
        let reply = sender
            .send_request(Request::from_parts(parts, body))
            .await?;
        Ok(reply.map(incoming))
    }
}

const NO_ADDRESS: &str = "the local Entra directory has no address on 127.0.0.1 or no CA";

fn certificates(authority: &[u8]) -> Result<Vec<X509>> {
    let certificates = X509::stack_from_pem(authority).unwrap_or_default();
    if certificates.is_empty() {
        bail!(NO_ADDRESS);
    }
    Ok(certificates)
}

/// Reads `https://127.0.0.1:<port>`.
pub(crate) fn local_origin(text: &str) -> Option<SocketAddr> {
    let port = text.strip_prefix("https://127.0.0.1:")?;
    let digits = (1..=5).contains(&port.len()) && port.bytes().all(|b| b.is_ascii_digit());
    if !digits || port.starts_with('0') {
        return None;
    }
    Some(([127, 0, 0, 1], port.parse().ok()?).into())
}

/// Sends a request for one of `HOSTS` to the local Entra. Without one the answer is
/// that of a broken gateway.
impl Site for Directory {
    fn handle<'a>(&'a self, request: Request<Body>) -> Later<'a> {
        Box::pin(async move {
            self.send(request)
                .await
                .unwrap_or_else(|_| bare(StatusCode::BAD_GATEWAY))
        })
    }
}

#[test]
fn neighbours_are_found_while_they_run() {
    let parent = tempfile::tempdir().unwrap();
    let all = Directory::neighbours(parent.path());
    assert!(all.address().is_err() && all.authorities().is_empty());
    assert_eq!(all.sign_in_pages(), SignInPages::default());
    let add = |name: &str, files: &[(&str, &str)]| {
        let directory = parent.path().join(name);
        fs::create_dir(&directory).unwrap();
        for (file, text) in files {
            fs::write(directory.join(file), text).unwrap();
        }
        directory
    };
    let pin = BASE64_STANDARD.encode([7; 32]);
    let graph = add(
        "graph",
        &[("graph-id", "1"), ("endpoint", "https://127.0.0.1:4711\n")],
    );
    let saml = add("saml", &[("local-ca.pem", ""), ("browser-pin", &pin)]);
    add("other", &[("browser-pin", "a,b")]);
    assert_eq!(all.address().unwrap().port(), 4711);
    assert_eq!(
        all.authorities(),
        [graph.join("ca.pem"), saml.join("local-ca.pem")]
    );
    assert_eq!(all.sign_in_pages().pins, pin);
    add("second", &[("graph-id", "2")]);
    assert!(all.address().is_err());
    assert!(Directory::named(&graph).address().is_ok());
    for wrong in [
        "https://127.0.0.1:0",
        "https://127.0.0.1:1/",
        "http://127.0.0.1:1",
    ] {
        assert!(local_origin(wrong).is_none(), "{wrong}");
    }
}
