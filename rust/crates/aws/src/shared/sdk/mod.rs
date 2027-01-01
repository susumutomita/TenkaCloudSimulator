//! Verify local SigV4 requests. A derived MAC state stays with the simulator
//! instance. No operator token, key material or signed input enters diagnostics.
use hmac::{Hmac, KeyInit, Mac};
use http::Request;
use sha2::{Digest, Sha256};
use std::fmt::Write;
use tenka_sim_core::Host;
use tenka_sim_rules::sdk::{self, Service, routes::Routes};
use time::{PrimitiveDateTime, macros::format_description};

use super::query::valid_form;
type Hmac256 = Hmac<Sha256>;
type Input = Request<Vec<u8>>;

#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod instances;
mod mqtt;
pub mod ports;
// Keep the signature implementation inside the SDK privacy boundary.
#[path = "../../s3/sdk/mod.rs"]
mod s3;
mod sessions;
pub use mqtt::presigned;
pub use sessions::{Alive, Session, registry::Passwords};
pub struct Authority(
    Hmac256,
    std::sync::Mutex<std::collections::BTreeMap<String, sessions::Credential>>,
    ports::Binding,
    pub Routes,
    Passwords,
);
#[derive(Clone)]
pub struct Verified {
    service: Service,
    session: Option<Session>,
    s3_signed_millis: Option<i64>,
    /// The Region of the signature, for a service that has a route.
    routed: Option<String>,
}
impl Verified {
    /// Whether the operator routed the service to this simulator.
    pub fn routed(&self) -> bool {
        self.routed.is_some()
    }
    /// The Region for which the operator signed a request to a routed service.
    pub fn operator(&self, services: &[&str]) -> Option<&str> {
        let region = self.routed.as_deref()?;
        (self.session.is_none() && services.contains(&self.service.as_str())).then_some(region)
    }
    pub fn role(&self) -> Option<&Session> {
        self.session.as_ref()
    }
    pub fn service(&self) -> Service {
        self.service
    }
}

fn field<'a>(r: &'a Input, name: &str) -> Option<&'a str> {
    match r.headers().get(name) {
        Some(h) => h.to_str().ok(),
        None => Some(""),
    }
}

fn canonical(r: &Input, names: &str, length: bool) -> Option<String> {
    let signed = |s: &str| names.split(';').any(|n| n == s);
    if !signed("host") || !signed("x-amz-date") {
        return None;
    }
    for name in sdk::BOUND {
        if !field(r, name)?.is_empty() && !signed(name) {
            return None;
        }
    }
    let mut result = String::new();
    for name in names.split(';') {
        if length && name == "content-length" {
            writeln!(&mut result, "{name}:{}", r.body().len()).ok()?;
            continue;
        }
        if !r.headers().contains_key(name) || name == "content-length" {
            return None;
        }
        write!(&mut result, "{name}:").ok()?;
        for (i, value) in r.headers().get_all(name).iter().enumerate() {
            if i != 0 {
                result.push(',');
            }
            let value = value.to_str().ok()?;
            if name == "host" {
                result.push_str(value);
            } else {
                for (j, part) in value.split_whitespace().enumerate() {
                    if j != 0 {
                        result.push(' ');
                    }
                    result.push_str(part);
                }
            }
        }
        result.push('\n');
    }
    Some(result)
}

/// Admit what the operator signed for a routed service. The scope of the
/// signature and the protocol of the request must name the same service.
fn admit(r: &Input, sig: &sdk::Signature<'_>) -> Option<()> {
    let service = sdk::routes::routed(sig.service.as_str())?;
    let target = field(r, "x-amz-target")?;
    let signed = |name: &str| sig.headers.split(';').any(|signed| signed == name);
    let own = |name: &str| {
        name.starts_with("x-simulator-")
            || name.starts_with("x-amz-") && name != "x-amz-content-sha256" && !signed(name)
            || matches!(name, "cookie" | "x-amz-security-token" | "trailer")
    };
    if r.method() != http::Method::POST
        || r.uri().path() != "/"
        || r.uri().query().is_some()
        || r.headers().keys().any(|name| own(name.as_str()))
        || !signed("content-type")
        || !service.matches(field(r, "content-type")?, target)
    {
        return None;
    }
    let Some(version) = service.version() else {
        return Some(());
    };
    if !valid_form(r.body()) {
        return None;
    }
    let only = |name: &str| {
        let mut values = form_urlencoded::parse(r.body()).filter(|(key, _)| key == name);
        let value = values.next().map(|(_, value)| value);
        value.filter(|_| values.next().is_none())
    };
    (sdk::routes::action(&only("Action")?) && only("Version")? == version).then_some(())
}

/// The path and the query in the signature of a request.
fn target(r: &Input, service: Service) -> Option<(String, &'static str)> {
    let path = r.uri().path();
    #[cfg(any(target_os = "linux", target_os = "macos"))]
    if service == Service::Messages {
        use crate::ssm::channel::opening;
        return opening::request(r).then(|| (opening::signed_twice(path), opening::QUERY));
    }
    let served = service != Service::Messages && r.uri().query().is_none_or(str::is_empty);
    served.then(|| (path.to_owned(), ""))
}

