//! Fixed test trust for programs that check ID tokens. It is no OpenID Provider:
//! there is no discovery, no sign-in and no token endpoint.
use super::{Arrival, Reply, Request};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use http::{HeaderValue, Method, StatusCode, header};
use openssl::{
    error::ErrorStack,
    hash::MessageDigest,
    pkey::{PKey, Private},
    rsa::Rsa,
    sign::Signer,
};
use serde::Serialize;
use serde_json::json;
use sha2::{Digest, Sha256};
use std::net::{IpAddr, Ipv4Addr, SocketAddrV4};

const ISSUER_PATH: &str = "/_simulator/azure/entra/v2.0";
pub const METADATA_PATH: &str = "/_simulator/azure/entra/v2.0/verification-metadata.json";
pub const KEYS_PATH: &str = "/_simulator/azure/entra/discovery/v2.0/keys";
const AUDIENCE: &str = "urn:tenkacloud:simulator:test:entra";
const SUBJECT: &str = "synthetic-fixture-user";
const PROFILE: &str = "tenkacloud-simulator-entra-verification-fixture-v1";
const LIFETIME: i64 = 60;

/// What a verifier has to know in advance.
#[derive(Serialize)]
pub struct Metadata {
    fixture_profile: &'static str,
    issuer: String,
    jwks_uri: String,
    expected_audience: &'static str,
    id_token_signing_alg_values_supported: [&'static str; 1],
}

pub struct VerificationFixture {
    address: SocketAddrV4,
    key: PKey<Private>,
    key_id: String,
    modulus: String,
}

impl VerificationFixture {
    /// A fixture with a new key. Its listener has to be at `address` already,
    /// because the address is a part of every name in the metadata.
    pub fn new(address: SocketAddrV4) -> Result<Self, String> {
        if *address.ip() != Ipv4Addr::LOCALHOST || address.port() == 0 {
            return Err("Entra verification fixture needs an assigned 127.0.0.1 port".into());
        }
        Self::create(address).map_err(|error| error.to_string())
    }

    fn create(address: SocketAddrV4) -> Result<Self, ErrorStack> {
        let key = Rsa::generate(2048)?;
        Ok(Self {
            address,
            key_id: URL_SAFE_NO_PAD.encode(Sha256::digest(key.public_key_to_der_pkcs1()?)),
            modulus: URL_SAFE_NO_PAD.encode(key.n().to_vec()),
            key: PKey::from_rsa(key)?,
        })
    }

    pub fn metadata(&self) -> Metadata {
        let origin = format!("http://{}", self.address);
        Metadata {
            fixture_profile: PROFILE,
            issuer: format!("{origin}{ISSUER_PATH}"),
            jwks_uri: format!("{origin}{KEYS_PATH}"),
            expected_audience: AUDIENCE,
            id_token_signing_alg_values_supported: ["RS256"],
        }
    }

    /// Signs the one synthetic user for the one audience. Only the program that
    /// starts the fixture gets this token, never a caller over HTTP. `now` is in
    /// seconds since 1970.
    pub fn test_id_token(&self, nonce: &str, now: i64) -> Result<String, String> {
        let safe = |b: u8| b.is_ascii_alphanumeric() || b == b'-' || b == b'_';
        if !(16..=96).contains(&nonce.len()) || !nonce.bytes().all(safe) {
            return Err("test ID-token nonce must be 16–96 URL-safe characters".into());
        }
        let header = json!({"alg": "RS256", "typ": "JWT", "kid": self.key_id});
        let claims = json!({
            "iss": self.metadata().issuer, "aud": AUDIENCE, "sub": SUBJECT,
            "nonce": nonce, "iat": now, "exp": now + LIFETIME,
        });
        let [header, claims] =
            [header, claims].map(|part| URL_SAFE_NO_PAD.encode(part.to_string()));
        let input = format!("{header}.{claims}");
        let signature = Signer::new(MessageDigest::sha256(), &self.key)
            .and_then(|mut signer| signer.sign_oneshot_to_vec(input.as_bytes()))
            .map_err(|error| error.to_string())?;
        Ok(format!("{input}.{}", URL_SAFE_NO_PAD.encode(signature)))
    }

    pub fn handle(&self, request: &Request) -> Reply {
        let mut reply = self.answer(request);
        let headers = reply.headers_mut();
        headers.insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
        let nosniff = HeaderValue::from_static("nosniff");
        headers.insert(header::X_CONTENT_TYPE_OPTIONS, nosniff);
        reply
    }

