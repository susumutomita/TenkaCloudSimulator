//! The tokens that a user pool gave to a page through this program. They restrict
//! where a credential may go, and never authorize anything: the API's authorizer
//! still owns signature, audience, expiry and tenant checks.
use super::names::Distributions;
use sha2::{Digest, Sha256};
use std::{
    collections::BTreeMap,
    sync::{Mutex, PoisonError},
    time::Duration,
};
use tokio::time::Instant;

const DIGESTS: usize = 1024;
const TOKEN: usize = 16384;

/// Who got a token from whom.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Binding {
    /// The origin of the page, and its distribution.
    pub origin: String,
    pub viewer: String,
    /// The sign-in domain, and its user pool.
    pub host: String,
    pub pool: String,
}

/// One bounded set for each emulator. It survives a new inventory.
#[derive(Default)]
pub struct Receipts(Mutex<BTreeMap<[u8; 32], (Binding, Instant)>>);

pub fn is_token(text: &str) -> bool {
    let parts: Vec<_> = text.split('.').collect();
    let plain = |part: &&str| {
        !part.is_empty()
            && part
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || b == b'_' || b == b'-')
    };
    text.len() <= TOKEN && parts.len() == 3 && parts.iter().all(plain)
}

fn digest(token: &str) -> [u8; 32] {
    Sha256::digest(token.as_bytes()).into()
}

impl Receipts {
    /// Keeps the tokens in an answer of a token endpoint. It is false if the answer
    /// has none or if there are too many.
    pub fn record(&self, now: Instant, binding: &Binding, answer: &[u8]) -> bool {
        let Ok(pair) = serde_json::from_slice::<serde_json::Value>(answer) else {
            return false;
        };
        let text = |name: &str| pair[name].as_str().unwrap_or_default();
        let (access, id) = (text("access_token"), text("id_token"));
        let seconds = pair["expires_in"].as_u64().unwrap_or(0);
        if !text("token_type").eq_ignore_ascii_case("bearer")
            || seconds == 0
            || !is_token(access)
            || !id.is_empty() && !is_token(id)
        {
            return false;
        }
        let until = now + Duration::from_secs(seconds.min(3600));
        let mut issued = self.0.lock().unwrap_or_else(PoisonError::into_inner);
        issued.retain(|_, (_, until)| now < *until);
        if issued.len() + 2 > DIGESTS {
            return false;
        }
        for token in [access, id].iter().filter(|token| !token.is_empty()) {
            issued.insert(digest(token), (binding.clone(), until));
        }
        true
    }

    /// Whether a page got the token in `authorization` from a pool that still exists.
    pub fn issued(
        &self,
        now: Instant,
        origin: &str,
        authorization: &str,
        viewers: &Distributions,
        pools: &BTreeMap<String, String>,
    ) -> bool {
        let Some(token) = authorization.strip_prefix("Bearer ") else {
            return false;
        };
        if !is_token(token) || origin.is_empty() {
            return false;
        }
        let issued = self.0.lock().unwrap_or_else(PoisonError::into_inner);
        let viewer = viewers.get(origin.strip_prefix("https://").unwrap_or(origin));
        issued.get(&digest(token)).is_some_and(|(binding, until)| {
            now < *until
                && binding.origin == origin
                && Some(&binding.viewer) == viewer
                && !binding.pool.is_empty()
                && pools.get(&binding.host) == Some(&binding.pool)
        })
    }
}

#[test]
fn a_token_goes_only_where_it_came_from_and_only_while_it_lives() {
    let (receipts, now) = (Receipts::default(), Instant::now());
    let binding = Binding {
        origin: "https://a.test".into(),
        viewer: "EA1".into(),
        host: "d.auth".into(),
        pool: "pool".into(),
    };
    let answer = br#"{"access_token":"a.b.c","token_type":"Bearer","expires_in":60}"#;
    assert!(receipts.record(now, &binding, answer));
    assert!(!receipts.record(
        now,
        &binding,
        br#"{"access_token":"a.b","token_type":"Bearer"}"#
    ));
    let viewers = Distributions::from([("a.test".into(), "EA1".into())]);
    let pools = BTreeMap::from([("d.auth".to_owned(), "pool".to_owned())]);
    let ask = |at, origin: &str, token: &str, pools: &BTreeMap<_, _>| {
        receipts.issued(at, origin, token, &viewers, pools)
    };
    assert!(ask(now, "https://a.test", "Bearer a.b.c", &pools));
    assert!(!ask(now, "https://b.test", "Bearer a.b.c", &pools));
    assert!(!ask(now, "https://a.test", "Bearer a.b.d", &pools));
    assert!(!ask(
        now,
        "https://a.test",
        "Bearer a.b.c",
        &BTreeMap::new()
    ));
    let later = now + Duration::from_secs(61);
    assert!(!ask(later, "https://a.test", "Bearer a.b.c", &pools));
}
