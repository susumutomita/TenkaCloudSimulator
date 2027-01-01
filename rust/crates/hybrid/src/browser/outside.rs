//! Passes the connections of a browser on to the public hosts that they name. The
//! browser and the host encrypt them, so that the browser sees the certificate of
//! the host, and Tenka sees only the name.
use super::{entra, names};
use openssl::ssl::{NameType, SniError, Ssl, SslAcceptor, SslMethod};
use std::{
    io,
    net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr},
    pin::Pin,
    sync::{Arc, Mutex, PoisonError},
    task::{Context, Poll},
    time::Duration,
};
use tokio::{
    io::{AsyncRead, AsyncWrite, AsyncWriteExt, ReadBuf},
    net::{TcpListener, TcpStream, UdpSocket, lookup_host},
    sync::{Semaphore, watch},
    task::JoinSet,
    time::timeout,
};
use tokio_openssl::SslStream;

/// Until the browser has named its host.
const HELLO: Duration = Duration::from_secs(10);
/// As many connections as Chromium opens.
const PARALLEL: usize = 256;

/// The domains of AWS itself. A sign-in or a function URL has another one than an API.
const AWS_ZONES: [&str; 8] = [
    "amazonaws.com",
    "amazonaws.com.cn",
    "amazonaws.eu",
    "api.aws",
    "on.aws",
    "aws.amazon.com",
    "awsapps.com",
    "awsapprunner.com",
];

/// The other domains whose names an emulator answers.
const OTHER_ZONES: [&str; 4] = ["amazoncognito.com", names::ZONE, "localhost", "invalid"];

/// Whether a request for this name must not leave this computer.
pub fn own_zone(name: &str) -> bool {
    let inside = |zone: &str| {
        name.strip_suffix(zone)
            .is_some_and(|rest| rest.is_empty() || rest.ends_with('.'))
    };
    AWS_ZONES
        .iter()
        .chain(&OTHER_ZONES)
        .any(|zone| inside(zone))
}

/// Whether this is the full name of a host, in lower case.
pub fn is_host(name: &str) -> bool {
    let label = |label: &str| {
        (1..=63).contains(&label.len())
            && !label.starts_with('-')
            && !label.ends_with('-')
            && label
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
    };
    let last = name.rsplit('.').next().unwrap_or_default();
    name.len() <= 253
        && name.contains('.')
        && name.split('.').all(label)
        && last.len() >= 2
        && last.starts_with(|c: char| c.is_ascii_lowercase())
}

/// Whether an address is public. IANA lists the others as not globally reachable. A
/// cloud or a VPN can answer in them, for example with credentials of this computer,
/// and some IPv6 networks are a way to reach an IPv4 address.
pub fn is_public(address: IpAddr) -> bool {
    let v4 = |ip: Ipv4Addr| {
        let [a, b, c, _] = ip.octets();
        let reserved = a == 0
            || a >= 240
            || a == 100 && (64..128).contains(&b)
            || a == 192 && b == 0 && (c == 0 || c == 2)
            || (a, b, c) == (192, 88, 99)
            || a == 198 && (b == 18 || b == 19)
            || (a, b, c) == (198, 51, 100)
            || (a, b, c) == (203, 0, 113);
        !reserved
            && !ip.is_private()
            && !ip.is_loopback()
            && !ip.is_link_local()
            && !ip.is_multicast()
    };
    let v6 = |ip: Ipv6Addr| {
        let [a, b, c, d, e, f, g, h] = ip.segments();
        if (a, b, c, d, e, f) == (0x64, 0xff9b, 0, 0, 0, 0) {
            // A provider without IPv4 offers the public IPv4 addresses here.
            let [a, b] = g.to_be_bytes();
            let [c, d] = h.to_be_bytes();
            return v4(Ipv4Addr::new(a, b, c, d));
        }
        a & 0xe000 == 0x2000
            && !(a == 0x2001 && (b < 0x200 || b == 0xdb8))
            && a != 0x2002
            && !(a == 0x3fff && b < 0x1000)
    };
    match address.to_canonical() {
        IpAddr::V4(ip) => v4(ip),
        IpAddr::V6(ip) => v6(ip),
    }
}

/// Whether the address belongs to this computer. A system can then send from it.
async fn is_own(address: IpAddr) -> bool {
    UdpSocket::bind(SocketAddr::new(address, 0)).await.is_ok()
}

/// Connects to a public address of a host.
async fn dial(name: &str) -> io::Result<TcpStream> {
    let mut failure = io::Error::other("the name does not lead to a public address");
    for address in lookup_host((name, 443)).await? {
        if !is_public(address.ip()) || is_own(address.ip()).await {
            continue;
        }
        match timeout(Duration::from_secs(10), TcpStream::connect(address)).await {
            Ok(Ok(stream)) => return Ok(stream),
            Ok(Err(error)) => failure = error,
            Err(error) => failure = error.into(),
        }
    }
    Err(failure)
}

/// Keeps what the browser sends, and sends nothing back.
struct Heard<'a> {
    browser: &'a mut TcpStream,
    data: Vec<u8>,
}

impl AsyncRead for Heard<'_> {
    fn poll_read(
        mut self: Pin<&mut Self>,
        context: &mut Context<'_>,
        out: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        let before = out.filled().len();
        let read = Pin::new(&mut self.browser).poll_read(context, out);
        self.data.extend_from_slice(&out.filled()[before..]);
        read
    }
}

