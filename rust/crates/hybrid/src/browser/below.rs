//! Serves the part of the emulator that a host name of AWS stands for. A viewer and
//! an origin can stream for longer than a call of an API lasts.
use super::{
    site::{self, Body, Later, Site, bare, empty, host, incoming, plain},
    target::decoded,
};
use crate::emulator::{Emulator, dot_segment};
use http::{
    HeaderMap, HeaderName, HeaderValue, StatusCode, Version,
    header::{CONNECTION, CONTENT_LENGTH, ORIGIN, TE, UPGRADE},
};
use hyper::{Request, Response, upgrade::OnUpgrade};
use hyper_util::rt::TokioIo;
use std::sync::Arc;

pub struct Below {
    emulator: Arc<Emulator>,
    root: String,
}

/// Hop-by-hop headers belong to one connection, not to the request.
const HOP: [&str; 9] = [
    "connection",
    "proxy-connection",
    "keep-alive",
    "proxy-authenticate",
    "proxy-authorization",
    "te",
    "trailer",
    "transfer-encoding",
    "upgrade",
];

fn listed<'a>(headers: &'a HeaderMap, name: &HeaderName) -> impl Iterator<Item = &'a str> {
    let values = headers.get_all(name).into_iter();
    values
        .filter_map(|value| value.to_str().ok())
        .flat_map(|value| value.split(','))
        .map(str::trim)
}

fn remove_hop(headers: &mut HeaderMap) {
    let named: Vec<HeaderName> = listed(headers, &CONNECTION)
        .filter_map(|name| name.parse().ok())
        .collect();
    for name in named {
        headers.remove(name);
    }
    for name in HOP {
        headers.remove(name);
    }
}

/// The protocol that a client or a service wants to change to.
fn upgrade(headers: &HeaderMap) -> Option<HeaderValue> {
    let asked = listed(headers, &CONNECTION).any(|name| name.eq_ignore_ascii_case("upgrade"));
    headers.get(UPGRADE).filter(|_| asked).cloned()
}

fn change(headers: &mut HeaderMap, protocol: &HeaderValue) {
    headers.insert(CONNECTION, HeaderValue::from_static("Upgrade"));
    headers.insert(UPGRADE, protocol.clone());
}

/// The values of Sec-Fetch-Site for the emulator. It refuses a viewer that comes
/// from another site, and one that states only its Origin. CloudFront refuses
/// neither. The emulator reads the first value only, and the origin gets all of them,
/// so it can still refuse another site.
fn fetch_sites(headers: &HeaderMap, host: &str) -> Vec<HeaderValue> {
    let none = || HeaderValue::from_static("none");
    let sites: Vec<_> = headers.get_all("sec-fetch-site").iter().cloned().collect();
    let origins: Vec<_> = headers.get_all(ORIGIN).iter().collect();
    match (&sites[..], &origins[..]) {
        ([], []) => sites,
        ([first, ..], _) if first == "same-origin" || first == "none" => sites,
        ([_, ..], _) => std::iter::once(none()).chain(sites).collect(),
        ([], [origin]) if origin.as_bytes() == format!("https://{host}").as_bytes() => {
            vec![HeaderValue::from_static("same-origin")]
        }
        _ => vec![none(), HeaderValue::from_static("cross-site")],
    }
}

/// The emulator takes this for the start of a whole URL, also in a query. It then
/// reads another path, and finds nothing there.
fn no_url(text: &str) -> String {
    text.replace("://", "%3A//")
}

impl Below {
    pub fn new(emulator: Arc<Emulator>, root: impl Into<String>) -> Self {
        let root = root.into();
        Self { emulator, root }
    }

    pub fn root(&self) -> &str {
        &self.root
    }

