//! AWS Signature Version 4, for the requests that callers sign for this simulator
//! and for those that it signs for the AWS Emulator.
use crate::{Input, clock, form};
use anyhow::{Context, Result};
use constant_time_eq::constant_time_eq;
use hmac::{Hmac, KeyInit, Mac};
use http::{HeaderMap, HeaderName, Uri, header::HOST};
use sha2::{Digest, Sha256};
use std::{fmt::Write, time::Duration};
use tenka_sim_rules::aws::REGIONS;
use time::OffsetDateTime;

pub const ALGORITHM: &str = "AWS4-HMAC-SHA256";
pub const UNSIGNED_PAYLOAD: &str = "UNSIGNED-PAYLOAD";
pub const UNSIGNED_TRAILER: &str = "STREAMING-UNSIGNED-PAYLOAD-TRAILER";
const STALE: Duration = Duration::from_secs(5 * 60);

/// The identity that signs a request. An operator has no token.
#[derive(Clone, PartialEq, Eq)]
pub struct Signer {
    pub key: String,
    pub secret: String,
    pub token: String,
}

impl std::fmt::Debug for Signer {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("Signer") // A log must not show a key.
    }
}

/// What an Authorization header says. Nothing here is verified.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Signature {
    pub key: String,
    pub date: String,
    pub region: String,
    pub service: String,
    pub headers: String,
    pub mac: String,
}

pub fn hex(bytes: &[u8]) -> String {
    bytes.iter().fold(String::new(), |mut text, byte| {
        let _ = write!(text, "{byte:02x}");
        text
    })
}

fn unhex(text: &str) -> Option<[u8; 32]> {
    if text.len() != 64 || !text.bytes().all(|b| b.is_ascii_hexdigit()) {
        return None;
    }
    let mut bytes = [0; 32];
    for (i, byte) in bytes.iter_mut().enumerate() {
        *byte = u8::from_str_radix(&text[2 * i..2 * i + 2], 16).ok()?;
    }
    Some(bytes)
}

pub fn payload_hash(body: &[u8]) -> String {
    hex(&Sha256::digest(body))
}

fn hmac(key: &[u8], text: &str) -> [u8; 32] {
    let mut mac = Hmac::<Sha256>::new_from_slice(key).expect("a key of any size");
    mac.update(text.as_bytes());
    mac.finalize().into_bytes().into()
}

/// The text of a header, if it is there once. A header of another form has none.
pub fn header<'a>(headers: &'a HeaderMap, name: &str) -> &'a str {
    headers
        .get(name)
        .and_then(|value| value.to_str().ok())
        .unwrap_or_default()
}

impl Signature {
    /// Reads the signature of a request. The region is one of this simulator.
    pub fn of(headers: &HeaderMap) -> Option<Self> {
        let mut values = headers.get_all("authorization").iter();
        let text = values.next()?.to_str().ok()?;
        if values.next().is_some() || text.len() > 4096 {
            return None;
        }
        let (mut credential, mut names, mut mac) = (None, None, None);
        for part in text.strip_prefix(ALGORITHM)?.strip_prefix(' ')?.split(',') {
            let (name, value) = part.trim().split_once('=')?;
            let place = match name {
                "Credential" => &mut credential,
                "SignedHeaders" => &mut names,
                "Signature" => &mut mac,
                _ => return None,
            };
            if value.is_empty() || place.replace(value).is_some() {
                return None;
            }
        }
        let mut parts = credential?.split('/');
        let (key, date, region) = (parts.next()?, parts.next()?, parts.next()?);
        let (service, last) = (parts.next()?, parts.next()?);
        let whole = parts.next().is_none() && date.len() == 8 && last == "aws4_request";
        unhex(mac?)?;
        (whole && REGIONS.contains(&region)).then(|| Self {
            key: key.into(),
            date: date.into(),
            region: region.into(),
            service: service.into(),
            headers: names.unwrap_or_default().into(),
            mac: mac.unwrap_or_default().into(),
        })
    }