impl AsyncWrite for Heard<'_> {
    fn poll_write(self: Pin<&mut Self>, _: &mut Context<'_>, _: &[u8]) -> Poll<io::Result<usize>> {
        Poll::Ready(Err(io::ErrorKind::BrokenPipe.into()))
    }

    fn poll_flush(self: Pin<&mut Self>, _: &mut Context<'_>) -> Poll<io::Result<()>> {
        Poll::Ready(Ok(()))
    }

    fn poll_shutdown(self: Pin<&mut Self>, _: &mut Context<'_>) -> Poll<io::Result<()>> {
        Poll::Ready(Ok(()))
    }
}

/// The host that a TLS connection asks for, and everything that has been read. There
/// is no answer yet.
async fn hello(browser: &mut TcpStream) -> Option<(String, Vec<u8>)> {
    let name = Arc::new(Mutex::new(String::new()));
    let asked = name.clone();
    let mut tls = SslAcceptor::mozilla_intermediate_v5(SslMethod::tls_server()).ok()?;
    tls.set_servername_callback(move |ssl, _| {
        let name = ssl.servername(NameType::HOST_NAME).unwrap_or_default();
        *asked.lock().unwrap_or_else(PoisonError::into_inner) = name.into();
        Err(SniError::ALERT_FATAL)
    });
    let heard = Heard {
        browser,
        data: Vec::new(),
    };
    let mut stream = SslStream::new(Ssl::new(tls.build().context()).ok()?, heard).ok()?;
    let _ = timeout(HELLO, Pin::new(&mut stream).accept()).await.ok()?;
    let data = std::mem::take(&mut stream.get_mut().data);
    let name = name.lock().unwrap_or_else(PoisonError::into_inner).clone();
    Some((name, data))
}

async fn pass(mut browser: TcpStream, entra: bool) -> Option<()> {
    let (name, hello) = hello(&mut browser).await?;
    // A local program answers for the others.
    if !is_host(&name) || own_zone(&name) || entra && entra::HOSTS.contains(&name.as_str()) {
        return None;
    }
    let mut host = dial(&name).await.ok()?;
    host.write_all(&hello).await.ok()?;
    tokio::io::copy_bidirectional(&mut browser, &mut host)
        .await
        .ok()?;
    Some(())
}

/// Passes connections on until `stop` turns true. It then closes them. `entra` tells
/// that a local Entra answers for its hosts.
pub async fn serve(listener: TcpListener, entra: bool, mut stop: watch::Receiver<bool>) {
    let places = Arc::new(Semaphore::new(PARALLEL));
    let mut connections = JoinSet::new();
    loop {
        let accepted = async {
            let place = places.clone().acquire_owned().await.ok()?;
            Some((place, listener.accept().await))
        };
        tokio::select! {
            accepted = accepted => match accepted {
                Some((place, Ok((browser, _)))) => {
                    while connections.try_join_next().is_some() {}
                    connections.spawn(async move {
                        let _place = place;
                        pass(browser, entra).await;
                    });
                }
                Some((_, Err(_))) => tokio::time::sleep(crate::clock::TICK).await,
                None => return,
            },
            () = super::site::ended(&mut stop) => return,
        }
    }
}

#[test]
fn only_public_hosts_are_outside() {
    for name in ["example.com", "a-b.example.co"] {
        assert!(is_host(name) && !own_zone(name), "{name}");
    }
    for name in [
        "",
        "localhost",
        "a..b",
        "-a.test",
        "a.1",
        "A.test",
        "1.2.3.4",
    ] {
        assert!(!is_host(name), "{name}");
    }
    for name in [
        "s3.amazonaws.com",
        "amazonaws.com",
        "x.cloudfront.net",
        "a.localhost",
    ] {
        assert!(own_zone(name), "{name}");
    }
    assert!(!own_zone("notamazonaws.com"));
    for (address, want) in [
        ("1.1.1.1", true),
        ("2606:4700::1111", true),
        ("64:ff9b::101:101", true),
        ("64:ff9b::a00:1", false),
        ("10.0.0.1", false),
        ("169.254.169.254", false),
        ("100.64.0.1", false),
        ("127.0.0.1", false),
        ("::1", false),
        ("fd00::1", false),
        ("2001:db8::1", false),
        ("2002:a00:1::", false),
        ("::ffff:10.0.0.1", false),
    ] {
        assert_eq!(is_public(address.parse().unwrap()), want, "{address}");
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn the_name_is_read_before_anything_is_answered() {
    use openssl::ssl::SslConnector;
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap();
    let client = tokio::spawn(async move {
        let tls = SslConnector::builder(SslMethod::tls_client())
            .unwrap()
            .build();
        let ssl = tls.configure().unwrap().into_ssl("public.test").unwrap();
        let socket = TcpStream::connect(address).await.unwrap();
        let mut stream = SslStream::new(ssl, socket).unwrap();
        let _ = Pin::new(&mut stream).connect().await;
    });
    let (mut browser, _) = listener.accept().await.unwrap();
    let (name, read) = hello(&mut browser).await.unwrap();
    assert_eq!(name, "public.test");
    assert_eq!(read.first(), Some(&22), "the start of a TLS handshake");
    drop(browser);
    client.await.unwrap();
}