    async fn relay(&self, request: Request<Body>) -> Result<Response<Body>, site::Error> {
        let host = host(&request).to_owned();
        let (mut parts, body) = request.into_parts();
        let trailers = listed(&parts.headers, &TE).any(|t| t.eq_ignore_ascii_case("trailers"));
        let protocol = upgrade(&parts.headers);
        let near = parts.extensions.remove::<OnUpgrade>();
        remove_hop(&mut parts.headers);
        if let Some(protocol) = &protocol {
            change(&mut parts.headers, protocol);
        }
        if trailers {
            parts
                .headers
                .insert(TE, HeaderValue::from_static("trailers"));
        }
        let sites = fetch_sites(&parts.headers, &host);
        parts.headers.remove("sec-fetch-site");
        for site in sites {
            parts.headers.append("sec-fetch-site", site);
        }
        let mut target = format!("{}{}", self.root, no_url(parts.uri.path()));
        if let Some(query) = parts.uri.query() {
            target = format!("{target}?{}", no_url(query));
        }
        parts.uri = target.parse()?;
        parts.version = Version::HTTP_11;
        let request = Request::from_parts(parts, body);
        let mut reply = self.emulator.stream(request).await?;
        if reply.status() == StatusCode::SWITCHING_PROTOCOLS {
            let agreed =
                upgrade(reply.headers()).filter(|agreed| Some(agreed) == protocol.as_ref());
            let Some((near, agreed)) = near.zip(agreed) else {
                return Err("the service changed to another protocol".into());
            };
            let far = hyper::upgrade::on(&mut reply);
            tokio::spawn(async move {
                let (mut near, mut far) = (TokioIo::new(near.await?), TokioIo::new(far.await?));
                tokio::io::copy_bidirectional(&mut near, &mut far).await?;
                Ok::<_, site::Error>(())
            });
            let (mut parts, _) = reply.into_parts();
            remove_hop(&mut parts.headers);
            change(&mut parts.headers, &agreed);
            return Ok(Response::from_parts(parts, empty()));
        }
        let (mut parts, body) = reply.into_parts();
        remove_hop(&mut parts.headers);
        Ok(Response::from_parts(parts, incoming(body)))
    }
}

/// Whether a viewer names a path that stays below the root.
pub fn stays<T>(request: &Request<T>) -> bool {
    request.uri().authority().is_none()
        && decoded(request.uri().path())
            .is_some_and(|path| path.starts_with('/') && !dot_segment(&path.replace('\\', "/")))
}

impl Site for Below {
    fn handle<'a>(&'a self, request: Request<Body>) -> Later<'a> {
        Box::pin(async move {
            if !stays(&request) {
                return plain(StatusCode::BAD_REQUEST, "Invalid viewer request");
            }
            self.relay(request)
                .await
                .unwrap_or_else(|_| bare(StatusCode::BAD_GATEWAY))
        })
    }
}

/// How many bytes a request says that it brings. Nothing if it does not say so.
pub fn stated_length<T>(request: &Request<T>) -> Option<u64> {
    let headers = request.headers();
    if headers.contains_key(http::header::TRANSFER_ENCODING) {
        return None;
    }
    let length = headers.get(CONTENT_LENGTH);
    length.map_or(Some(0), |length| length.to_str().ok()?.parse().ok())
}

#[test]
fn the_emulator_reads_one_site_and_the_origin_all() {
    let read = |pairs: &[(&'static str, &'static str)]| {
        let mut headers = HeaderMap::new();
        for (name, value) in pairs {
            headers.append(*name, HeaderValue::from_static(value));
        }
        let sites = fetch_sites(&headers, "a.test");
        let texts: Vec<_> = sites
            .iter()
            .map(|v| v.to_str().unwrap().to_owned())
            .collect();
        texts.join(",")
    };
    assert_eq!(read(&[]), "");
    assert_eq!(read(&[("sec-fetch-site", "none")]), "none");
    assert_eq!(read(&[("sec-fetch-site", "cross-site")]), "none,cross-site");
    assert_eq!(read(&[("origin", "https://a.test")]), "same-origin");
    assert_eq!(read(&[("origin", "https://b.test")]), "none,cross-site");
}