    /// A signature that is still to be made, for a request of this moment.
    pub fn fresh(service: &str, region: &str, at: OffsetDateTime) -> Self {
        Self {
            date: clock::stamp(at)[..8].into(),
            region: region.into(),
            service: service.into(),
            ..Self::default()
        }
    }

    pub fn scope(&self) -> String {
        format!(
            "{}/{}/{}/aws4_request",
            self.date, self.region, self.service
        )
    }

    pub fn signs(&self, name: &str) -> bool {
        self.headers.split(';').any(|signed| signed == name)
    }

    /// The MAC over the parts of a canonical request.
    pub fn mac(&self, secret: &str, stamp: &str, request: &Canonical<'_>) -> [u8; 32] {
        let text = format!(
            "{}\n{}\n{}\n{}\n{}\n{}",
            request.method,
            request.path,
            request.query,
            request.headers,
            self.headers,
            request.payload
        );
        let to_sign = format!(
            "{ALGORITHM}\n{stamp}\n{}\n{}",
            self.scope(),
            payload_hash(text.as_bytes())
        );
        let mut key = hmac(format!("AWS4{secret}").as_bytes(), &self.date);
        for part in [self.region.as_str(), &self.service, "aws4_request"] {
            key = hmac(&key, part);
        }
        hmac(&key, &to_sign)
    }

    /// The Authorization header of a request that `signer` sends.
    pub fn authorization(&self, signer: &Signer, stamp: &str, request: &Canonical<'_>) -> String {
        format!(
            "{ALGORITHM} Credential={}/{}, SignedHeaders={}, Signature={}",
            signer.key,
            self.scope(),
            self.headers,
            hex(&self.mac(&signer.secret, stamp, request))
        )
    }

    pub fn matches(&self, secret: &str, stamp: &str, request: &Canonical<'_>) -> bool {
        unhex(&self.mac)
            .is_some_and(|given| constant_time_eq(&given, &self.mac(secret, stamp, request)))
    }

    /// Requires a well-formed list that covers the host, the time, the media type
    /// and every x-amz header, so that none can be added after signing.
    pub fn covers(&self, request: &Input) -> bool {
        let names = self.headers.split(';').collect::<Vec<_>>();
        let formed = (2..=64).contains(&names.len())
            && names.is_sorted_by(|a, b| a < b)
            && names.iter().all(|name| {
                !name.is_empty()
                    && name
                        .bytes()
                        .all(|b| b == b'-' || b.is_ascii_lowercase() || b.is_ascii_digit())
            });
        formed
            && names.iter().all(|name| {
                matches!(*name, "host" | "content-length") || request.headers().contains_key(*name)
            })
            && request
                .headers()
                .keys()
                .map(|name| name.as_str())
                .all(|name| {
                    name == "x-amz-content-sha256"
                        || !name.starts_with("x-amz-") && name != "content-type"
                        || names.contains(&name)
                })
            && names.contains(&"host")
            && names.contains(&"x-amz-date")
    }
}

/// The parts of a request in the form that SigV4 signs.
pub struct Canonical<'a> {
    pub method: &'a str,
    pub path: &'a str,
    pub query: &'a str,
    pub headers: &'a str,
    pub payload: &'a str,
}

/// The signed headers of a request, one on each line.
pub fn header_block(names: &str, headers: &HeaderMap, length: usize) -> String {
    let mut block = String::new();
    for name in names.split(';') {
        let value = match name {
            "content-length" => length.to_string(),
            "host" | ":authority" => header(headers, HOST.as_str()).to_owned(),
            _ => {
                let values = headers.get_all(name).iter().map(|value| {
                    let text = String::from_utf8_lossy(value.as_bytes()).into_owned();
                    text.split_whitespace().collect::<Vec<_>>().join(" ")
                });
                values.collect::<Vec<_>>().join(",")
            }
        };
        let _ = writeln!(block, "{name}:{value}");
    }
    block
}

