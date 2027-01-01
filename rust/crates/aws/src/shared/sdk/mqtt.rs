//! The presigned URL that opens MQTT over WebSocket, the one signature in a
//! query that the main address of the simulator accepts.
use super::{Authority, Input, Session, field, ports::Signature};
use crate::shared::query::valid_form;
use percent_encoding::{AsciiSet, NON_ALPHANUMERIC, percent_decode_str, utf8_percent_encode};
use std::{collections::BTreeMap, time::Duration};
use tenka_sim_core::Host;
use tenka_sim_rules::aws::REGIONS;

const PATH: &str = "/mqtt";
const SERVICE: &str = "iotdevicegateway";
const MAX_QUERY: usize = 4096;
const LIFETIME: u64 = 5 * 60;

/// The parameters of the URL and whether they are signed. AWS IoT appends the
/// session token after signing:
/// https://docs.aws.amazon.com/iot/latest/developerguide/iam-users-groups-roles.html
const PARAMETERS: [(&str, bool); 7] = [
    ("X-Amz-Algorithm", true),
    ("X-Amz-Credential", true),
    ("X-Amz-Date", true),
    ("X-Amz-Expires", true),
    ("X-Amz-SignedHeaders", true),
    ("X-Amz-Signature", false),
    ("X-Amz-Security-Token", false),
];

const QUERY: &AsciiSet = &NON_ALPHANUMERIC
    .remove(b'-')
    .remove(b'_')
    .remove(b'.')
    .remove(b'~');

/// Whether a request opens MQTT with a local key whose signature must be
/// verified.
pub fn presigned(r: &Input) -> bool {
    percent_decode_str(r.uri().path()).eq(PATH.bytes())
        && form_urlencoded::parse(r.uri().query().unwrap_or_default().as_bytes())
            .find(|(name, _)| name == "X-Amz-Credential")
            .is_some_and(|(_, key)| {
                key.starts_with("TCSIMOPERATOR/") || key.starts_with("TCSIMASIA")
            })
}

/// The parameters by name, if they are known and each is given once.
fn parameters(query: &str) -> Option<BTreeMap<String, String>> {
    if query.len() > MAX_QUERY || !valid_form(query.as_bytes()) {
        return None;
    }
    let mut found = BTreeMap::new();
    for (name, value) in form_urlencoded::parse(query.as_bytes()).into_owned() {
        let known = PARAMETERS.iter().any(|(known, _)| *known == name);
        if !known || found.insert(name, value).is_some() {
            return None;
        }
    }
    Some(found)
}

/// How long the URL may be used: at most five minutes, or the shorter time
/// that it asks for.
fn lifetime(expires: Option<&String>) -> Option<Duration> {
    let Some(text) = expires else {
        return Some(Duration::from_secs(LIFETIME));
    };
    let digits = !text.is_empty() && text.bytes().all(|b| b.is_ascii_digit());
    let seconds = text
        .parse::<u64>()
        .ok()
        .filter(|n| *n < 1 << 20 && digits)?;
    (seconds > 0).then(|| Duration::from_secs(seconds.min(LIFETIME)))
}

impl Authority {
    /// Verify the URL. The answer is the session of its key, or none for the
    /// operator.
    pub fn verify_mqtt(&self, r: &Input, host: &dyn Host) -> Option<Option<Session>> {
        let query = parameters(r.uri().query().unwrap_or_default())?;
        // Only the host is signed, so no header may select an identity or a Region.
        let chosen = r.headers().keys().any(|name| {
            let name = name.as_str();
            name.starts_with("x-simulator-") || name.starts_with("x-amz-")
        });
        if r.method() != http::Method::GET
            || r.uri().path() != PATH
            || !field(r, "authorization")?.is_empty()
            || chosen
        {
            return None;
        }
        let value = |name: &str| query.get(name).map_or("", String::as_str);
        let scope = value("X-Amz-Credential").split('/').collect::<Vec<_>>();
        let [key, date, region, SERVICE, "aws4_request"] = scope[..] else {
            return None;
        };
        let time = value("X-Amz-Date");
        if !REGIONS.contains(&region)
            || date.len() != 8
            || !time.starts_with(date)
            || value("X-Amz-Algorithm") != "AWS4-HMAC-SHA256"
            || value("X-Amz-SignedHeaders") != "host"
        {
            return None;
        }
        let signed = PARAMETERS
            .iter()
            .filter(|(_, signed)| *signed)
            .filter_map(|(name, _)| {
                let value = query.get(*name)?;
                Some(format!("{name}={}", utf8_percent_encode(value, QUERY)))
            })
            .collect::<Vec<_>>()
            .join("&");
        let signature = Signature {
            access_key_id: key,
            session_token: value("X-Amz-Security-Token"),
            region,
            service: SERVICE,
            time,
            lifetime: lifetime(query.get("X-Amz-Expires"))?,
            method: "GET",
            path: PATH,
            query: &signed,
            host: field(r, "host")?,
            body: b"",
            signature: value("X-Amz-Signature"),
        };
        self.signed(&signature, host.unix_nanos())
    }
}