    fn answer(&self, request: &Request) -> Reply {
        let body = match request.uri().path() {
            METADATA_PATH if self.admits(request) => serde_json::to_string(&self.metadata()),
            KEYS_PATH if self.admits(request) => serde_json::to_string(&json!({"keys": [{
                "kty": "RSA", "use": "sig", "alg": "RS256", "kid": self.key_id,
                "n": self.modulus, "e": "AQAB",
            }]})),
            _ => return text(StatusCode::NOT_FOUND, "404 page not found\n"),
        };
        if request.method() != Method::GET {
            let mut reply = text(StatusCode::METHOD_NOT_ALLOWED, "GET required\n");
            let get = HeaderValue::from_static("GET");
            reply.headers_mut().insert(header::ALLOW, get);
            return reply;
        }
        let headers = request.headers();
        if headers.contains_key(header::TRANSFER_ENCODING)
            || headers
                .get(header::CONTENT_LENGTH)
                .is_some_and(|n| n != "0")
        {
            return text(StatusCode::BAD_REQUEST, "request body not supported\n");
        }
        match body {
            Ok(body) => typed("application/json", format!("{body}\n")),
            Err(_) => text(StatusCode::INTERNAL_SERVER_ERROR, "Internal Server Error\n"),
        }
    }

    // Only a program of this computer that names the fixture by its address, and
    // that neither comes through a proxy nor sends a credential.
    fn admits(&self, request: &Request) -> bool {
        let arrival = request.extensions().get::<Arrival>();
        let host = request.headers().get(header::HOST);
        arrival.is_some_and(|arrival| {
            arrival.peer.ip() == IpAddr::V4(Ipv4Addr::LOCALHOST) && !arrival.absolute
        }) && host.is_some_and(|host| *host == *self.address.to_string())
            && request.uri().query().is_none()
            && ![
                "authorization",
                "cookie",
                "forwarded",
                "x-forwarded-for",
                "x-forwarded-host",
                "x-forwarded-proto",
            ]
            .iter()
            .any(|name| request.headers().contains_key(*name))
    }
}

fn text(status: StatusCode, body: &str) -> Reply {
    let mut reply = typed("text/plain; charset=utf-8", body.to_owned());
    *reply.status_mut() = status;
    reply
}

fn typed(media: &'static str, body: String) -> Reply {
    let mut reply = Reply::new(body.into_bytes());
    let media = HeaderValue::from_static(media);
    reply.headers_mut().insert(header::CONTENT_TYPE, media);
    reply
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn admits_only_plain_requests_of_this_computer() {
        let address = SocketAddrV4::new(Ipv4Addr::LOCALHOST, 43210);
        let fixture = VerificationFixture::new(address).unwrap();
        assert!(VerificationFixture::new(SocketAddrV4::new(Ipv4Addr::LOCALHOST, 0)).is_err());
        let status = |change: &dyn Fn(&mut Request)| {
            let mut request = Request::default();
            *request.uri_mut() = KEYS_PATH.parse().unwrap();
            let host = HeaderValue::from_str(&address.to_string()).unwrap();
            request.headers_mut().insert(header::HOST, host);
            request.extensions_mut().insert(Arrival {
                peer: "127.0.0.1:10100".parse().unwrap(),
                tls: false,
                absolute: false,
            });
            change(&mut request);
            let reply = fixture.handle(&request);
            assert_eq!(reply.headers()[header::CACHE_CONTROL], "no-store");
            reply.status().as_u16()
        };
        let path = |path: String| move |r: &mut Request| *r.uri_mut() = path.parse().unwrap();
        let header = |name: &'static str| {
            move |r: &mut Request| {
                let value = HeaderValue::from_static("synthetic");
                r.headers_mut().insert(name, value);
            }
        };
        let arrival = |change: fn(&mut Arrival)| {
            move |r: &mut Request| change(r.extensions_mut().get_mut().unwrap())
        };
        assert_eq!(status(&|_| ()), 200);
        assert_eq!(status(&path(METADATA_PATH.into())), 200);
        for other in [
            format!("{KEYS_PATH}?"),
            format!("{ISSUER_PATH}/authorize"),
            KEYS_PATH.replace("/_", "/%5f"),
        ] {
            assert_eq!(status(&path(other)), 404);
        }
        for name in ["host", "authorization", "cookie", "x-forwarded-proto"] {
            assert_eq!(status(&header(name)), 404, "{name}");
        }
        assert_eq!(status(&arrival(|a| a.absolute = true)), 404);
        let remote = |a: &mut Arrival| a.peer = "192.0.2.1:51814".parse().unwrap();
        assert_eq!(status(&arrival(remote)), 404);
        assert_eq!(status(&|r| { r.extensions_mut().clear() }), 404);
        assert_eq!(status(&|r| *r.method_mut() = Method::HEAD), 405);
        assert_eq!(status(&header("content-length")), 400);
        assert_eq!(status(&header("transfer-encoding")), 400);
    }
}