/// The path and the query in the form that SigV4 signs. Amazon S3 signs the
/// escaped path as it is. Other services escape it again.
pub fn canonical_target(service: &str, target: &Uri) -> Option<(String, String)> {
    let mut path = target.path().to_owned();
    if service != "s3" {
        while path.contains("//") {
            path = path.replace("//", "/");
        }
        path = form::escape_path(&path);
    }
    let mut parameters = Vec::new();
    for part in target.query().unwrap_or_default().split('&') {
        if part.is_empty() {
            continue;
        }
        let (name, value) = part.split_once('=').unwrap_or((part, ""));
        parameters.push((
            form::escape(&form::unescape(name)?),
            form::escape(&form::unescape(value)?),
        ));
    }
    parameters.sort();
    let parts = parameters
        .iter()
        .map(|(name, value)| format!("{name}={value}"))
        .collect::<Vec<_>>();
    Some((path, parts.join("&")))
}

/// Signs a changed request of a caller once more, for the host in its headers.
/// `target` is the address as the caller wrote it and `payload` the hash of the
/// content or one of its literals.
pub fn again(
    target: &Uri,
    request: &mut Input,
    signature: &Signature,
    signer: &Signer,
    payload: &str,
) -> Result<()> {
    let length = request.body().len();
    let method = request.method().clone();
    let headers = request.headers_mut();
    headers.insert("x-amz-content-sha256", payload.parse()?);
    if !signer.token.is_empty() {
        headers.insert("x-amz-security-token", signer.token.parse()?);
    }
    let mut names = headers
        .keys()
        .map(HeaderName::as_str)
        .filter(|name| name.starts_with("x-amz-") || *name == "content-type" || *name == "host")
        .collect::<Vec<_>>();
    names.sort_unstable();
    let mut signature = signature.clone();
    signature.headers = names.join(";");
    let (path, query) = canonical_target(&signature.service, target).context("invalid query")?;
    let authorization = signature.authorization(
        signer,
        header(headers, "x-amz-date"),
        &Canonical {
            method: method.as_str(),
            path: &path,
            query: &query,
            headers: &header_block(&signature.headers, headers, length),
            payload,
        },
    );
    headers.insert("authorization", authorization.parse()?);
    Ok(())
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Untimely {
    /// The signature does not name one valid time.
    Wrong,
    Stale,
}

/// Tells a signature that is too old or too new from one without a valid time.
pub fn signed_now(stamp: &str, day: &str, now: OffsetDateTime) -> Result<(), Untimely> {
    let at = clock::parse_stamp(stamp)
        .filter(|_| stamp.starts_with(day))
        .ok_or(Untimely::Wrong)?;
    if (at - now).unsigned_abs() > STALE {
        return Err(Untimely::Stale);
    }
    Ok(())
}

#[test]
fn a_signature_of_the_aws_documentation() {
    // The example for GetObject in the SigV4 documentation of Amazon S3.
    let signature = Signature {
        date: "20130524".into(),
        region: "us-east-1".into(),
        service: "s3".into(),
        headers: "host;range;x-amz-content-sha256;x-amz-date".into(),
        ..Signature::default()
    };
    let empty = payload_hash(b"");
    let mut headers = HeaderMap::new();
    for (name, value) in [
        ("host", "examplebucket.s3.amazonaws.com"),
        ("range", "bytes=0-9"),
        ("x-amz-content-sha256", &empty),
        ("x-amz-date", "20130524T000000Z"),
    ] {
        headers.insert(name, value.parse().unwrap());
    }
    let block = header_block(&signature.headers, &headers, 0);
    let mac = signature.mac(
        "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
        "20130524T000000Z",
        &Canonical {
            method: "GET",
            path: "/test.txt",
            query: "",
            headers: &block,
            payload: &empty,
        },
    );
    assert_eq!(
        hex(&mac),
        "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
    );
}

#[test]
fn a_target_is_escaped_as_each_service_signs_it() {
    let target = "https://127.0.0.1/a%20b//c?z=1&a=%2F&a".parse().unwrap();
    assert_eq!(
        canonical_target("s3", &target).unwrap(),
        ("/a%20b//c".into(), "a=&a=%2F&z=1".into())
    );
    assert_eq!(canonical_target("lambda", &target).unwrap().0, "/a%2520b/c");
}