impl Authority {
    pub fn new(token: &str) -> Self {
        Self(
            Hmac256::new_from_slice(format!("AWS4{token}").as_bytes())
                .expect("arbitrary HMAC key size"),
            Default::default(),
            ports::Binding::new(token.as_bytes()),
            Routes::default(),
            Default::default(),
        )
    }
    fn region(&self, sig: &sdk::Signature<'_>) -> Option<String> {
        let enabled = self.3.enabled(sig.service.as_str());
        enabled.then(|| sig.region.into())
    }
    /// The service of a signed request that has no owner, when the operator
    /// routed others.
    pub fn unserved<'a>(&self, r: &'a Input) -> Option<&'a str> {
        let mut values = r.headers().get_all("authorization").iter();
        let header = values.next()?.to_str().ok()?;
        values.next().is_none().then_some(())?;
        sdk::unserved(header, &self.3)
    }
    pub fn verify(&self, r: &Input, host: &dyn Host) -> Option<Verified> {
        if r.headers().get_all("authorization").iter().count() != 1 {
            return None;
        }
        let sig = sdk::parse(field(r, "authorization")?)?;
        let (path, query) = target(r, sig.service)?;
        let limit = if sig.service == Service::Lambda {
            tenka_sim_rules::lambda::MAX_BODY
        } else {
            sdk::SIGNED_BODY_LIMIT
        };
        if r.body().len() > limit {
            return None;
        }
        let (mac, session) = self.lookup(
            sig.key,
            field(r, "x-amz-security-token")?,
            host.unix_millis(),
        )?;
        // Only a role session describes a key with a signed request.
        if sig.service == Service::Kms
            && (session.is_none() || !sig.key.starts_with("TCSIMASIA") || r.uri().query().is_some())
        {
            return None;
        }
        let enabled = self.region(&sig);
        // A route keeps the function paths of Lambda and their limits.
        let routed =
            enabled.is_some() && sig.key == sdk::OPERATOR && sig.service != Service::Lambda;
        if routed {
            admit(r, &sig)?;
        } else if !sig.service.matches(
            r.method().as_str(),
            r.uri().path(),
            field(r, "content-type")?,
            field(r, "x-amz-target")?,
        ) {
            return None;
        }
        if sdk::UNIQUE
            .into_iter()
            .any(|h| r.headers().get_all(h).iter().count() > 1)
        {
            return None;
        }
        for (name, expected) in [
            ("x-simulator-service", sig.service.as_str()),
            ("x-simulator-region", sig.region),
        ] {
            let value = field(r, name)?;
            if !value.is_empty() && value != expected {
                return None;
            }
        }
        let stamp = field(r, "x-amz-date")?;
        if stamp.len() != 16 || !stamp.starts_with(sig.date) {
            return None;
        }
        let parsed = PrimitiveDateTime::parse(
            stamp,
            format_description!("[year][month][day]T[hour][minute][second]Z"),
        )
        .ok()?
        .assume_utc();
        let millis = parsed.unix_timestamp() * 1000;
        if !sdk::fresh(host.unix_millis(), millis) {
            return None;
        }
        if matches!(sig.service, Service::Waf | Service::Kms | Service::Ecr)
            && !sig.headers.split(';').any(|h| h == "content-type")
        {
            return None;
        }
        let block = canonical(r, sig.headers, routed)?;
        let payload = digest_text(r.body());
        let supplied = field(r, "x-amz-content-sha256")?;
        if !supplied.is_empty() && supplied != payload {
            return None;
        }
        let input = format!(
            "{}\n{path}\n{query}\n{block}\n{}\n{payload}",
            r.method(),
            sig.headers
        );
        verify_mac(mac, &sig, stamp, input.as_bytes())?;
        let finished = host.unix_millis();
        if session.as_ref().is_some_and(|s| s.expires() <= finished) {
            return None;
        }
        sdk::fresh(finished, millis).then_some(Verified {
            session,
            service: sig.service,
            s3_signed_millis: None,
            routed: enabled,
        })
    }
}

pub(crate) fn digest_text(value: &[u8]) -> String {
    let mut text = String::with_capacity(64);
    for byte in Sha256::digest(value) {
        write!(&mut text, "{byte:02x}").expect("write to string");
    }
    text
}

// The canonical request differs by protocol. All use the same MAC
// verification and keep derived key material inside this adapter.
fn verify_mac(mac: Hmac256, sig: &sdk::Signature<'_>, stamp: &str, input: &[u8]) -> Option<()> {
    verify_scope(mac, sig.scope, stamp, input, &sig.signature)
}

fn verify_scope(
    mut mac: Hmac256,
    scope: &str,
    stamp: &str,
    input: &[u8],
    signature: &[u8; 32],
) -> Option<()> {
    let hash = digest_text(input);
    let message = format!("AWS4-HMAC-SHA256\n{stamp}\n{scope}\n{hash}");

    for part in scope.split('/') {
        mac.update(part.as_bytes());
        mac = Hmac256::new_from_slice(&mac.finalize().into_bytes()).ok()?;
    }
    mac.update(message.as_bytes());
    mac.verify_slice(signature).ok()?;
    Some(())
}
