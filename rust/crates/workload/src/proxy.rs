//! Leads the requests for one host to an HTTPS service on this machine, as
//! the reverse proxy of net/http does.
use crate::service::{self, Body, Handler, Reply, empty, incoming, refusal};
use http::{
    HeaderMap, HeaderName, HeaderValue,
    header::{CONNECTION, HOST, TE, UPGRADE},
};
use hyper::{Request, Response, StatusCode, body::Incoming, upgrade::OnUpgrade};
use hyper_util::rt::TokioIo;
use openssl::ssl::SslConnector;
use std::{collections::BTreeMap, net::SocketAddr, sync::Arc};

// Hop-by-hop headers belong to one connection, not to the request.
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
const FORWARDED: [&str; 4] = [
    "forwarded",
    "x-forwarded-for",
    "x-forwarded-host",
    "x-forwarded-proto",
];

fn remove_hop(headers: &mut HeaderMap) {
    let named: Vec<HeaderName> = headers
        .get_all(CONNECTION)
        .iter()
        .filter_map(|value| value.to_str().ok())
        .flat_map(|value| value.split(','))
        .filter_map(|name| name.trim().parse().ok())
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
    let asked = headers.get_all(CONNECTION).iter().any(|value| {
        value.to_str().is_ok_and(|value| {
            value
                .split(',')
                .any(|t| t.trim().eq_ignore_ascii_case("upgrade"))
        })
    });
    headers.get(UPGRADE).filter(|_| asked).cloned()
}

fn change(headers: &mut HeaderMap, protocol: &HeaderValue) {
    headers.insert(CONNECTION, HeaderValue::from_static("Upgrade"));
    headers.insert(UPGRADE, protocol.clone());
}

/// A query that two servers could read in different ways is written again
/// without the parameters that cannot be read.
fn clean(query: &str) -> String {
    let escaped = |text: &str| {
        text.split('%').skip(1).all(|part| {
            part.as_bytes()
                .get(..2)
                .is_some_and(|pair| pair.iter().all(u8::is_ascii_hexdigit))
        })
    };
    if !query.contains(';') && escaped(query) {
        return query.to_owned();
    }
    let mut values: BTreeMap<String, Vec<String>> = BTreeMap::new();
    for part in query.split('&') {
        if !part.contains(';') && escaped(part) {
            for (name, value) in form_urlencoded::parse(part.as_bytes()) {
                values.entry(name.into()).or_default().push(value.into());
            }
        }
    }
    let mut out = form_urlencoded::Serializer::new(String::new());
    for (name, values) in &values {
        out.extend_pairs(values.iter().map(|value| (name, value)));
    }
    // url.QueryEscape keeps "~" and escapes "*".
    out.finish().replace('*', "%2A").replace("%7E", "~")
}

pub struct Proxy {
    address: SocketAddr,
    tls: SslConnector,
}

impl Proxy {
    pub fn new(address: SocketAddr, tls: SslConnector) -> Self {
        Self { address, tls }
    }

    async fn relay(&self, request: Request<Incoming>) -> Result<Response<Body>, service::Error> {
        let (mut parts, body) = request.into_parts();
        let trailers = parts.headers.get_all(TE).iter().any(|value| {
            value.to_str().is_ok_and(|value| {
                value
                    .split(',')
                    .any(|token| token.trim().eq_ignore_ascii_case("trailers"))
            })
        });
        let upgrade = upgrade(&parts.headers);
        let near = parts.extensions.remove::<OnUpgrade>();
        remove_hop(&mut parts.headers);
        if let Some(protocol) = &upgrade {
            change(&mut parts.headers, protocol);
        }
        if trailers {
            parts
                .headers
                .insert(TE, HeaderValue::from_static("trailers"));
        }
        for name in FORWARDED {
            parts.headers.remove(name);
        }
        let address = self.address.to_string();
        parts.headers.insert(HOST, HeaderValue::from_str(&address)?);
        let path = parts.uri.path();
        parts.uri = match parts.uri.query() {
            Some(query) => format!("{path}?{}", clean(query)).parse()?,
            None => path.parse()?,
        };
        parts.version = hyper::Version::HTTP_11;
        let request = Request::from_parts(parts, incoming(body));
        let name = self.address.ip().to_string();
        let mut response = service::send(self.address, &self.tls, &name, request).await?;
        if response.status() == StatusCode::SWITCHING_PROTOCOLS {
            let protocol = self::upgrade(response.headers());
            let (Some(near), Some(protocol)) =
                (near, protocol.filter(|p| Some(p) == upgrade.as_ref()))
            else {
                return Err("the service changed to another protocol".into());
            };
            let far = hyper::upgrade::on(&mut response);
            tokio::spawn(async move {
                let (mut near, mut far) = (TokioIo::new(near.await?), TokioIo::new(far.await?));
                tokio::io::copy_bidirectional(&mut near, &mut far).await?;
                Ok::<_, service::Error>(())
            });
            let (mut parts, _) = response.into_parts();
            change(&mut parts.headers, &protocol);
            return Ok(Response::from_parts(parts, empty()));
        }
        let (mut parts, body) = response.into_parts();
        remove_hop(&mut parts.headers);
        Ok(Response::from_parts(parts, incoming(body)))
    }
}

impl Handler for Proxy {
    fn handle<'a>(&'a self, request: Request<Incoming>) -> Reply<'a> {
        Box::pin(async {
            self.relay(request).await.unwrap_or_else(|_| {
                let mut response = Response::new(empty());
                *response.status_mut() = StatusCode::BAD_GATEWAY;
                response
            })
        })
    }
}

/// Sends the requests for each name to its service.
pub struct Hosts(pub BTreeMap<String, Arc<dyn Handler>>);

impl Handler for Hosts {
    fn handle<'a>(&'a self, request: Request<Incoming>) -> Reply<'a> {
        match self.0.get(&service::host(&request).to_lowercase()) {
            Some(service) => service.handle(request),
            None => {
                Box::pin(async { refusal(StatusCode::MISDIRECTED_REQUEST, "unknown build host") })
            }
        }
    }
}

#[cfg(test)]
mod tests {
    #[test]
    fn an_ambiguous_query_is_written_again() {
        for (query, want) in [
            ("at=noon&b=%20x", "at=noon&b=%20x"),
            ("b=1;c=2&a=x%zz&z=~*&a=1+2", "a=1+2&z=~%2A"),
        ] {
            assert_eq!(super::clean(query), want);
        }
    }
}
